package poolpage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/codexpool"
)

// CodexSignInView is a Codex sign-in in flight or recently finished, as the
// page shows it. It holds only the sign-in address and, for a device sign-in,
// the one-time code `codex login` printed, read as plain text; never any
// credential or token.
type CodexSignInView struct {
	ID      string `json:"id"`
	Account string `json:"account,omitempty"`
	Adding  bool   `json:"adding"`
	// Device is a device-code sign-in; otherwise the browser sign-in, whose
	// page calls back to Codex's login server on this machine.
	Device       bool   `json:"device"`
	Phase        string `json:"phase"`
	Link         string `json:"link,omitempty"`
	LinkWithCode string `json:"link_with_code,omitempty"`
	UserCode     string `json:"user_code,omitempty"`
	Message      string `json:"message,omitempty"`
	Works        bool   `json:"works,omitempty"`
}

type codexRelay struct {
	store    *codexpool.Store
	openLink func(string) error

	mu     sync.Mutex
	active map[string]*codexSignIn
	order  []string
}

type codexSignIn struct {
	view   CodexSignInView
	cancel context.CancelFunc
	opened bool
	done   chan struct{}
}

func newCodexRelay(store *codexpool.Store, openLink func(string) error) *codexRelay {
	return &codexRelay{store: store, openLink: openLink, active: map[string]*codexSignIn{}}
}

