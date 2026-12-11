package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/pterodactyl/wings/tunnel"
)

const (
	nodeID   = "3f0c1d2e-1111-4222-8333-444455556666"
	serverID = "11111111-2222-4333-8444-555566667777"
	secret   = "0123456789abcdef0123456789abcdef"
)

// fakePanel implements the Panel's internal gateway API.
type fakePanel struct {
	mu      sync.Mutex
	pub     ed25519.PublicKey
	revoked bool
	events  []Event
}

func (f *fakePanel) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/internal/gateway/nodes/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(SecretHeader) != secret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, "/api/internal/gateway/nodes/")
		switch {
		case id != nodeID:
			w.WriteHeader(http.StatusNotFound)
		case f.revoked:
			w.WriteHeader(http.StatusGone)
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"public_key": base64.StdEncoding.EncodeToString(f.pub)})
		}
	})
	mux.HandleFunc("/api/internal/gateway/events", func(w http.ResponseWriter, r *http.Request) {
		var e Event
		_ = json.NewDecoder(r.Body).Decode(&e)
		f.mu.Lock()
		f.events = append(f.events, e)
		f.mu.Unlock()
	})
	mux.HandleFunc("/api/internal/gateway/heartbeat", func(w http.ResponseWriter, r *http.Request) {})
	return mux
}

func (f *fakePanel) eventTypes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, e := range f.events {
		out = append(out, e.Type)
	}
	return out
}

// nodeAPI is a stand-in for the node's HTTP API (the real one is router.Configure).
func nodeAPI(t *testing.T, seen chan<- *http.Request) http.Handler {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/system", func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			seen <- r.Clone(context.Background())
		}
		_, _ = io.WriteString(w, `{"version":"test"}`)
	})
	transfers := func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			seen <- r.Clone(context.Background())
		}
		w.WriteHeader(http.StatusAccepted)
	}
	mux.HandleFunc("/api/transfers", transfers)
	mux.HandleFunc("/api/transfers/session", transfers)
	mux.HandleFunc("/api/transfers/session/", transfers)
	mux.HandleFunc("/download/file", func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			seen <- r.Clone(context.Background())
		}
		_, _ = io.WriteString(w, "file-bytes")
	})
	mux.HandleFunc("/api/servers/"+serverID+"/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			typ, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			_ = c.WriteMessage(typ, append([]byte("echo:"), msg...))
		}
	})
	return mux
}

type env struct {
	gw      *Gateway
	panel   *fakePanel
	server  *httptest.Server
	cancel  context.CancelFunc
	nodeRun chan error
}

