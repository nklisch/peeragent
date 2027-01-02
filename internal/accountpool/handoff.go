package accountpool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nklisch/peeragent/internal/executil"
)

// AccountTarget is a chosen pool account and its home directory.
type AccountTarget struct {
	Name string
	Dir  string
}

// Ask is what a job's next attempt needs from the pool.
type Ask struct {
	Job    string
	Model  string
	Tried  []string
	Prefer string
	Only   string
}

// Handoff is what a fresh conversation continuing a job's work is told, so
// work already done stays done.
type Handoff struct {
	JobID         string
	StartRevision string
	Task          string
	TaskInPrompt  bool
}

// PoolOptions are what a pooled job adds to its target Options.
type PoolOptions struct {
	Pin           string
	ResumeAccount string
	Handoff       Handoff
}

const lastWordsShown = 1500

// ContinuationPrompt builds the prompt a fresh conversation continues work with
// after handing off from another account (or a broken conversation on the same
// account).
func ContinuationPrompt(provider string, handoff Handoff, lastWords, prompt string, sameAccount bool) string {
	var b strings.Builder
	where, why := "on another "+provider+" account", "that account ran out of quota or could not continue"
	if sameAccount {
		where, why = "on this account", "its saved conversation could no longer be sent to the model"
	}
	fmt.Fprintf(&b, "Note from peeragent, read before anything else: this task goes on in a fresh conversation. "+
		"An earlier conversation %s worked on it and stopped before it finished, because %s. "+
		"You do not have its history, and some of the task may already be done.\n\nBefore you change anything:\n", where, why)
	if rev := handoff.StartRevision; rev != "" {
		fmt.Fprintf(&b, "- Find what is already done. The work began at revision %s: `git log --oneline %s..HEAD` shows what was committed since; "+
			"`git status`, `git diff --staged` and `git diff` show what is staged, changed and new.\n", rev, rev)
	} else {
		b.WriteString("- Find what is already done: in Git, `git log`, `git status`, `git diff --staged` and `git diff`; otherwise the files the task names.\n")
	}
	b.WriteString("- Where the task acts outside this working tree (files written elsewhere, commands with lasting effects, messages sent), " +
		"check whether each step already happened before doing it again.\n" +
		"- Do not redo or overwrite finished work: carry on from where it stopped.\n")
	if handoff.JobID != "" {
		fmt.Fprintf(&b, "- Earlier questions and answers for this job: `peeragent messages %s`.\n", handoff.JobID)
	}
	if words := strings.TrimSpace(lastWords); words != "" {
		if runes := []rune(words); len(runes) > lastWordsShown {
			words = "…" + string(runes[len(runes)-lastWordsShown:])
		}
		fmt.Fprintf(&b, "\nThe earlier conversation's last words:\n%s\n", words)
	}
	// A replacement assignment already travels in its own launch prompt.
	// A later retry may have only a continuation instruction.
	if handoff.Task != "" && !handoff.TaskInPrompt {
		fmt.Fprintf(&b, "\nThe task the earlier conversation was working on:\n%s\n\nIts latest instruction follows.\n", strings.TrimSpace(handoff.Task))
	}
	b.WriteString("\n")
	b.WriteString(prompt)
	return b.String()
}

// JobPort connects a job's attempts to a Store.
type JobPort struct {
	// BeforeChoice checks usage after idle probes, outside pool.lock.
	BeforeChoice func(context.Context, Ask) (Ask, error)
	Store        Store
	// OnChoose names the account in the job's record before the job takes it.
	OnChoose func(account string) error
	Probe    func(ctx context.Context, account string, groups []string) (bool, error)
	Now      func() time.Time
}

const probeWaitStep = 200 * time.Millisecond

func (p JobPort) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// Next chooses the account for the job's next attempt, probing idle accounts
// first when due and waiting on any in-flight probe on the chosen account.
func (p JobPort) Next(ctx context.Context, ask Ask) (AccountTarget, *Refusal, error) {
	if err := ctx.Err(); err != nil {
		return AccountTarget{}, nil, err
	}
	preflight, cancel := context.WithTimeout(ctx, p.Store.Spec.limits().Choose)
	defer cancel()
	probed := map[string]bool{}
	for {
		p.probeBeforeChoice(preflight, ask, probed)
		if p.BeforeChoice != nil {
			var err error
			ask, err = p.BeforeChoice(ctx, ask)
			if err != nil {
				return AccountTarget{}, nil, err
			}
			p.BeforeChoice = nil
		}
		account, refusal, probing, err := p.next(ctx, ask)
		if err != nil || probing.IsZero() {
			return account, refusal, err
		}
		wait := time.NewTimer(min(probeWaitStep, max(time.Until(probing), time.Millisecond)))
		select {
		case <-ctx.Done():
			wait.Stop()
			return AccountTarget{}, nil, ctx.Err()
		case <-wait.C:
		}
	}
}

// errUnnamed aborts a choice whose account the job's record does not name yet.
var errUnnamed = errors.New("account not named in the job's record")

