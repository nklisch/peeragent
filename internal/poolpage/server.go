// Package poolpage is the account pool's local page: a loopback HTTP server
// with one embedded page that shows the Antigravity accounts and signs them
// in, the JSON the page polls, and a quota feed in T3 Code's HTTP source
// shape.
//
// Its guards: it listens on 127.0.0.1 only (asked for, then checked on the
// listener); it answers only a loopback Host, so a page elsewhere cannot
// reach it through a name that resolves to 127.0.0.1; every write needs the
// per-run CSRF value the page was served with, in a header no other site
// can set without CORS, and it sends no CORS headers; a strict content
// security policy keeps the page to its own files. No response carries a
// credential or a credential's path: the pool's view names accounts and
// their folders' root, never what is in them.
package poolpage

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nklisch/peeragent/internal/accountpool"
	"github.com/nklisch/peeragent/internal/agypool"
	"github.com/nklisch/peeragent/internal/claudepool"
	"github.com/nklisch/peeragent/internal/codexpool"
)

//go:embed static
var static embed.FS

// csrfHeader carries the per-run value every write needs.
const csrfHeader = "X-Peeragent-Csrf"

// eventsShown is how many recent events the page lists.
const eventsShown = 40

// Options configure a Server.
type Options struct {
	Center      Center
	ClaudeStore *claudepool.Store
	// ClaudeOpen opens claude.ai's usage page in the named account's dedicated
	// Chromium browser profile; nil uses ClaudeStore.OpenAccount.
	ClaudeOpen func(account string) (claudepool.OpenTarget, error)
	Store      agypool.Store
	// CodexStore is the optional Codex account pool shown beside Antigravity.
	CodexStore *codexpool.Store
	// OpenLink opens a sign-in link in the designer's browser; nil leaves it
	// to the page's Open button.
	OpenLink func(link string) error
	// Probe reads an idle Antigravity account's quota (agypool.Store.ProbeQuota).
	Probe func(ctx context.Context, account string) (bool, error)
	// PrimeProbe probes one Antigravity group before a priming job runs.
	PrimeProbe func(ctx context.Context, account string, groups []string) (bool, error)
	// Prime runs one Antigravity priming job at its stagger slot.
	Prime func(ctx context.Context, account, group string) error
	// CodexProbe reads an idle Codex account's usage (codexpool.Store.ProbeQuota).
	CodexProbe func(ctx context.Context, account string) (bool, error)
	// CodexPrimeProbe probes Codex before a priming job runs.
	CodexPrimeProbe func(ctx context.Context, account string, groups []string) (bool, error)
	// CodexPrime runs one Codex priming job at its stagger slot.
	CodexPrime func(ctx context.Context, account, group string) error
	// PrimeInterval is how often the server checks for due priming slots;
	// zero defaults to one minute.
	PrimeInterval time.Duration
	// Log writes server background errors (e.g. priming failures) to the
	// journal; nil defaults to log.Printf.
	Log func(format string, args ...any)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Server is the page's HTTP handler.
type Server struct {
	cached    atomic.Pointer[PoolView]
	refreshMu sync.Mutex
	spendAt   time.Time
	// serving is set once, before Serve starts anything: token spend then
	// comes from watchSpend and never holds up a refresh.
	serving   bool
	spendRead atomic.Pointer[spendRead]
	// spendAsked is when somebody last looked at the page, in Unix seconds.
	spendAsked   atomic.Int64
	claudeProbes *prober
	opts         Options
	csrf         string
	port         int
	signIns      *relay
	codexSignIns *codexRelay
	spend        *agypool.SpendReader
	mux          *http.ServeMux
	probes       *prober
	codexProbes  *prober
	primer       *primer
}

// New makes the handler for a server listening on port.
func New(opts Options, port int) (*Server, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	s := &Server{
		opts:         opts,
		csrf:         hex.EncodeToString(raw[:]),
		port:         port,
		signIns:      newRelay(opts.Store, opts.OpenLink),
		codexSignIns: newCodexRelay(opts.CodexStore, opts.OpenLink),
		spend:        agypool.NewSpendReader(),
		probes:       newProber(opts.Probe),
		codexProbes:  newProber(opts.CodexProbe),
		primer:       newPrimer(opts),
	}
	s.codexProbes.codex = true
	mux := http.NewServeMux()
	if opts.ClaudeStore != nil {
		s.claudeProbes = newProber(opts.ClaudeStore.Probe)
		mux.HandleFunc("POST /api/claude/accounts/{name}/{action}", s.write(s.claudeAccount))
		mux.HandleFunc("POST /api/claude/split", s.write(s.claudeSplit))
		mux.HandleFunc("POST /api/claude/rebalance", s.write(s.claudeRebalance))
	}
	mux.HandleFunc("GET /api/detail/{provider}/{name}", s.detail)
	mux.HandleFunc("GET /{$}", s.page)
	if opts.Center.ModelPick != "" {
		mux.HandleFunc("GET /api/assignments", s.assignments)
	}
	mux.HandleFunc("GET /center.js", s.asset("static/center.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /split.js", s.asset("static/split.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /app.js", s.asset("static/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /app.css", s.asset("static/app.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /api/pool", s.pool)
	mux.HandleFunc("GET /t3/quota.json", s.t3)
	mux.HandleFunc("POST /api/accounts/{name}/{action}", s.write(s.account))
	mux.HandleFunc("POST /api/sign-in", s.write(s.startSignIn))
	mux.HandleFunc("POST /api/sign-in/{id}/code", s.write(s.signInCode))
	mux.HandleFunc("POST /api/sign-in/{id}/cancel", s.write(s.cancelSignIn))
	mux.HandleFunc("POST /api/codex/accounts/{name}/{action}", s.write(s.codexAccount))
	mux.HandleFunc("POST /api/codex/sign-in", s.write(s.startCodexSignIn))
	mux.HandleFunc("POST /api/codex/sign-in/{id}/cancel", s.write(s.cancelCodexSignIn))
	s.mux = mux
	return s, nil
}

// Listen binds 127.0.0.1:port and checks the bound address is loopback.
func Listen(port int) (net.Listener, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("listen on 127.0.0.1:%d: %w", port, err)
	}
	if addr, ok := listener.Addr().(*net.TCPAddr); !ok || !addr.IP.IsLoopback() {
		listener.Close()
		return nil, fmt.Errorf("refusing to serve on %s: not a loopback address", listener.Addr())
	}
	return listener, nil
}

// Serve answers on listener until ctx ends, then stops sign-ins in flight.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	server := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	// Redemption must not depend on a browser, a warm page cache or a
	// successful probe of another provider.
	if s.opts.CodexStore != nil {
		stop := s.opts.CodexStore.StartResetSchedule(ctx, s.opts.Log)
		defer stop()
	}
	s.serving = true
	spendCtx, stopSpend := context.WithCancel(ctx)
	defer stopSpend()
	go s.watchSpend(spendCtx)
	// Warm the page before accepting requests. A standalone handler (without
	// Serve) loads on demand and owns no background goroutines.
	if err := s.refresh(); err != nil {
		listener.Close()
		return err
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	go func() { done <- server.Serve(listener) }()
	if s.claudeProbes != nil {
		s.claudeProbes.start(ctx)
		defer s.claudeProbes.stop()
		defer s.remindResets(ctx)()
	}
	s.probes.start(ctx)
	defer s.probes.stop()
	s.codexProbes.start(ctx)
	defer s.codexProbes.stop()
	s.primer.start(ctx)
	defer s.primer.stop()
	for {
		select {
		case <-ticker.C:
			s.updateCache()
		case err := <-done:
			s.signIns.stopAll()
			s.codexSignIns.stopAll()
			return err
		case <-ctx.Done():
			s.signIns.stopAll()
			s.codexSignIns.stopAll()
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdown)
			return nil
		}
	}
}

// remindResets checks every minute whether a saved Claude reset needs a
// desktop reminder, whether or not the page is open.
func (s *Server) remindResets(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			if err := s.opts.ClaudeStore.RemindResets(s.now()); err != nil && ctx.Err() == nil && s.opts.Log != nil {
				s.opts.Log("saved reset reminders: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (s *Server) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now().UTC()
	}
	return time.Now().UTC()
}

// ServeHTTP refuses a foreign Host, sets the headers every answer carries and
// routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.loopbackHost(r.Host) {
		http.Error(w, "this server answers only at 127.0.0.1 or localhost", http.StatusMisdirectedRequest)
		return
	}
	h := w.Header()
	parent := s.frameOrigin(r)
	if parent == "" {
		parent = "'none'"
		h.Set("X-Frame-Options", "DENY")
	}
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors "+parent)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) loopbackHost(host string) bool {
	port := strconv.Itoa(s.port)
	return host == "127.0.0.1:"+port || host == "localhost:"+port
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	data, err := static.ReadFile("static/index.html")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	page := strings.ReplaceAll(string(data), "{{CSRF}}", s.csrf)
	page = strings.Replace(page, "{{ORIGIN}}", s.frameOrigin(r), 1)
	page = strings.Replace(page, "{{RECORD}}", strconv.FormatBool(s.opts.Center.ModelPick != ""), 1)
	// encoding/json escapes HTML delimiters, including the closing tag.
	initial := ""
	if v := s.cached.Load(); v != nil {
		data, _ := json.Marshal(s.withLiveState(v).forPage())
		initial = string(data)
	}
	page = strings.Replace(page, "{{INITIAL}}", initial, 1)
	page = strings.ReplaceAll(page, "{{HOST}}", "127.0.0.1:"+strconv.Itoa(s.port))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, page)
}

func (s *Server) asset(path, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		data, err := static.ReadFile(path)
		if path == "static/app.css" {
			data = append(data, s.opts.Center.css...)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(data)
	}
}

// CodexPoolView is the Codex account pool section shown beside Antigravity.
type CodexPoolView struct {
	codexpool.Status
	Events  []codexpool.Event `json:"events"`
	SignIns []CodexSignInView `json:"sign_ins"`
}

// PoolView is what the page polls: the pool's status, recent events newest
// first, the sign-ins in flight, each account's token spend per quota group,
// and the Codex pool when configured.
type PoolView struct {
	identities          map[string]string
	claudeRenewals      map[string]claudepool.RenewalView
	claudeRenewalsError string
	savedResetsError    string
	Claude              *claudepool.View `json:"claude,omitempty"`
	agypool.Status
	Events  []agypool.Event                 `json:"events"`
	SignIns []SignInView                    `json:"sign_ins"`
	Spend   map[string][]agypool.GroupSpend `json:"spend"`
	// SpendProblems names accounts some of whose stores could not be read.
	SpendProblems []string       `json:"spend_problems,omitempty"`
	Codex         *CodexPoolView `json:"codex,omitempty"`
	// Refreshing lists "provider/name" keys with a manual usage refresh in flight.
	Refreshing []string `json:"refreshing,omitempty"`
}

func (s *Server) activeRefreshes() []string {
	var out []string
	for _, entry := range []struct {
		provider string
		p        *prober
	}{
		{"agy", s.probes},
		{"claude", s.claudeProbes},
		{"codex", s.codexProbes},
	} {
		for _, name := range entry.p.activeManual() {
			out = append(out, entry.provider+"/"+name)
		}
	}
	return out
}

func (s *Server) withLiveState(v *PoolView) *PoolView {
	cp := *v
	cp.Refreshing = s.activeRefreshes()
	return &cp
}

// Only embed provider identities and private Claude renewal dates in the page
// and its authenticated polls. Neither the regular pool response nor the T3
// feed includes them.
func (v *PoolView) forPage() any {
	return struct {
		*PoolView
		Identities          map[string]string                 `json:"identities"`
		ClaudeRenewals      map[string]claudepool.RenewalView `json:"claude_renewals,omitempty"`
		ClaudeRenewalsError string                            `json:"claude_renewals_error,omitempty"`
		SavedResetsError    string                            `json:"saved_resets_error,omitempty"`
	}{v, v.identities, v.claudeRenewals, v.claudeRenewalsError, v.savedResetsError}
}

func (s *Server) snapshot() (*PoolView, error) {
	now := s.now()
	// Read before the accounts: a sign-in shown as done has its account signed in beside it.
	signIns, codexSignIns := s.signIns.views(), s.codexSignIns.views()
	status, err := s.opts.Store.Snapshot(now)
	if err != nil {
		return nil, err
	}
	events, err := s.opts.Store.RecentEvents(eventsShown)
	if err != nil {
		return nil, err
	}
	if events == nil {
		events = []agypool.Event{}
	}
	view := PoolView{Status: status, Events: events, SignIns: signIns, Spend: map[string][]agypool.GroupSpend{}}
	view.identities = make(map[string]string)
	addIdentities := func(provider string, cfg accountpool.Config) {
		for _, a := range cfg.Accounts {
			if a.Email != "" {
				view.identities[provider+"/"+a.Name] = a.Email
			}
		}
	}
	cfg, st, err := s.opts.Store.Load()
	if err != nil {
		return nil, err
	}
	addIdentities("agy", cfg)
	switch {
	case s.serving:
		// Reading every conversation can take minutes after a start, so the
		// page answers without it and shows it once it is there.
		if read := s.spendRead.Load(); read != nil {
			view.Spend, view.SpendProblems = read.spend, read.problems
		}
	case s.cached.Load() != nil && now.Sub(s.spendAt) < 30*time.Second:
		previous := s.cached.Load()
		view.Spend, view.SpendProblems = previous.Spend, previous.SpendProblems
	default:
		s.spendAt = now
		read := s.readSpend(context.Background(), status, st)
		view.Spend, view.SpendProblems = read.spend, read.problems
	}
	if s.opts.CodexStore != nil {
		if codexStatus, err := s.opts.CodexStore.Snapshot(now); err == nil {
			cfg, _, err := s.opts.CodexStore.Load()
			if err != nil {
				return nil, err
			}
			addIdentities("codex", cfg)
			codexEvents, err := s.opts.CodexStore.RecentEvents(eventsShown)
			if err != nil {
				return nil, err
			}
			if codexEvents == nil {
				codexEvents = []codexpool.Event{}
			}

			view.Codex = &CodexPoolView{
				Status:  codexStatus,
				Events:  codexEvents,
				SignIns: codexSignIns,
			}
		} else {
			return nil, err
		}
	}
	if store := s.opts.ClaudeStore; store != nil {
		if cv, e := store.Snapshot(now); e == nil {
			// The gateway may have read the usage, so look on every pass. A
			// busy store is no reason to hide the page: the next pass retries.
			_ = store.ReleaseRefilled(cv, now)
			_ = store.MarkCleared(cv, now)
			if err := store.AddSavedResets(&cv, now); err != nil {
				view.savedResetsError = err.Error()
			}
			view.Claude = &cv
			for name, identity := range store.PageIdentities(cv.Accounts) {
				view.identities["claude/"+name] = identity
			}
			if renewals, rerr := store.EvaluateRenewals(now); rerr != nil {
				view.claudeRenewalsError = rerr.Error()
			} else if len(renewals) > 0 {
				view.claudeRenewals = renewals
			}
		} else {
			return nil, e
		}
	}
	return &view, nil
}

type spendRead struct {
	spend    map[string][]agypool.GroupSpend
	problems []string
}

func (s *Server) readSpend(ctx context.Context, status agypool.Status, st agypool.State) *spendRead {
	read := &spendRead{spend: map[string][]agypool.GroupSpend{}}
	for _, account := range status.Accounts {
		if ctx.Err() != nil {
			break
		}
		records, err := s.spend.Read(s.opts.Store.AccountDir(account.Name), agypool.SpendSince(st.Accounts[account.Name], status.Now))
		if err != nil {
			read.problems = append(read.problems, account.Name)
		}
		read.spend[account.Name] = agypool.AccountSpend(records, st.Accounts[account.Name], status.Now)
	}
	return read
}

// spendLooked is how long after a look at the page its token spend is kept up.
const spendLooked = 2 * time.Minute

// watchSpend keeps each Antigravity account's token spend beside the page while
// somebody looks at it. The first look after a start waits minutes for it and
// shows the rest meanwhile: reading every conversation is gigabytes.
// Stopping does not wait for it: a read in flight changes nothing.
func (s *Server) watchSpend(ctx context.Context) {
	for ctx.Err() == nil {
		now := s.now()
		if now.Unix()-s.spendAsked.Load() > int64(spendLooked.Seconds()) {
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
			continue
		}
		status, err := s.opts.Store.Snapshot(now)
		if err == nil {
			var st agypool.State
			if _, st, err = s.opts.Store.Load(); err == nil {
				if read := s.readSpend(ctx, status, st); ctx.Err() == nil {
					s.spendRead.Store(read)
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(30 * time.Second):
		}
	}
}

func (s *Server) updateCache() {
	if err := s.refresh(); err != nil {
		logger := s.opts.Log
		if logger == nil {
			logger = log.Printf
		}
		logger("refresh account page: %v", err)
	}
}

func (s *Server) refresh() error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	v, err := s.snapshot()
	if err == nil {
		s.cached.Store(v)
	}
	return err
}

func (s *Server) pool(w http.ResponseWriter, r *http.Request) {
	s.spendAsked.Store(s.now().Unix())
	v := s.cached.Load()
	if v == nil {
		s.refreshMu.Lock()
		var err error
		v, err = s.snapshot()
		s.refreshMu.Unlock()
		if err != nil {
			writeError(w, 500, err)
			return
		}
	}
	// Only an open page requests probes. The background refresh never does.
	s.probes.idle(v.Status)
	if v.Codex != nil {
		s.codexProbes.idle(v.Codex.Status)
	}
	if v.Claude != nil {
		status := accountpool.Status{Now: v.Now, QuotaReadable: true}
		for _, a := range v.Claude.Accounts {
			status.Accounts = append(status.Accounts, a.AccountStatus)
		}
		s.claudeProbes.idle(status)
	}
	live := s.withLiveState(v)
	if s.fromPage(r) {
		writeJSON(w, 200, live.forPage())
		return
	}
	writeJSON(w, 200, live)
}

// write guards a route that changes something: the CSRF header must match,
// and an Origin, when the browser sends one, must be this server.
func (s *Server) write(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeader)), []byte(s.csrf)) != 1 {
			writeError(w, http.StatusForbidden, errors.New("this change needs the page's CSRF value; reload the page"))
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
			writeError(w, http.StatusForbidden, errors.New("this change came from another site"))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		next(w, r)
		if s.cached.Load() != nil {
			s.updateCache()
		}
	}
}