// start begins a sign-in for account, or adds a new account (named
// explicitName, if given) when account is empty. device picks the device-code
// flow; otherwise the browser flow, of which one runs at a time because
// Codex's login server always listens on the same local port.
func (r *codexRelay) start(account, explicitName string, device bool) (CodexSignInView, error) {
	if r.store == nil {
		return CodexSignInView{}, errors.New("Codex account pool is not enabled on this server")
	}
	adding := account == ""
	if !adding {
		cfg, _, err := r.store.Load()
		if err != nil {
			return CodexSignInView{}, err
		}
		if !cfg.Has(account) {
			return CodexSignInView{}, fmt.Errorf("the Codex pool has no account named %s", account)
		}
	} else if explicitName != "" {
		if !codexpool.ValidName(explicitName) {
			return CodexSignInView{}, fmt.Errorf("account name %q: use letters, digits and . _ @ + -, starting with a letter or digit", explicitName)
		}
		cfg, _, err := r.store.Load()
		if err != nil {
			return CodexSignInView{}, err
		}
		if cfg.Has(explicitName) {
			return CodexSignInView{}, fmt.Errorf("%s is already in the Codex pool", explicitName)
		}
	}

	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return CodexSignInView{}, err
	}
	id := hex.EncodeToString(raw[:])

	r.mu.Lock()
	for _, existing := range r.active {
		if existing.view.Phase == "done" || existing.view.Phase == "failed" {
			continue
		}
		if existing.view.Adding == adding && existing.view.Account == account && existing.view.Device == device {
			view := existing.view
			r.mu.Unlock()
			return view, nil
		}
		if !device && !existing.view.Device {
			who := existing.view.Account
			if who == "" {
				who = "the new account"
			}
			r.mu.Unlock()
			return CodexSignInView{}, fmt.Errorf("finish or cancel the browser sign-in for %s first: Codex runs one browser sign-in at a time (or use a device code)", who)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	displayAccount := account
	if adding && explicitName != "" {
		displayAccount = explicitName
	}
	s := &codexSignIn{
		view:   CodexSignInView{ID: id, Account: displayAccount, Adding: adding, Device: device, Phase: "starting"},
		cancel: cancel,
		done:   make(chan struct{}),
	}
	r.active[id] = s
	r.order = append(r.order, id)
	r.trimLocked()
	view := s.view
	r.mu.Unlock()

	go r.run(ctx, s, account, explicitName)
	return view, nil
}

func (r *codexRelay) run(ctx context.Context, s *codexSignIn, account, explicitName string) {
	defer close(s.done)
	defer s.cancel()

	via := codexpool.SignInIO{
		DeviceAuth:        s.view.Device,
		KeepBrowserClosed: true,
		OnPrompt: func(prompt codexpool.SignInPrompt) {
			r.observePrompt(s, prompt)
		},
	}

	var res codexpool.SignInResult
	var err error
	if account == "" {
		res, err = r.store.Add(ctx, via, codexpool.AddOptions{Name: explicitName})
	} else {
		res, err = r.store.SignIn(ctx, account, via)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if s.view.Phase == "failed" {
		return // cancelled: keep saying so
	}
	if err != nil {
		s.view.Phase = "failed"
		s.view.Message = err.Error()
		return
	}
	if res.Existing != "" {
		s.view.Account = res.Existing
		s.view.Phase = "done"
		s.view.Works = true
		s.view.Message = fmt.Sprintf("That Codex account is already in the pool as %s; nothing changed.", res.Existing)
		return
	}
	name := res.Name
	if name == "" {
		name = account
	}
	s.view.Account = name
	if problem := codexpool.ProbeError(name, res.Outcome); problem != nil {
		s.view.Phase = "done"
		s.view.Works = false
		s.view.Message = problem.Error()
		return
	}
	s.view.Phase = "done"
	s.view.Works = true
	if account == "" {
		s.view.Message = fmt.Sprintf("Added %s: signed in and working.", name)
	} else {
		s.view.Message = fmt.Sprintf("%s: signed in and working.", name)
	}
	if res.Twin != "" {
		s.view.Message += fmt.Sprintf(" Note: %s is now the same Codex account as %s.", name, res.Twin)
	}
}

func (r *codexRelay) observePrompt(s *codexSignIn, prompt codexpool.SignInPrompt) {
	var open string
	r.mu.Lock()
	if s.view.Link == "" && prompt.Link != "" {
		s.view.Link = prompt.Link
	}
	if s.view.LinkWithCode == "" && prompt.LinkWithCode != "" {
		s.view.LinkWithCode = prompt.LinkWithCode
	}
	if s.view.UserCode == "" && prompt.UserCode != "" {
		s.view.UserCode = prompt.UserCode
	}
	ready := codexpool.SignInPrompt{Device: s.view.Device, Link: s.view.Link, UserCode: s.view.UserCode}.Ready()
	if s.view.Phase == "starting" && ready {
		s.view.Phase = "waiting_for_login"
		if !s.opened && r.openLink != nil {
			s.opened = true
			open = s.view.Link
			if s.view.LinkWithCode != "" {
				open = s.view.LinkWithCode
			}
		}
	}
	r.mu.Unlock()
	if open != "" {
		_ = r.openLink(open)
	}
}

func (r *codexRelay) cancel(id string) {
	r.mu.Lock()
	s := r.active[id]
	if s != nil {
		s.cancel()
		if s.view.Phase != "done" {
			s.view.Phase = "failed"
			s.view.Message = "Sign-in cancelled"
		}
	}
	r.mu.Unlock()
}

func (r *codexRelay) views() []CodexSignInView {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]CodexSignInView, 0, len(r.order))
	for _, id := range r.order {
		if s, ok := r.active[id]; ok {
			out = append(out, s.view)
		}
	}
	return out
}

func (r *codexRelay) stopAll() {
	r.mu.Lock()
	list := make([]*codexSignIn, 0, len(r.active))
	for _, s := range r.active {
		s.cancel()
		list = append(list, s)
	}
	r.mu.Unlock()
	for _, s := range list {
		<-s.done
	}
}

func (r *codexRelay) trimLocked() {
	const kept = 8
	for len(r.order) > kept {
		id := r.order[0]
		if s := r.active[id]; s != nil && s.view.Phase != "done" && s.view.Phase != "failed" {
			break
		}
		delete(r.active, id)
		r.order = slices.Delete(r.order, 0, 1)
	}
}
