package claudepool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxBody            = 128 << 20
	requestsPerSession = 40
	requestsPerAccount = 80
	patience           = 15 * time.Minute
	// providerPatience is the longest wait a failing provider can ask for
	// here; a longer one goes to the client, which retries by itself.
	providerPatience = 30 * time.Second
)

type gateway struct {
	store        Store
	source       string
	upstream     string
	client       *http.Client
	wait         func(context.Context, time.Duration) bool
	branches     branches
	starts       starts
	slots        requestSlots
	accounts     requestSlots
	traffic      trafficCounters
	transactions transactions
	// compressTo is the only upstream whose requests may be compressed.
	compressTo      string
	compressRefused atomic.Bool
	// drain is how long a stop waits for the answers already running.
	drain time.Duration
	// saveEvery is how often an ordinary answer's readings reach the disk;
	// zero writes each at once.
	saveEvery time.Duration
}

type timedConn struct{ net.Conn }

func (c timedConn) Read(b []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(patience)); err != nil {
		return 0, err
	}
	return c.Conn.Read(b)
}
func (c timedConn) Write(b []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(patience)); err != nil {
		return 0, err
	}
	return c.Conn.Write(b)
}

func pause(ctx context.Context, delay time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

func newGateway(s Store, source string) *gateway {
	dialer := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			MaxIdleConnsPerHost: requestsPerAccount,
			IdleConnTimeout:     90 * time.Second, ResponseHeaderTimeout: patience, TLSHandshakeTimeout: 30 * time.Second,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := dialer.DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return timedConn{c}, nil
			},
		},
	}
	return &gateway{store: s, source: source, upstream: anthropic, compressTo: anthropic, drain: DrainLimit, saveEvery: saveEvery, client: client, wait: pause}
}

// Serve is an explicit cutover action. Neither installing the binary nor
// starting the pool page ever binds the Messages socket.
func (s Store) Serve(ctx context.Context) error {
	source, err := sourceDir()
	if err != nil {
		return err
	}
	ln, err := listen()
	if err != nil {
		return err
	}
	defer ln.Close()
	local, err := privateRead(filepath.Join(source, "placeholder_token"))
	if err != nil || len(bytes.TrimSpace(local)) == 0 || s.moving() {
		return invalidStore
	}
	g := newGateway(s, source)
	return g.run(ctx, ln)
}

func (g *gateway) run(ctx context.Context, ln net.Listener) error {
	pid := g.store.Path("gateway.pid")
	if privateWrite(pid, []byte(strconv.Itoa(os.Getpid()))) != nil {
		return invalidStore
	}
	defer os.Remove(pid)
	defer g.client.CloseIdleConnections()
	// Requests outlive the order to stop, for as long as drain allows.
	requests, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	server := &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: patience, IdleTimeout: 90 * time.Second,
		MaxHeaderBytes: 64 << 10, ErrorLog: log.New(io.Discard, "", 0), BaseContext: func(net.Listener) context.Context { return requests }}
	stopping, end := context.WithCancel(ctx)
	defer end()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-stopping.Done()
		limit, done := context.WithTimeout(requests, g.drain)
		defer done()
		if server.Shutdown(limit) != nil {
			_ = server.Close()
		}
	}()
	go g.poll(ctx)
	go g.reportTraffic(requests)
	go g.save(requests)
	err := server.Serve(ln)
	end()
	<-drained
	g.flush()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return errors.New("Claude gateway stopped unexpectedly")
	}
	return nil
}

func (g *gateway) poll(ctx context.Context) {
	for ctx.Err() == nil {
		v, err := g.store.Snapshot(time.Now().UTC())
		if err == nil {
			for _, a := range v.Accounts {
				retry := a.SignIn != "signed_in" && time.Since(a.SignInSince) >= signInRetry && !missingLogin(g.store.ManagedAccountDir(a.Name))
				if a.Enabled && a.QuotaProbeDue && (a.SignIn == "signed_in" || retry) {
					_, _ = g.store.Probe(ctx, a.Name)
					if !pause(ctx, 2*time.Second) {
						return
					}
				}
			}
		}
		if !pause(ctx, 10*time.Second) {
			return
		}
	}
}