type accountRequest struct {
	Priority   *int       `json:"priority"`
	Confirm    string     `json:"confirm"`
	Scheduled  *bool      `json:"scheduled"`
	At         *time.Time `json:"at"`
	Planned    *bool      `json:"planned"`
	CreditID   string     `json:"credit_id"`
	Stop5h     *int       `json:"stop_5h"`
	StopWeekly *int       `json:"stop_weekly"`
}

func (r accountRequest) thresholds() accountpool.Thresholds {
	return accountpool.Thresholds{
		Stop5h:     r.Stop5h,
		StopWeekly: r.StopWeekly,
	}
}

func (s *Server) refreshAccount(ctx context.Context, p *prober, name string, fn func(context.Context, string) (string, error)) (string, error) {
	done, ok := p.begin(name)
	if !ok {
		return "", fmt.Errorf("a usage read is already running for %s", name)
	}
	defer done()
	said, err := fn(ctx, name)
	if err != nil {
		return "", err
	}
	if said == "" {
		said = "Usage refreshed"
	}
	return said, nil
}

// account runs one Antigravity account command: enable, disable, priority,
// thresholds, refresh, test or remove.
func (s *Server) account(w http.ResponseWriter, r *http.Request) {
	name, action := r.PathValue("name"), r.PathValue("action")
	var req accountRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	store := s.opts.Store
	var said string
	var err error
	switch action {
	case "enable", "disable":
		said, err = store.SetEnabled(name, action == "enable")
	case "priority":
		if req.Priority == nil {
			writeError(w, http.StatusBadRequest, errors.New("priority needs a whole number"))
			return
		}
		said, err = store.SetPriority(name, *req.Priority)
	case "thresholds":
		said, err = store.SetThresholds(name, req.thresholds())
	case "refresh":
		said, err = s.refreshAccount(r.Context(), s.probes, name, func(ctx context.Context, name string) (string, error) {
			res, err := store.Refresh(ctx, name)
			if err != nil {
				return "", err
			}
			return res.Message(), nil
		})
	case "test":
		outcome, testErr := store.Test(r.Context(), name)
		err = testErr
		if err == nil {
			if problem := agypool.ProbeError(name, outcome); problem != nil {
				said = problem.Error()
			} else {
				said = store.TestedLine(name)
			}
		}
	case "remove":
		if req.Confirm != name {
			writeError(w, http.StatusBadRequest, fmt.Errorf("type %s to remove it", name))
			return
		}
		err = store.Remove(name)
		said = "Removed " + name + " and deleted its folder"
	default:
		writeError(w, http.StatusNotFound, fmt.Errorf("no account action %q", action))
		return
	}
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": said})
}

