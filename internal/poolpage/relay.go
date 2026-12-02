package poolpage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/gemini"
)

// The sign-in relay runs the CLI's sign-in (agypool.Store.Add or SignIn) with
// a pipe for agy's input: Google's link goes to the page (and the browser),
// the code the page sends is written to the pipe, and the outcome of the
// test run after it is kept for the page to show. One sign-in runs at a time
// for an account, and one add at a time. Neither the code nor the link is
// ever logged; agy's own output is discarded.

// Phases of a sign-in.
const (
	phaseStarting = "starting"
	phaseCode     = "waiting_for_code"
	phaseChecking = "checking"
	phaseDone     = "done"
	phaseFailed   = "failed"
)

// signInsKept bounds the finished sign-ins kept for the page to show.
const signInsKept = 8

// SignInView is one sign-in as the page sees it.
type SignInView struct {
	ID string `json:"id"`
	// Account is the account signed in again, or the name an add gave.
	Account string `json:"account,omitempty"`
	Adding  bool   `json:"adding"`
	Phase   string `json:"phase"`
	Link    string `json:"link,omitempty"`
	Message string `json:"message,omitempty"`
	Works   bool   `json:"works"`
	// Retry says a fresh link may succeed where this one failed: Google
	// refused the code, or none came in time.
	Retry   bool      `json:"retry,omitempty"`
	Started time.Time `json:"started"`
}

type signIn struct {
	view SignInView
	code *io.PipeWriter
	stop context.CancelFunc
}

type relay struct {
	store    agypool.Store
	openLink func(string) error

	mu    sync.Mutex
	order []*signIn
	byID  map[string]*signIn
}

func newRelay(store agypool.Store, openLink func(string) error) *relay {
	return &relay{store: store, openLink: openLink, byID: map[string]*signIn{}}
}

func finished(phase string) bool { return phase == phaseDone || phase == phaseFailed }

