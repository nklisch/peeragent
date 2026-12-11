package poolpage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/codexpool"
)

// CodexSignInView is a Codex sign-in in flight or recently finished, as the
// page shows it. It holds only the public verification link and one-time user
// code printed by `codex login --device-auth`, never any credential or token.
type CodexSignInView struct {
	ID       string `json:"id"`
	Account  string `json:"account,omitempty"`
	Adding   bool   `json:"adding"`
	Phase    string `json:"phase"`
	Link     string `json:"link,omitempty"`
	UserCode string `json:"user_code,omitempty"`
	Message  string `json:"message,omitempty"`
	Works    bool   `json:"works,omitempty"`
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

var (
	codexURLPattern  = regexp.MustCompile(`https://[^\s)>"]+`)
	codexCodePattern = regexp.MustCompile(`\b[A-Z0-9]{4,5}-[A-Z0-9]{4,5}\b`)
)

func (r *codexRelay) start(account, explicitName string) (CodexSignInView, error) {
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
		if existing.view.Phase != "done" && existing.view.Phase != "failed" {
			if existing.view.Adding == adding && existing.view.Account == account {
				view := existing.view
				r.mu.Unlock()
				return view, nil
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	displayAccount := account
	if adding && explicitName != "" {
		displayAccount = explicitName
	}
	s := &codexSignIn{
		view:   CodexSignInView{ID: id, Account: displayAccount, Adding: adding, Phase: "starting"},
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
		DeviceAuth: true,
		OnLine: func(line string) {
			r.observeLine(s, line)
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

func (r *codexRelay) observeLine(s *codexSignIn, line string) {
	link := codexURLPattern.FindString(line)
	code := codexCodePattern.FindString(line)
	if link == "" && code == "" {
		return
	}
	var open string
	r.mu.Lock()
	if link != "" && s.view.Link == "" {
		s.view.Link = link
		if !s.opened && r.openLink != nil {
			s.opened = true
			open = link
		}
	}
	if code != "" && s.view.UserCode == "" {
		s.view.UserCode = code
	}
	if s.view.Phase == "starting" && (s.view.Link != "" || s.view.UserCode != "") {
		s.view.Phase = "waiting_for_login"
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