// codexAccount runs one Codex account action: enable, disable, priority,
// thresholds, test, reset (explicit user-confirmed reset credit claim), or remove.
func (s *Server) codexAccount(w http.ResponseWriter, r *http.Request) {
	if s.opts.CodexStore == nil {
		writeError(w, http.StatusNotFound, errors.New("Codex account pool is not enabled on this server"))
		return
	}
	name, action := r.PathValue("name"), r.PathValue("action")
	var req accountRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	store := *s.opts.CodexStore
	var said string
	var err error
	switch action {
	case "enable", "disable":
		said, err = store.SetEnabled(name, action == "enable")
	case "priority":
		if req.Priority == nil {
			writeError(w, http.StatusBadRequest, errors.New("priority needs a whole number"))
			return
		}
		said, err = store.SetPriority(name, *req.Priority)
	case "thresholds":
		said, err = store.SetThresholds(name, req.thresholds())
	case "test":
		outcome, testErr := store.Test(r.Context(), name)
		err = testErr
		if err == nil {
			if problem := codexpool.ProbeError(name, outcome); problem != nil {
				said = problem.Error()
			} else {
				said = store.TestedLine(name)
			}
		}
	case "refresh":
		said, err = s.refreshAccount(r.Context(), s.codexProbes, name, func(ctx context.Context, name string) (string, error) {
			if err := store.Refresh(ctx, name); err != nil {
				return "", err
			}
			return "Usage refreshed", nil
		})
	case "schedule-reset":
		if req.Scheduled == nil || *req.Scheduled && (req.Confirm != req.CreditID || req.At != nil && req.At.IsZero()) {
			writeError(w, http.StatusBadRequest, errors.New("confirm the credit and its schedule"))
			return
		}
		var at time.Time
		if req.At != nil {
			at = *req.At
		}
		err = store.ScheduleReset(name, req.CreditID, *req.Scheduled, at)
		said = "Reset schedule cancelled"
		if *req.Scheduled {
			said = "Reset scheduled before expiry"
		}
	case "plan-reset":
		if req.Planned == nil {
			writeError(w, http.StatusBadRequest, errors.New("choose whether to plan this credit"))
			return
		}
		err = store.PlanReset(name, req.CreditID, *req.Planned)
		said = "Automatic reset removed"
		if *req.Planned {
			said = "Reset planned for this account’s limit"
		}
	case "reset":
		said, err = store.ClaimReset(r.Context(), name, req.CreditID)
	case "remove":
		if req.Confirm != name {
			writeError(w, http.StatusBadRequest, fmt.Errorf("type %s to remove it", name))
			return
		}
		var external bool
		external, err = store.Remove(name)
		if external {
			said = "Removed " + name + " from the pool (kept its existing Codex folder)"
		} else {
			said = "Removed " + name + " and deleted its folder"
		}
	default:
		writeError(w, http.StatusNotFound, fmt.Errorf("no account action %q", action))
		return
	}
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": said})
}