type message struct {
	Model    string
	family   string
	Metadata struct {
		User json.RawMessage `json:"user_id"`
	}
	user map[string]json.RawMessage
	raw  []byte
	// compress is the pool's setting when this attempt was routed.
	compress bool
}

func (m *message) route(r *http.Request) branch {
	key := branch{r.Header.Get("X-Claude-Code-Session-Id"), r.Header.Get("X-Claude-Code-Agent-Id"), general}
	for _, part := range strings.FieldsFunc(strings.ToLower(m.Model), func(c rune) bool { return c == '-' || c == '[' || c == '_' }) {
		if model(part) {
			key.family = part
			break
		}
	}
	var user string
	if json.Unmarshal(m.Metadata.User, &user) == nil && json.Unmarshal([]byte(user), &m.user) == nil {
		var id string
		if json.Unmarshal(m.user["session_id"], &id) == nil && id != "" {
			key.session = id
		}
	}
	return key
}

// Rewrite only Claude Code's embedded account identity. Keep arbitrary
// tool arguments (including large integers), device and session IDs intact.
func (m *message) body(uuid string) ([]byte, error) {
	original, ok := m.user["account_uuid"]
	if !ok || uuid == "" {
		return m.raw, nil
	}
	id, _ := json.Marshal(uuid)
	if bytes.Equal(original, id) {
		return m.raw, nil
	}
	m.user["account_uuid"] = id
	user, err := json.Marshal(m.user)
	m.user["account_uuid"] = original
	if err != nil {
		return nil, invalidStore
	}
	encoded, _ := json.Marshal(string(user))
	// The decoder captured the exact quoted user_id token. If unique, we
	// can copy everything around it verbatim, even multi-megabyte prompts.
	if before, after, found := bytes.Cut(m.raw, m.Metadata.User); found && !bytes.Contains(after, m.Metadata.User) {
		out := make([]byte, 0, len(before)+len(encoded)+len(after))
		out = append(out, before...)
		out = append(out, encoded...)
		return append(out, after...), nil
	}
	// A tool or message may contain the same string. In that case let
	// encoding/json locate the correct field by its full path.
	var root, meta map[string]json.RawMessage
	if json.Unmarshal(m.raw, &root) != nil || json.Unmarshal(root["metadata"], &meta) != nil {
		return nil, invalidStore
	}
	meta["user_id"] = encoded
	root["metadata"], err = json.Marshal(meta)
	if err != nil {
		return nil, invalidStore
	}
	return json.Marshal(root)
}

// send posts packed, the compressed body, when there is one. An encoding
// refusal and an invalid request can share a status, so a refused request is
// sent once more as it was: only if that succeeds was the encoding at fault,
// and this process then compresses nothing more.
func (g *gateway) send(r *http.Request, access string, body, packed []byte) (*http.Response, error) {
	if packed == nil || g.compressRefused.Load() {
		return g.post(r, access, body, "")
	}
	resp, err := g.post(r, access, packed, "gzip")
	if err != nil || resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnsupportedMediaType {
		return resp, err
	}
	resp.Body.Close()
	resp, err = g.post(r, access, body, "")
	if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && !g.compressRefused.Swap(true) {
		log.Print("Anthropic refused a compressed request; sending uncompressed until the gateway restarts")
	}
	return resp, err
}

