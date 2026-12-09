package pairing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pterodactyl/wings/tunnel"
)

var codePattern = regexp.MustCompile(`^[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{4}$`)

func TestNewCodeFormat(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		c := NewCode()
		if !codePattern.MatchString(c) {
			t.Fatalf("bad code %q", c)
		}
		if strings.ContainsAny(c, "0O1IL") {
			t.Fatalf("code %q has an ambiguous character", c)
		}
		seen[c] = true
	}
	if len(seen) < 1990 {
		t.Fatalf("codes are not random enough: %d unique of 2000", len(seen))
	}
}

func TestNormalizeCode(t *testing.T) {
	cases := map[string]string{
		"bxks-7q4m":   "BXKS-7Q4M",
		" BXKS 7Q4M ": "BXKS-7Q4M",
		"BXKS7Q4M":    "BXKS-7Q4M",
		"BXKS-7Q4":    "",
		"BXKS-7Q40":   "", // 0 is not in the alphabet
		"BXKS-7Q4MM":  "",
	}
	for in, want := range cases {
		if got := NormalizeCode(in); got != want {
			t.Errorf("NormalizeCode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidatePanelURL(t *testing.T) {
	for in, want := range map[string]string{
		"panel.example.com":              "https://panel.example.com",
		"https://panel.example.com/":     "https://panel.example.com",
		"http://10.0.0.2:8080/?x=1#frag": "http://10.0.0.2:8080",
	} {
		got, err := ValidatePanelURL(in)
		if err != nil || got != want {
			t.Errorf("ValidatePanelURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ftp://x", "https://"} {
		if _, err := ValidatePanelURL(bad); err == nil {
			t.Errorf("ValidatePanelURL(%q) should fail", bad)
		}
	}
}

func TestIdentityPersists(t *testing.T) {
	p := Paths{Dir: t.TempDir()}
	a, err := LoadOrCreateIdentity(p.Identity())
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreateIdentity(p.Identity())
	if err != nil {
		t.Fatal(err)
	}
	if !a.Equal(b) {
		t.Fatal("identity changed between loads")
	}
	if fi, _ := os.Stat(p.Identity()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("identity mode %v, want 0600", fi.Mode().Perm())
	}
}

// fakePanel implements the node-facing pairing endpoints.
type fakePanel struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	codes    []*fakeCode
	ttl      time.Duration
	pairing  bool
	lastKey  string
	requests int
}

type fakeCode struct {
	id, code, token string
	expires         time.Time
	claimed         bool
}

func newFakePanel(t *testing.T) *fakePanel {
	f := &fakePanel{t: t, ttl: time.Minute, pairing: true}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/node/hello", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(HelloInfo{Product: Product, Name: "Test Panel", Pairing: f.pairing})
	})
	mux.HandleFunc("/api/node/pairing", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			PublicKey string     `json:"public_key"`
			Timestamp int64      `json:"timestamp"`
			Signature string     `json:"signature"`
			System    SystemInfo `json:"system"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		pub, _ := base64.StdEncoding.DecodeString(in.PublicKey)
		sig, _ := base64.StdEncoding.DecodeString(in.Signature)
		if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, SignedMessage("pair", in.PublicKey, in.Timestamp), sig) {
			http.Error(w, "bad signature", http.StatusUnprocessableEntity)
			return
		}
		f.mu.Lock()
		f.requests++
		f.lastKey = in.PublicKey
		c := &fakeCode{id: NewCode(), code: NewCode(), token: NewCode(), expires: time.Now().Add(f.ttl)}
		f.codes = append(f.codes, c)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(Code{ID: c.id, Code: c.code, ExpiresAt: c.expires, PollToken: c.token})
	})
	mux.HandleFunc("/api/node/pairing/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/node/pairing/")
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.codes {
			if c.id != id {
				continue
			}
			if r.Header.Get("Authorization") != "Bearer "+c.token {
				http.Error(w, "nope", http.StatusForbidden)
				return
			}
			switch {
			case c.claimed:
				_ = json.NewEncoder(w).Encode(PollResult{Status: "claimed", NodeUUID: "node-" + c.code, Configuration: "uuid: node-" + c.code + "\n"})
			case time.Now().After(c.expires):
				_ = json.NewEncoder(w).Encode(PollResult{Status: "expired"})
			default:
				_ = json.NewEncoder(w).Encode(PollResult{Status: "pending"})
			}
			return
		}
		http.NotFound(w, r)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePanel) claim(code string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.codes {
		if c.code == code && !c.claimed && time.Now().Before(c.expires) {
			c.claimed = true
			return true
		}
	}
	return false
}

func (f *fakePanel) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestPairerRefreshesExpiredCodes(t *testing.T) {
	f := newFakePanel(t)
	f.ttl = 150 * time.Millisecond
	_, key, _ := ed25519.GenerateKey(nil)

	var mu sync.Mutex
	var codes []string
	p := &Pairer{API: &API{PanelURL: f.srv.URL}, Key: key, PollWait: time.Second, MinBackoff: 10 * time.Millisecond,
		OnCode: func(c Code) { mu.Lock(); codes = append(codes, c.Code); mu.Unlock() }}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan Claim, 1)
	go func() {
		c, err := p.Run(ctx)
		if err == nil {
			done <- c
		}
	}()
	waitFor(t, "a second code after expiry", func() bool { return f.count() >= 2 })

	// Expired codes can no longer be claimed; the newest one can.
	mu.Lock()
	first, latest := codes[0], codes[len(codes)-1]
	mu.Unlock()
	if f.claim(first) {
		t.Fatal("expired code was claimable")
	}
	f.ttl = time.Minute
	waitFor(t, "a long-lived code", func() bool {
		mu.Lock()
		latest = codes[len(codes)-1]
		mu.Unlock()
		return f.claim(latest)
	})
	select {
	case c := <-done:
		if c.NodeUUID != "node-"+latest {
			t.Fatalf("claimed %q, want node-%s", c.NodeUUID, latest)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pairer did not return the claim")
	}
}

func TestPairerStopsWithContext(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(nil)
	p := &Pairer{API: &API{PanelURL: "http://127.0.0.1:1"}, Key: key, MinBackoff: 10 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := p.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
}

type setupClient struct {
	t    *testing.T
	base string
	http *http.Client
}

func newSetupClient(t *testing.T, base string) *setupClient {
	jar, _ := cookiejar.New(nil)
	return &setupClient{t: t, base: base, http: &http.Client{Jar: jar, Timeout: 20 * time.Second}}
}

func (c *setupClient) do(method, path string, body any) (int, map[string]any) {
	c.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func startBootstrap(t *testing.T, b *Bootstrap) (chan error, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(cancel)
	waitFor(t, "setup mode to start", func() bool { return b.Addr() != "" })
	return done, cancel
}

func TestSetupModePairsAndShutsDown(t *testing.T) {
	f := newFakePanel(t)
	paths := Paths{Dir: t.TempDir()}
	b := &Bootstrap{Paths: paths, Edition: "selfhosted", Version: "test", SetupListen: "127.0.0.1:0",
		Grace: 100 * time.Millisecond, PollWait: time.Second, MinBackoff: 10 * time.Millisecond}
	done, _ := startBootstrap(t, b)
	base := "http://" + b.Addr()
	c := newSetupClient(t, base)

	// The page is public; the API is locked until the setup code is entered.
	if resp, err := http.Get(base + "/setup"); err != nil || resp.StatusCode != 200 {
		t.Fatalf("setup page: %v %v", resp, err)
	}
	if code, _ := c.do("GET", "/setup/api/state", nil); code != http.StatusUnauthorized {
		t.Fatalf("state while locked: %d", code)
	}
	if code, _ := c.do("POST", "/setup/api/panel", map[string]string{"url": f.srv.URL}); code != http.StatusUnauthorized {
		t.Fatalf("panel while locked: %d", code)
	}
	if code, _ := c.do("POST", "/setup/api/unlock", map[string]string{"code": "AAAA-AAAA"}); code != http.StatusForbidden {
		t.Fatalf("wrong code: %d", code)
	}
	st, _ := paths.ReadStatus()
	if st.SetupCode != b.SetupCode() || st.Phase != PhaseSetup {
		t.Fatalf("status.json should show the setup code: %+v", st)
	}
	if code, _ := c.do("POST", "/setup/api/unlock", map[string]string{"code": strings.ToLower(b.SetupCode())}); code != 200 {
		t.Fatalf("unlock: %d", code)
	}

	// Something that is not a Panel is refused.
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	if code, out := c.do("POST", "/setup/api/panel", map[string]string{"url": other.URL}); code != 422 || !strings.Contains(out["error"].(string), "not a VAManager") {
		t.Fatalf("non-panel: %d %v", code, out)
	}

	if code, out := c.do("POST", "/setup/api/panel", map[string]string{"url": f.srv.URL}); code != 200 {
		t.Fatalf("panel: %d %v", code, out)
	}
	if paths.ReadPanelURL() != f.srv.URL {
		t.Fatal("panel url not stored")
	}
	var pairCode string
	waitFor(t, "a pairing code", func() bool {
		_, out := c.do("GET", "/setup/api/state", nil)
		pairCode, _ = out["pairing_code"].(string)
		return out["phase"] == string(PhasePairing) && pairCode != ""
	})
	if !codePattern.MatchString(pairCode) {
		t.Fatalf("pairing code %q", pairCode)
	}
	if !f.claim(pairCode) {
		t.Fatal("claim failed")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("bootstrap did not finish after the code was claimed")
	}
	cfg, err := os.ReadFile(paths.Config())
	if err != nil || string(cfg) != "uuid: node-"+pairCode+"\n" {
		t.Fatalf("config %q %v", cfg, err)
	}
	if fi, _ := os.Stat(paths.Config()); fi.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %v", fi.Mode().Perm())
	}
	st, _ = paths.ReadStatus()
	if st.Phase != PhaseConnecting || st.SetupCode != "" || st.NodeUUID != "node-"+pairCode {
		t.Fatalf("final status %+v", st)
	}
	// Setup Mode is off for good.
	if _, err := http.Get(base + "/setup"); err == nil {
		t.Fatal("setup mode still listening after pairing")
	}
	if err := (&Bootstrap{Paths: paths, SetupListen: "127.0.0.1:0"}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSetupModeRateLimitsUnlock(t *testing.T) {
	b := &Bootstrap{Paths: Paths{Dir: t.TempDir()}, SetupListen: "127.0.0.1:0"}
	startBootstrap(t, b)
	c := newSetupClient(t, "http://"+b.Addr())
	for i := 0; i < maxUnlockFailures; i++ {
		c.do("POST", "/setup/api/unlock", map[string]string{"code": "AAAA-AAAA"})
	}
	if code, _ := c.do("POST", "/setup/api/unlock", map[string]string{"code": b.SetupCode()}); code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after too many failures, got %d", code)
	}
}

func TestSetupModeRejectsNonJSONPosts(t *testing.T) {
	b := &Bootstrap{Paths: Paths{Dir: t.TempDir()}, SetupListen: "127.0.0.1:0"}
	startBootstrap(t, b)
	// A cross-site HTML form can only send form encodings.
	resp, err := http.Post("http://"+b.Addr()+"/setup/api/unlock", "application/x-www-form-urlencoded", strings.NewReader("code="+b.SetupCode()))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

func TestHeadlessSetupPanelFile(t *testing.T) {
	// `vamanager2-node setup --panel URL` writes panel-url while the service waits in Setup Mode.
	f := newFakePanel(t)
	paths := Paths{Dir: t.TempDir()}
	b := &Bootstrap{Paths: paths, SetupListen: "-", PollWait: time.Second, MinBackoff: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()

	time.Sleep(50 * time.Millisecond)
	if err := paths.WritePanelURL(f.srv.URL); err != nil {
		t.Fatal(err)
	}
	var code string
	waitFor(t, "pairing code in status.json", func() bool {
		st, _ := paths.ReadStatus()
		code = st.PairingCode
		return code != ""
	})
	f.claim(code)
	select {
	case err := <-done:
		if err != nil || !paths.Paired() {
			t.Fatalf("not paired: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("headless pairing did not finish")
	}
}

func TestCloudEditionUsesFixedPanel(t *testing.T) {
	f := newFakePanel(t)
	paths := Paths{Dir: t.TempDir()}
	b := &Bootstrap{Paths: paths, Edition: "cloud", FixedPanelURL: f.srv.URL, SetupListen: "127.0.0.1:0", PollWait: time.Second, MinBackoff: 10 * time.Millisecond}
	startBootstrap(t, b)
	waitFor(t, "a pairing request without any setup", func() bool { return f.count() >= 1 })

	c := newSetupClient(t, "http://"+b.Addr())
	c.do("POST", "/setup/api/unlock", map[string]string{"code": b.SetupCode()})
	if code, _ := c.do("POST", "/setup/api/panel", map[string]string{"url": "https://elsewhere.example"}); code != http.StatusConflict {
		t.Fatalf("cloud node must not change panel, got %d", code)
	}
	if _, out := c.do("GET", "/setup/api/state", nil); out["panel_locked"] != true {
		t.Fatalf("state %v", out)
	}
}

func TestHelloExplainsCloudflareBlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Server", "cloudflare")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := (&API{PanelURL: srv.URL}).Hello(context.Background())
	if !errors.Is(err, tunnel.ErrCloudflareBlocked) {
		t.Fatalf("expected a Cloudflare block, got %v", err)
	}
}
