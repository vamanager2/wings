package pairing

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pterodactyl/wings/tunnel"
)

//go:embed assets
var assets embed.FS

const (
	DefaultSetupListen = ":8099"
	sessionCookie      = "vm2_setup"
	maxUnlockFailures  = 10 // per failure window
	failureWindow      = time.Minute
)

// Bootstrap gets an unpaired node paired. It runs Setup Mode (the local web page on
// :8099/setup) while it does so; Setup Mode turns itself off for good once a configuration
// from the Panel has been written.
type Bootstrap struct {
	Paths   Paths
	Edition string
	// FixedPanelURL is set for cloud builds: the Panel cannot be changed.
	FixedPanelURL string
	Version       string
	DataDir       string

	SetupListen string // default ":8099"; "-" disables the web page
	// Grace keeps Setup Mode up after pairing so the page can show "Connected!".
	Grace time.Duration
	Logf  func(format string, args ...any)
	HTTP  *http.Client

	// For tests.
	PollWait   time.Duration
	MinBackoff time.Duration

	mu        sync.Mutex
	status    Status
	sessions  map[string]time.Time
	failures  []time.Time
	cancelRun context.CancelFunc
	runCtx    context.Context
	claimed   chan Claim
	key       ed25519.PrivateKey
	setupCode string
	panelURL  string
	listener  net.Listener
}

func (b *Bootstrap) logf(format string, args ...any) {
	if b.Logf != nil {
		b.Logf(format, args...)
	}
}

// SetupCode returns the one-time code that unlocks the Setup Mode page.
func (b *Bootstrap) SetupCode() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.setupCode
}

// Addr is the address Setup Mode listens on (after Run has started it).
func (b *Bootstrap) Addr() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listener == nil {
		return ""
	}
	return b.listener.Addr().String()
}

// Status returns the current status.
func (b *Bootstrap) Status() Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status
}

func (b *Bootstrap) setStatus(update func(*Status)) {
	b.mu.Lock()
	update(&b.status)
	s := b.status
	b.mu.Unlock()
	if err := b.Paths.WriteStatus(s); err != nil {
		b.logf("pairing: could not write status: %v", err)
	}
}

// Run blocks until the node is paired (config.yml written) or ctx ends. It returns
// immediately when the node is already paired.
func (b *Bootstrap) Run(ctx context.Context) error {
	if b.Paths.Paired() {
		return nil
	}
	if b.Grace == 0 {
		b.Grace = 10 * time.Second
	}
	if b.SetupListen == "" {
		b.SetupListen = DefaultSetupListen
	}
	key, err := LoadOrCreateIdentity(b.Paths.Identity())
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.key = key
	b.setupCode = NewCode()
	b.sessions = map[string]time.Time{}
	b.claimed = make(chan Claim, 1)
	b.runCtx = ctx
	b.mu.Unlock()

	panelURL := b.FixedPanelURL
	if panelURL == "" {
		panelURL = b.Paths.ReadPanelURL()
	}

	var srv *http.Server
	if b.SetupListen != "-" {
		l, err := net.Listen("tcp", b.SetupListen)
		if err != nil {
			return fmt.Errorf("setup mode: %w", err)
		}
		b.mu.Lock()
		b.listener = l
		b.mu.Unlock()
		srv = &http.Server{Handler: b.Handler(), ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = srv.Serve(l) }()
	}
	b.setStatus(func(s *Status) {
		*s = Status{Phase: PhaseSetup, Edition: b.Edition, SetupCode: b.setupCode, SetupURL: b.setupURL()}
	})
	if b.listener != nil {
		b.logf("Setup Mode is on: open %s and enter the setup code %s", b.setupURL(), b.setupCode)
	}

	if panelURL != "" {
		b.startPairing(ctx, panelURL)
	}
	watch := time.NewTicker(2 * time.Second)
	defer watch.Stop()

	shutdown := func() {
		b.mu.Lock()
		if b.cancelRun != nil {
			b.cancelRun()
		}
		b.mu.Unlock()
		if srv != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = srv.Shutdown(sctx)
			cancel()
		}
	}

	for {
		select {
		case <-ctx.Done():
			shutdown()
			return ctx.Err()
		case claim := <-b.claimed:
			if err := writeFileAtomic(b.Paths.Config(), []byte(claim.Configuration), 0o600); err != nil {
				shutdown()
				return fmt.Errorf("writing configuration: %w", err)
			}
			b.setStatus(func(s *Status) {
				s.Phase, s.NodeUUID, s.PairingCode, s.CodeExpiresAt, s.Error = PhaseConnecting, claim.NodeUUID, "", time.Time{}, ""
				s.SetupCode = ""
			})
			b.logf("paired with %s as node %s", b.Status().PanelURL, claim.NodeUUID)
			if srv != nil {
				select {
				case <-time.After(b.Grace):
				case <-ctx.Done():
				}
			}
			shutdown()
			// Setup Mode is over: the code must not unlock anything any more.
			b.setStatus(func(s *Status) { s.SetupURL = "" })
			return nil
		case <-watch.C:
			// `vamanager2-node setup --panel URL` writes panel-url while the service waits.
			if b.FixedPanelURL == "" {
				if u := b.Paths.ReadPanelURL(); u != "" && u != b.currentPanel() {
					b.startPairing(ctx, u)
				}
			}
		}
	}
}