// start begins a sign-in: of account again, or of a new account when account
// is empty.
func (r *relay) start(account string) (SignInView, error) {
	if account != "" {
		cfg, _, err := r.store.Load()
		if err != nil {
			return SignInView{}, err
		}
		if !cfg.Has(account) {
			return SignInView{}, fmt.Errorf("the account pool has no account named %s", account)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, other := range r.order {
		if finished(other.view.Phase) {
			continue
		}
		if account == "" && other.view.Adding {
			return SignInView{}, errors.New("an account is already being added; finish or cancel it first")
		}
		if account != "" && other.view.Account == account && !other.view.Adding {
			return SignInView{}, fmt.Errorf("%s is already signing in; finish or cancel that first", account)
		}
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return SignInView{}, err
	}
	ctx, stop := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	job := &signIn{
		view: SignInView{ID: hex.EncodeToString(raw[:]), Account: account, Adding: account == "", Phase: phaseStarting, Started: time.Now().UTC()},
		code: writer, stop: stop,
	}
	r.order = append(r.order, job)
	r.byID[job.view.ID] = job
	r.trim()
	go r.run(ctx, job, reader)
	return job.view, nil
}

func (r *relay) run(ctx context.Context, job *signIn, code *io.PipeReader) {
	defer job.stop()
	via := agypool.SignInIO{
		Code:   code,
		Output: io.Discard,
		OnLink: func(link string) {
			r.mu.Lock()
			job.view.Link = link
			if job.view.Phase == phaseStarting {
				job.view.Phase = phaseCode
			}
			r.mu.Unlock()
			if r.openLink != nil {
				_ = r.openLink(link)
			}
		},
	}
	var result agypool.SignInResult
	var err error
	if job.view.Adding {
		result, err = r.store.Add(ctx, via, agypool.AddOptions{})
	} else {
		result, err = r.store.SignIn(ctx, job.view.Account, via)
	}
	// Whatever agy did not read is dropped, and a code still being written
	// returns.
	_ = code.CloseWithError(io.ErrClosedPipe)
	r.mu.Lock()
	defer r.mu.Unlock()
	job.view.Link = ""
	switch {
	case ctx.Err() != nil:
		job.view.Phase, job.view.Message = phaseFailed, "Sign-in cancelled."
	case errors.Is(err, gemini.ErrCodeRefused):
		job.view.Phase, job.view.Message, job.view.Retry = phaseFailed, sentence(gemini.ErrCodeRefused.Error()), true
	case errors.Is(err, gemini.ErrNoCode):
		job.view.Phase, job.view.Message, job.view.Retry = phaseFailed, sentence(err.Error()), true
	case err != nil:
		job.view.Phase, job.view.Message = phaseFailed, sentence(err.Error())
	case result.Existing != "":
		job.view.Phase, job.view.Message = phaseDone, fmt.Sprintf("That Google account is already in the pool as %s; nothing changed.", result.Existing)
		job.view.Account = result.Existing
	default:
		job.view.Phase, job.view.Account = phaseDone, result.Name
		if problem := agypool.ProbeError(result.Name, result.Outcome); problem != nil {
			job.view.Message = fmt.Sprintf("%s is signed in, but the test after it did not pass: %s", result.Name, sentence(problem.Error()))
		} else {
			job.view.Works = true
			job.view.Message = fmt.Sprintf("%s is signed in and works.", result.Name)
			if job.view.Adding {
				job.view.Message = fmt.Sprintf("Added %s: signed in and working.", result.Name)
			}
		}
		if result.Twin != "" {
			job.view.Message += fmt.Sprintf(" It is the same Google account as %s.", result.Twin)
		}
	}
}

// code sends the code Google's page showed, or the whole address of the
// page Google landed on, to the sign-in waiting for it. A copy's surrounding
// spaces and newlines are trimmed; agy reads one line, so a newline inside is
// refused.
func (r *relay) code(id, code string) (SignInView, error) {
	code = strings.TrimSpace(code)
	if code == "" || strings.ContainsAny(code, "\r\n") {
		return SignInView{}, errors.New("paste the code, or the whole address of the page Google lands on, on one line")
	}
	r.mu.Lock()
	job, ok := r.byID[id]
	if !ok || finished(job.view.Phase) {
		r.mu.Unlock()
		return SignInView{}, errors.New("that sign-in has ended; start it again")
	}
	if job.view.Phase != phaseCode {
		r.mu.Unlock()
		return SignInView{}, errors.New("wait for Google's link before sending the code")
	}
	job.view.Phase = phaseChecking
	writer := job.code
	r.mu.Unlock()
	// agy reads one line; closing after it lets the sign-in finish without
	// waiting on input that will never come.
	if _, err := io.WriteString(writer, code+"\n"); err != nil {
		return SignInView{}, errors.New("the sign-in ended before the code arrived; start it again")
	}
	_ = writer.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	return job.view, nil
}

func (r *relay) cancel(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job, ok := r.byID[id]; ok && !finished(job.view.Phase) {
		job.stop()
		_ = job.code.CloseWithError(context.Canceled)
	}
}

func (r *relay) stopAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, job := range r.order {
		job.stop()
	}
}

func (r *relay) views() []SignInView {
	r.mu.Lock()
	defer r.mu.Unlock()
	views := make([]SignInView, 0, len(r.order))
	for _, job := range r.order {
		views = append(views, job.view)
	}
	return views
}

// trim drops the oldest finished sign-ins past signInsKept.
func (r *relay) trim() {
	for len(r.order) > signInsKept {
		i := -1
		for j, job := range r.order {
			if finished(job.view.Phase) {
				i = j
				break
			}
		}
		if i < 0 {
			return
		}
		delete(r.byID, r.order[i].view.ID)
		r.order = append(r.order[:i], r.order[i+1:]...)
	}
}

func sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return text
	}
	text = strings.ToUpper(text[:1]) + text[1:]
	if !strings.HasSuffix(text, ".") {
		text += "."
	}
	return text
}