func (g *gateway) post(r *http.Request, access string, body []byte, encoding string) (*http.Response, error) {
	url := g.upstream + r.URL.Path
	if r.URL.Query().Get("beta") == "true" {
		url += "?beta=true"
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, values := range r.Header {
		switch strings.ToLower(k) {
		case "content-type", "accept", "user-agent", "anthropic-version", "anthropic-beta", "anthropic-dangerous-direct-browser-access", "x-app", "x-client-request-id", "x-request-id", "x-claude-code-session-id", "x-claude-code-agent-id", "x-claude-code-parent-agent-id":
			req.Header[k] = values
		default:
			if strings.HasPrefix(strings.ToLower(k), "x-stainless-") {
				req.Header[k] = values
			}
		}
	}
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	req.Header.Set("Authorization", "Bearer "+access)
	beta := strings.Join(req.Header.Values("Anthropic-Beta"), ",")
	if !strings.Contains(beta, "oauth-2025-04-20") {
		req.Header.Set("Anthropic-Beta", strings.TrimPrefix(beta+",oauth-2025-04-20", ","))
	}
	return g.client.Do(req)
}

func (g *gateway) attempt(r *http.Request, name, uuid string, m *message) (*http.Response, observation) {
	ctx := r.Context()
	body, err := m.body(uuid)
	if err != nil {
		return nil, observation{status: 400}
	}
	packed := g.pack(body, m.compress)
	var rejected string
	for attempt := 0; attempt < 3; attempt++ {
		access, err := g.store.access(ctx, name, rejected)
		if err != nil {
			if errors.Is(err, signIn) {
				return nil, observation{status: 401}
			}
			// Local contention, lock timeouts, move fences, or local CLI errors
			// must never record a provider cooldown on a working account.
			return nil, observation{status: 503, skip: true}
		}
		resp, err := g.send(r, access, body, packed)
		o := observation{status: 502}
		if err == nil {
			o = observe(resp.StatusCode, resp.Header, time.Now().UTC(), m.family)
			if resp.StatusCode == http.StatusTooManyRequests {
				g.traffic.limited.Add(1)
			}
			if o.status == 401 && rejected == "" && attempt < 2 {
				resp.Body.Close()
				rejected = access
				continue
			}
		}
		// A bare Fable 429 may be the model week. Keep the normal retry
		// schedule, but never cool unrelated models on that evidence.
		if !o.transient() {
			return resp, o
		}
		if o.status == 429 && m.family == "fable" &&
			(o.after > 0 || attempt == 2) {
			delay := o.after
			if delay == 0 {
				delay = 30 * time.Second
			}
			o.holds[m.family] = time.Now().UTC().Add(delay)
		}
		if attempt == 2 || o.after > patience || o.providerFault() && o.after > providerPatience {
			return resp, o
		}
		if resp != nil {
			resp.Body.Close()
		}
		if o.after > 0 {
			if g.record(name, o, time.Now().UTC()) != nil {
				return nil, o
			}
		}
		if !g.wait(ctx, max(o.after, 2*time.Second<<attempt)) {
			return nil, o
		}
		// Another request may have hit a hard hold while this one slept.
		cfg, st, err := g.load()
		account, ok := cfg.Find(name)
		a := st.Account(name)
		now := time.Now()
		if err != nil || !ok || !account.Enabled || a.Cooling(now) || a.SignInBlocked() || now.Before(a.Groups[general].HeldUntil) || now.Before(a.Groups[m.family].HeldUntil) {
			return nil, observation{status: 503, skip: true}
		}
	}
	return nil, observation{status: 502}
}

func problem(w http.ResponseWriter, status int, until time.Time) {
	writeProblem(w, status, until, http.StatusText(status))
}

func writeProblem(w http.ResponseWriter, status int, until time.Time, message string) {
	kind := "api_error"
	switch status {
	case 400, 413, 415:
		kind = "invalid_request_error"
	case 401:
		kind = "authentication_error"
	case 403:
		kind = "permission_error"
	case 404:
		kind = "not_found_error"
	case 429:
		kind = "rate_limit_error"
	case 529:
		kind = "overloaded_error"
	}
	if !until.IsZero() {
		w.Header().Set("Retry-After", strconv.Itoa(max(0, int(math.Ceil(time.Until(until).Seconds())))))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": "Claude gateway: " + message}})
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	grant, ok := authorize(g.source, r)
	if !ok {
		problem(w, 401, time.Time{})
		return
	}
	turn := r.URL.Path == "/v1/messages"
	post := r.Method == "POST" && (turn || r.URL.Path == "/v1/messages/count_tokens")
	if !post && !(r.Method == "GET" && r.URL.Path == "/v1/models") {
		problem(w, 404, time.Time{})
		return
	}
	// Reserve before buffering the body. All subagents share their session's
	// allowance, so one busy parent can only queue its own children.
	headerSession := r.Header.Get("X-Claude-Code-Session-Id")
	release, _ := g.slots.acquire(r.Context(), headerSession, requestsPerSession)
	if release == nil {
		return
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	var msg message
	if post {
		var err error
		msg.raw, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			problem(w, 413, time.Time{})
			return
		}
		var status int
		if msg.raw, status = unpack(msg.raw, r.Header.Values("Content-Encoding"), maxBody); status != 0 {
			problem(w, status, time.Time{})
			return
		}
		if json.Unmarshal(msg.raw, &msg) != nil || msg.Model == "" {
			problem(w, 400, time.Time{})
			return
		}
	}
	key := msg.route(r)
	// Claude Code can supply the session in metadata alone. Release the
	// provisional slot first so conflicting IDs cannot deadlock two queues.
	if key.session != headerSession {
		release()
		release, _ = g.slots.acquire(r.Context(), key.session, requestsPerSession)
		if release == nil {
			return
		}
	}
	msg.family = key.family
	// One allowance per subscription across sessions, models and aliases.
	var accountKey string
	var freeAccount func()
	defer func() {
		if freeAccount != nil {
			freeAccount()
		}
	}()
	tried := map[string]bool{}
	last := 0
	for r.Context().Err() == nil {
		cfg, st, err := g.load()
		if err != nil || g.store.moving() {
			problem(w, 503, time.Time{})
			return
		}
		now := time.Now().UTC()
		v := snapshot(cfg, st, now)
		pin, strict := v.pin(grant, key.agent)
		if strict && pin == "" {
			problem(w, 403, time.Time{})
			return
		}
		distributed := !strict && grant.Mode == "distribute" && key.session != ""
		split := cfg.ClaudeSplit.Enabled && !strict && !distributed && key.family != "fable"
		var ranked []Account
		if split {
			ranked = g.store.splitAccounts(v.Accounts, cfg.ClaudeSplit.Top)
			v.firstBack(key.family, ranked, now)
			v.firstBack(general, ranked, now)
		}
		retry := v.FirstBack[key.family]
		scope, group := "pool", general
		if pin != "" {
			scope = "account"
			for _, a := range v.Accounts {
				if a.Name == pin {
					_, retry = a.blocked(key.family, true)
					if a.available(general, true) {
						group = key.family
					}
				}
			}
		} else if back := v.FirstBack[general]; !back.IsZero() && !back.After(now) {
			group = key.family
		}
		var name, session string
		if split {
			if key.session != "" {
				session = digest(key.session)
			}
			var release func()
			members := g.store.splitMembers(ranked, key.family, cfg.ClaudeSplit, tried)
			name, release = g.starts.choose(v, members, st.ClaudeSessions, tried, session, key.family, now, turn)
			if release != nil {
				defer release()
			}
		} else {
			for i, a := range v.Accounts {
				if tried[a.Name] {
					v.Accounts[i].Enabled = false
				}
			}
			if distributed {
				name = g.branches.choose(v, key, now, turn)
			} else {
				name = v.Choose(key.family, v.Routes[key.family], pin)
			}
		}
		if name == "" {
			if last == 0 {
				last = 503
				if retry.After(now) {
					last = 429
				}
			}
			if last == 429 && retry.After(now) {
				writeProblem(w, last, retry, scope+" usage limit ("+group+")")
			} else {
				problem(w, last, retry)
			}
			return
		}
		uuid := identity(g.store.ManagedAccountDir(name))
		bucket := "subscription/" + uuid
		if uuid == "" {
			bucket = "account/" + name
		}
		if freeAccount == nil || accountKey != bucket {
			if freeAccount != nil {
				freeAccount()
			}
			accountKey = bucket
			var waited bool
			freeAccount, waited = g.accounts.acquire(r.Context(), bucket, requestsPerAccount)
			if freeAccount == nil {
				return
			}
			// A login, provider hold or route may have changed while queued.
			if waited {
				continue
			}
		}
		// A branch reservation balances concurrent first turns. Release a
		// failed attempt unless a later turn already renewed that assignment.
		accepted := false
		if distributed && turn {
			defer func() {
				if !accepted {
					g.branches.release(key, assignment{name, now})
				}
			}()
		}
		tried[name] = true
		msg.compress = cfg.ClaudeCompress
		resp, o := g.attempt(r, name, uuid, &msg)
		if r.Context().Err() != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return
		}
		if o.skip {
			freeAccount()
			freeAccount = nil
			last = o.status
			continue
		}
		err = g.record(name, o, time.Now().UTC())
		if o.failover() {
			freeAccount()
			freeAccount = nil
			if resp != nil {
				resp.Body.Close()
			}
			if err != nil {
				problem(w, 503, time.Time{})
				return
			}
			last = o.status
			continue
		}
		if resp == nil || o.status < 200 || o.status >= 300 {
			if resp != nil {
				defer resp.Body.Close()
				switch o.status {
				case 400, 404, 413, 422:
					passError(w, resp)
					return
				}
			}
			if o.status < 400 || o.status > 599 {
				o.status = 502
			}
			if !o.providerFault() {
				problem(w, o.status, time.Time{})
				return
			}
			var until time.Time
			if o.after > 0 {
				until = time.Now().Add(o.after)
			}
			writeProblem(w, o.status, until, fmt.Sprintf("Anthropic failed or could not be reached (%d); this is not a usage limit and no account is paused for it", o.status))
			return
		}
		msg = message{}
		// net/http keeps the original request reachable through resp.
		resp.Request = nil
		if relay(w, resp) && turn && err == nil {
			accepted = true
			g.traffic.completed.Add(1)
			if err := g.commit(name, key.family, st.Active, !strict && !distributed && !split, session, now); err != nil {
				log.Print("Claude gateway could not save routing state")
			}
		}
		return
	}
}

// passError hands on the provider's own words about a request it refused.
// Claude Code reads them: "prompt is too long" is how it knows to compact.
func passError(w http.ResponseWriter, resp *http.Response) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || !json.Valid(body) {
		problem(w, resp.StatusCode, time.Time{})
		return
	}
	for _, k := range []string{"Request-Id", "X-Should-Retry"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// Once headers are sent there is no path back to the retry loop. Observe
// event names only, with a bounded tail even on huge, unbroken data lines.
func relay(w http.ResponseWriter, resp *http.Response) bool {
	defer resp.Body.Close()
	for _, k := range []string{"Content-Type", "Request-Id", "X-Request-Id", "Retry-After"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	stream := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	w.WriteHeader(resp.StatusCode)
	ctrl := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	var line []byte
	stopped, failed := false, false
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if stream {
				for _, b := range buf[:n] {
					if b == '\n' {
						switch strings.TrimSpace(string(line)) {
						case "event: message_stop", "event:message_stop":
							stopped = true
						case "event: error", "event:error":
							failed = true
						}
						line = line[:0]
					} else if len(line) < 64 {
						line = append(line, b)
					}
				}
			}
			_ = ctrl.SetWriteDeadline(time.Now().Add(patience))
			if _, e := w.Write(buf[:n]); e != nil || ctrl.Flush() != nil {
				return false
			}
		}
		if err != nil {
			if err != io.EOF || stream && !stopped && !failed {
				panic(http.ErrAbortHandler)
			}
			return !failed && (stopped || !stream)
		}
	}
}