func (b *Bootstrap) setupURL() string {
	if b.listener == nil {
		return ""
	}
	_, port, _ := net.SplitHostPort(b.listener.Addr().String())
	return "http://localhost:" + port + "/setup"
}

func (b *Bootstrap) currentPanel() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.panelURL
}

// startPairing (re)starts the pairer against panelURL.
func (b *Bootstrap) startPairing(ctx context.Context, panelURL string) {
	b.mu.Lock()
	if b.cancelRun != nil {
		b.cancelRun()
	}
	rctx, cancel := context.WithCancel(ctx)
	b.cancelRun = cancel
	b.panelURL = panelURL
	key := b.key
	b.mu.Unlock()

	b.setStatus(func(s *Status) {
		s.Phase, s.PanelURL, s.PairingCode, s.CodeExpiresAt, s.Error = PhasePairing, panelURL, "", time.Time{}, ""
	})
	p := &Pairer{
		API:        &API{PanelURL: panelURL, HTTP: b.HTTP},
		Key:        key,
		System:     DetectSystem(b.Version, b.Edition, b.DataDir),
		PollWait:   b.PollWait,
		MinBackoff: b.MinBackoff,
		OnCode: func(c Code) {
			b.setStatus(func(s *Status) { s.PairingCode, s.CodeExpiresAt, s.Error = c.Code, c.ExpiresAt, "" })
			b.logf("pairing code: %s (enter it in the Panel under Nodes > Add node)", c.Code)
		},
		OnError: func(err error) {
			b.setStatus(func(s *Status) { s.Error = err.Error() })
			b.logf("pairing: %v", err)
		},
	}
	go func() {
		claim, err := p.Run(rctx)
		if err != nil {
			return
		}
		select {
		case b.claimed <- claim:
		default:
		}
	}()
}

// Handler serves the Setup Mode page and its API.
func (b *Bootstrap) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(assets, "assets")
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/setup", http.StatusFound)
	})
	mux.HandleFunc("/setup", func(w http.ResponseWriter, r *http.Request) {
		page, _ := fs.ReadFile(static, "setup.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	mux.HandleFunc("/setup/assets/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/setup/assets/")
		if name != "icon.svg" && name != "silkscreen.woff2" {
			http.NotFound(w, r)
			return
		}
		data, err := fs.ReadFile(static, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		ct := mime.TypeByExtension(name[strings.LastIndex(name, "."):])
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/setup/api/unlock", b.post(b.handleUnlock))
	mux.HandleFunc("/setup/api/state", b.authed(b.handleState))
	mux.HandleFunc("/setup/api/panel", b.post(b.authed(b.handlePanel)))
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self'; font-src 'self'; connect-src 'self'; frame-ancestors 'none'")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// post requires POST with a JSON body. Browsers cannot send that cross-site without a
// CORS preflight, which this server never approves, so it doubles as CSRF protection.
func (b *Bootstrap) post(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "Method not allowed.")
			return
		}
		if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "Expected JSON.")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		next(w, r)
	}
}