func setup(t *testing.T, seen chan<- *http.Request) *env {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	fp := &fakePanel{pub: pub}
	panelSrv := httptest.NewServer(fp.handler(t))
	t.Cleanup(panelSrv.Close)

	pc := &PanelClient{BaseURL: panelSrv.URL, Secret: secret}
	rep := &PanelReporter{Panel: pc}
	gw := New(Config{Secret: secret}, pc, rep)
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go rep.Run(ctx, gw.Hub, time.Hour)

	client := &tunnel.Client{
		URL:      "ws" + strings.TrimPrefix(srv.URL, "http") + tunnel.ConnectPath,
		NodeUUID: nodeID, Key: priv, Version: "test",
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	}
	api := &http.Server{Handler: nodeAPI(t, seen)}
	go func() { _ = api.Serve(client.Listener()) }()
	t.Cleanup(func() { _ = api.Close() })
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	e := &env{gw: gw, panel: fp, server: srv, cancel: cancel, nodeRun: done}
	waitUntil(t, func() bool { return gw.Hub.IsConnected(nodeID) })
	return e
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func do(t *testing.T, method, url string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func TestInternalProxyRequiresSecret(t *testing.T) {
	e := setup(t, nil)
	resp, _ := do(t, "GET", e.server.URL+"/internal/nodes/"+nodeID+"/api/system", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without secret, got %d", resp.StatusCode)
	}
	resp, _ = do(t, "GET", e.server.URL+"/internal/nodes/"+nodeID+"/api/system", map[string]string{SecretHeader: "wrong"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong secret, got %d", resp.StatusCode)
	}
}

func TestInternalProxyForwardsAndStripsSecret(t *testing.T) {
	seen := make(chan *http.Request, 1)
	e := setup(t, seen)
	resp, body := do(t, "GET", e.server.URL+"/internal/nodes/"+nodeID+"/api/system",
		map[string]string{SecretHeader: secret, "Authorization": "Bearer node-token"})
	if resp.StatusCode != 200 || body != `{"version":"test"}` {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	r := <-seen
	if r.Header.Get(SecretHeader) != "" {
		t.Fatal("gateway secret leaked to the node")
	}
	if r.Header.Get("Authorization") != "Bearer node-token" {
		t.Fatal("panel->node Authorization header must be forwarded")
	}
}

func TestPublicProxyOnlyAllowsBrowserPaths(t *testing.T) {
	e := setup(t, nil)
	resp, _ := do(t, "GET", e.server.URL+"/api/node-proxy/"+nodeID+"/api/system", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("node API must not be public, got %d", resp.StatusCode)
	}
	resp, _ = do(t, "GET", e.server.URL+"/api/node-proxy/not-a-uuid/download/file", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bad node id must 404, got %d", resp.StatusCode)
	}
}

func TestPublicProxyStripsPanelCredentials(t *testing.T) {
	seen := make(chan *http.Request, 1)
	e := setup(t, seen)
	resp, body := do(t, "GET", e.server.URL+"/api/node-proxy/"+nodeID+"/download/file?token=jwt", map[string]string{
		"Cookie":        "pterodactyl_session=secret",
		"Authorization": "Bearer user-api-key",
	})
	if resp.StatusCode != 200 || body != "file-bytes" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	r := <-seen
	if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
		t.Fatal("panel credentials must never reach a node")
	}
	if r.URL.Query().Get("token") != "jwt" {
		t.Fatal("download token must be passed through")
	}
}

// A transfer reaches a tunnel node through the public proxy, authenticated by the transfer
// JWT in the Authorization header. Anything that is not a JWT is still dropped.
func TestPublicProxyPassesTransferToken(t *testing.T) {
	seen := make(chan *http.Request, 1)
	e := setup(t, seen)
	const jwt = "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl"
	for _, tc := range []struct{ path, auth, want string }{
		{"/api/transfers", jwt, jwt},
		{"/api/transfers", "Bearer ptlc_user-api-key", ""},
		{"/api/transfers/session", jwt, jwt},
		{"/api/transfers/session/" + strings.Repeat("a", 43), jwt, ""},
		{"/api/transfers/session/" + strings.Repeat("a", 43) + "/complete", jwt, ""},
		{"/download/file", jwt, ""},
	} {
		resp, _ := do(t, "POST", e.server.URL+"/api/node-proxy/"+nodeID+tc.path, map[string]string{
			"Authorization": tc.auth, "Cookie": "pterodactyl_session=secret",
		})
		resp.Body.Close()
		r := <-seen
		if got := r.Header.Get("Authorization"); got != tc.want {
			t.Errorf("%s with %q: node got Authorization %q, want %q", tc.path, tc.auth, got, tc.want)
		}
		if r.Header.Get("Cookie") != "" {
			t.Errorf("%s: cookie reached the node", tc.path)
		}
	}
}

func TestConsoleWebsocketThroughPublicProxy(t *testing.T) {
	e := setup(t, nil)
	url := "ws" + strings.TrimPrefix(e.server.URL, "http") + "/api/node-proxy/" + nodeID + "/api/servers/" + serverID + "/ws"
	c, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"https://panel.example"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.WriteMessage(websocket.TextMessage, []byte(`{"event":"send logs"}`)); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := c.ReadMessage()
	if err != nil || string(msg) != `echo:{"event":"send logs"}` {
		t.Fatalf("got %q, %v", msg, err)
	}
}

func TestOfflineNodeReturns503(t *testing.T) {
	e := setup(t, nil)
	e.panel.mu.Lock()
	e.panel.revoked = true // keep it from reconnecting
	e.panel.mu.Unlock()
	e.gw.Hub.Disconnect(nodeID)
	waitUntil(t, func() bool { return !e.gw.Hub.IsConnected(nodeID) })

	resp, body := do(t, "GET", e.server.URL+"/internal/nodes/"+nodeID+"/api/system", map[string]string{SecretHeader: secret})
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "offline") {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
}

func TestControlDisconnectRevokesImmediately(t *testing.T) {
	e := setup(t, nil)
	e.panel.mu.Lock()
	e.panel.revoked = true
	e.panel.mu.Unlock()

	resp, body := do(t, "POST", e.server.URL+"/internal/control/nodes/"+nodeID+"/disconnect", map[string]string{SecretHeader: secret})
	if resp.StatusCode != 200 || !strings.Contains(body, "true") {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
	select {
	case err := <-e.nodeRun:
		if !errors.Is(err, tunnel.ErrRevoked) {
			t.Fatalf("node should stop with ErrRevoked, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revoked node kept running")
	}
	waitUntil(t, func() bool {
		ev := e.panel.eventTypes()
		return len(ev) >= 2 && ev[0] == "connected" && ev[len(ev)-1] == "disconnected"
	})
}

func TestStatusListsConnectedNodes(t *testing.T) {
	e := setup(t, nil)
	resp, body := do(t, "GET", e.server.URL+"/internal/status", map[string]string{SecretHeader: secret})
	if resp.StatusCode != 200 || !strings.Contains(body, nodeID) {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
}

func TestPanelClientNodeKey(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	fp := &fakePanel{pub: pub}
	srv := httptest.NewServer(fp.handler(t))
	defer srv.Close()
	pc := &PanelClient{BaseURL: srv.URL, Secret: secret}

	got, err := pc.NodeKey(context.Background(), nodeID)
	if err != nil || !got.Equal(pub) {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := pc.NodeKey(context.Background(), "00000000-0000-4000-8000-000000000000"); !errors.Is(err, tunnel.ErrUnknownNode) {
		t.Fatalf("expected ErrUnknownNode, got %v", err)
	}
	fp.revoked = true
	if _, err := pc.NodeKey(context.Background(), nodeID); !errors.Is(err, tunnel.ErrRevoked) {
		t.Fatalf("expected ErrRevoked, got %v", err)
	}
	bad := &PanelClient{BaseURL: srv.URL, Secret: "nope"}
	if _, err := bad.NodeKey(context.Background(), nodeID); err == nil {
		t.Fatal("wrong secret must fail")
	}
}

func TestClientIPTrustsHeadersOnlyFromProxies(t *testing.T) {
	trusted, err := ParseTrustedProxies(DefaultTrustedProxies)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.18.0.5:1234"
	r.Header.Set("X-Forwarded-For", "198.51.100.1")
	r.Header.Set("CF-Connecting-IP", "203.0.113.7")
	if ip := ClientIP(r, trusted); ip != "203.0.113.7" {
		t.Fatalf("got %s", ip)
	}
	r.Header.Del("CF-Connecting-IP")
	if ip := ClientIP(r, trusted); ip != "198.51.100.1" {
		t.Fatalf("got %s", ip)
	}

	// Straight from the internet: headers are ignored.
	r.RemoteAddr = "198.51.100.99:5555"
	r.Header.Set("CF-Connecting-IP", "1.2.3.4")
	if ip := ClientIP(r, trusted); ip != "198.51.100.99" {
		t.Fatalf("spoofed header accepted: %s", ip)
	}
}

func TestParseTrustedProxies(t *testing.T) {
	nets, err := ParseTrustedProxies([]string{"10.1.2.3", "2001:db8::1", "192.168.0.0/16", " "})
	if err != nil || len(nets) != 3 {
		t.Fatalf("got %v %v", nets, err)
	}
	if _, err := ParseTrustedProxies([]string{"nope"}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestPublicPathAllowlist(t *testing.T) {
	allowed := []string{
		"/api/servers/9a1f2c4e-0000-4000-8000-000000000001/ws",
		"/download/backup", "/download/file", "/upload/file", "/api/transfers",
		"/upload/session", "/upload/session/" + strings.Repeat("a", 43),
		"/api/transfers/session", "/api/transfers/session/" + strings.Repeat("a", 43),
		"/api/transfers/session/" + strings.Repeat("a", 43) + "/complete",
		"/api/transfers/session/" + strings.Repeat("a", 43) + "/abort",
	}
	for _, p := range allowed {
		if !isPublicPath(p) {
			t.Errorf("%s should be reachable through the public proxy", p)
		}
	}
	denied := []string{
		"/api/system", "/api/servers", "/api/servers/9a1f2c4e-0000-4000-8000-000000000001/power",
		"/upload/session/short", "/upload/session/" + strings.Repeat("a", 43) + "/x", "/api/update",
		"/api/transfers/session/short", "/api/transfers/session/" + strings.Repeat("a", 43) + "/x",
		"/api/transfers/abc",
	}
	for _, p := range denied {
		if isPublicPath(p) {
			t.Errorf("%s must not be reachable through the public proxy", p)
		}
	}
}