// next takes the account. The job's record and index entry name it first,
// outside pool.lock, since those are writes in the job's own folder behind
// the job's own lock. A choice that differs under the lock is named and made
// again.
func (p JobPort) next(ctx context.Context, ask Ask) (AccountTarget, *Refusal, time.Time, error) {
	if p.OnChoose == nil {
		return p.take(ask, nil)
	}
	name := func(account string) error {
		if err := p.OnChoose(account); err != nil {
			return fmt.Errorf("name the job's account: %w", err)
		}
		return nil
	}
	cfg, st, err := p.Store.Load()
	if err != nil {
		return AccountTarget{}, nil, time.Time{}, err
	}
	now := p.now()
	likely := Choose(p.Store.Spec, cfg, st, Request{Model: ask.Model, Tried: ask.Tried, Prefer: ask.Prefer, Only: ask.Only}, now)
	var named string
	if likely.Refusal == nil && st.Account(likely.Account).Probing(now).IsZero() {
		if err := name(likely.Account); err != nil {
			return AccountTarget{}, nil, time.Time{}, err
		}
		named = likely.Account
	}
	for {
		account, refusal, probing, err := p.take(ask, &named)
		if !errors.Is(err, errUnnamed) {
			return account, refusal, probing, err
		}
		if err := ctx.Err(); err != nil {
			return AccountTarget{}, nil, time.Time{}, err
		}
		if err := name(named); err != nil {
			return AccountTarget{}, nil, time.Time{}, err
		}
	}
}

// take chooses and takes the account under pool.lock. With named set, it
// takes only that account; any other choice goes into named with errUnnamed.
func (p JobPort) take(ask Ask, named *string) (AccountTarget, *Refusal, time.Time, error) {
	var decision Decision
	var probing time.Time
	var accountDir string
	now := p.now()
	err := p.Store.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		decision = Choose(p.Store.Spec, *cfg, *st, Request{Model: ask.Model, Tried: ask.Tried, Prefer: ask.Prefer, Only: ask.Only}, now)
		if decision.Refusal == nil {
			if probing = st.Account(decision.Account).Probing(now); !probing.IsZero() {
				return nil, nil
			}
			if named != nil && *named != decision.Account {
				*named = decision.Account
				return nil, errUnnamed
			}
			accountDir = p.Store.AccountDirFor(*cfg, decision.Account)
		}
		group := p.Store.Spec.groupOf(ask.Model)
		if decision.Refusal != nil {
			if decision.Refusal.Kind != KindQuota || decision.Refusal.Scope != ScopePool {
				return nil, nil
			}
			return []Event{{At: now, Kind: EventPoolSpent, Group: group, Model: ask.Model, Job: ask.Job, Until: decision.Refusal.ResetsAt, Text: decision.Refusal.Message}}, nil
		}
		var events []Event
		*st, events = Take(p.Store.Spec, *st, ask.Model, decision, ask.Job, now)
		if len(ask.Tried) > 0 {
			events = append(events, Event{At: now, Kind: EventHandedOff, Account: decision.Account, From: ask.Tried[len(ask.Tried)-1], Group: group, Model: ask.Model, Job: ask.Job})
		}
		return events, nil
	})
	if err != nil || decision.Refusal != nil || !probing.IsZero() {
		return AccountTarget{}, decision.Refusal, probing, err
	}
	return AccountTarget{Name: decision.Account, Dir: accountDir}, nil, time.Time{}, nil
}

// Record updates pool state from an attempt's outcome.
func (p JobPort) Record(ctx context.Context, account, model string, outcome Outcome) error {
	switch outcome.Kind {
	case KindSuccess, KindQuota, KindSignIn, KindVerification, KindBusy:
	default:
		return nil
	}
	now := p.now()
	return p.Store.Update(now, func(cfg *Config, st *State) ([]Event, error) {
		if !cfg.Has(account) {
			return nil, nil
		}
		var events []Event
		*st, events = Observe(p.Store.Spec, *st, account, model, outcome, executil.JobID(ctx), now)
		for i, e := range events {
			if e.Kind == EventHeld {
				events[i].Until, _ = FirstBack(p.Store.Spec, *cfg, *st, e.Group, now)
				events[i].Text = "account reached its limit"
			}
		}
		return events, nil
	})
}

func (p JobPort) probeBeforeChoice(ctx context.Context, ask Ask, probed map[string]bool) {
	if p.Probe == nil || !p.Store.Spec.quotaReadable() {
		return
	}
	group := p.Store.Spec.groupOf(ask.Model)
	groups := []string{group}
	req := Request{Model: ask.Model, Tried: ask.Tried, Prefer: ask.Prefer, Only: ask.Only}
	tried := map[string]bool{}
	for _, name := range ask.Tried {
		tried[name] = true
	}
	for ctx.Err() == nil {
		cfg, st, err := p.Store.Load()
		if err != nil {
			return
		}
		now := p.now()
		decision := Choose(p.Store.Spec, cfg, st, req, now)
		var targets []string
		if decision.Refusal != nil {
			if req.Only == "" {
				for _, account := range EnabledAutomatic(cfg) {
					if !tried[account.Name] && !SlotHoldUntil(p.Store.Spec, cfg, st, group, account.Name, now).IsZero() {
						targets = append(targets, account.Name)
					}
				}
			}
			if len(targets) == 0 {
				return
			}
		} else {
			targets = []string{decision.Account}
			if decision.Reason == ReasonNext {
				_, candidates := AutomaticCandidates(p.Store.Spec, cfg, st, group, tried, now)
				targets = targets[:0]
				for _, account := range candidates {
					targets = append(targets, account.Name)
				}
			}
		}
		var due []string
		for _, name := range targets {
			if !probed[name] && ProbeDue(p.Store.Spec, st, name, groups, now) {
				due = append(due, name)
			}
		}
		if len(due) == 0 {
			return
		}
		var wg sync.WaitGroup
		for _, name := range due {
			probed[name] = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = p.Probe(ctx, name, groups)
			}()
		}
		finished := make(chan struct{})
		go func() { wg.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-ctx.Done():
			return
		}
	}
}