func (b *Bootstrap) authed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		b.mu.Lock()
		ok := err == nil && !b.sessions[c.Value].IsZero() && b.setupCode != ""
		b.mu.Unlock()
		if !ok {
			writeError(w, http.StatusUnauthorized, "Setup Mode is locked. Enter the setup code.")
			return
		}
		next(w, r)
	}
}

func (b *Bootstrap) handleUnlock(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request.")
		return
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	recent := b.failures[:0]
	for _, t := range b.failures {
		if now.Sub(t) < failureWindow {
			recent = append(recent, t)
		}
	}
	b.failures = recent
	if len(b.failures) >= maxUnlockFailures {
		writeError(w, http.StatusTooManyRequests, "Too many attempts. Wait a minute and try again.")
		return
	}
	got := NormalizeCode(in.Code)
	if b.setupCode == "" || subtle.ConstantTimeCompare([]byte(got), []byte(b.setupCode)) != 1 {
		b.failures = append(b.failures, now)
		writeError(w, http.StatusForbidden, "That setup code is not right.")
		return
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	token := base64.RawURLEncoding.EncodeToString(raw)
	b.sessions[token] = now
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/setup", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	writeJSONResponse(w, http.StatusOK, map[string]bool{"unlocked": true})
}

// publicState is the status without secrets.
func (b *Bootstrap) publicState() map[string]any {
	s := b.Status()
	out := map[string]any{
		"phase":        s.Phase,
		"edition":      s.Edition,
		"panel_url":    s.PanelURL,
		"panel_locked": b.FixedPanelURL != "",
		"pairing_code": s.PairingCode,
		"error":        s.Error,
	}
	if !s.CodeExpiresAt.IsZero() {
		out["code_expires_at"] = s.CodeExpiresAt
	}
	return out
}

func (b *Bootstrap) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSONResponse(w, http.StatusOK, b.publicState())
}

func (b *Bootstrap) handlePanel(w http.ResponseWriter, r *http.Request) {
	if b.FixedPanelURL != "" {
		writeError(w, http.StatusConflict, "This node always pairs with "+b.FixedPanelURL+".")
		return
	}
	var in struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request.")
		return
	}
	u, err := ValidatePanelURL(in.URL)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if _, err := (&API{PanelURL: u, HTTP: b.HTTP}).Hello(ctx); err != nil {
		msg := "Could not reach a VAManager 2.0 Panel at " + u + "."
		switch {
		case errors.Is(err, ErrNotAPanel):
			msg = u + " is reachable but is not a VAManager 2.0 Panel."
		case errors.Is(err, tunnel.ErrCloudflareBlocked):
			msg = err.Error()
		case errors.Is(err, ErrPairingClosed):
			msg = "That Panel does not accept new nodes right now."
		}
		writeError(w, http.StatusUnprocessableEntity, msg)
		return
	}
	if err := b.Paths.WritePanelURL(u); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not save the Panel address.")
		return
	}
	b.startPairing(b.runContext(), u)
	writeJSONResponse(w, http.StatusOK, b.publicState())
}

// runContext is the context pairing runs under. Pairing must outlive the HTTP request
// that started it, so it hangs off Run's context.
func (b *Bootstrap) runContext() context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.runCtx == nil {
		return context.Background()
	}
	return b.runCtx
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSONResponse(w, status, map[string]string{"error": msg})
}

func writeJSONResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