type codexSignInRequest struct {
	Account string `json:"account"`
	Name    string `json:"name"`
	// Device asks for a device-code sign-in, for a browser on another
	// machine; the default is the browser sign-in.
	Device bool `json:"device"`
}

func (s *Server) startCodexSignIn(w http.ResponseWriter, r *http.Request) {
	var req codexSignInRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	view, err := s.codexSignIns.start(strings.TrimSpace(req.Account), strings.TrimSpace(req.Name), req.Device)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) cancelCodexSignIn(w http.ResponseWriter, r *http.Request) {
	s.codexSignIns.cancel(r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]string{"message": "Sign-in cancelled"})
}

type signInRequest struct {
	// Account is the account to sign in again; empty adds a new one.
	Account string `json:"account"`
	Code    string `json:"code"`
}

func (s *Server) startSignIn(w http.ResponseWriter, r *http.Request) {
	var req signInRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	view, err := s.signIns.start(req.Account)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) signInCode(w http.ResponseWriter, r *http.Request) {
	var req signInRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	view, err := s.signIns.code(r.PathValue("id"), req.Code)
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) cancelSignIn(w http.ResponseWriter, r *http.Request) {
	s.signIns.cancel(r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]string{"message": "Sign-in cancelled"})
}

func decode(r *http.Request, into any) error {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	return json.Unmarshal(data, into)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
