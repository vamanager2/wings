package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testNode = "9a1f2c4e-0000-4000-8000-000000000001"

type staticResolver struct {
	mu   sync.Mutex
	keys map[string]ed25519.PublicKey
	errs map[string]error
}

func (r *staticResolver) NodeKey(_ context.Context, id string) (ed25519.PublicKey, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.errs[id]; err != nil {
		return nil, err
	}
	k, ok := r.keys[id]
	if !ok {
		return nil, ErrUnknownNode
	}
	return k, nil
}

func (r *staticResolver) setErr(id string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.errs == nil {
		r.errs = map[string]error{}
	}
	r.errs[id] = err
}

type harness struct {
	hub      *Hub
	resolver *staticResolver
	server   *httptest.Server
	connects atomic.Int32
	url      string
}

func newHarness(t *testing.T, pub ed25519.PublicKey) *harness {
	t.Helper()
	h := &harness{resolver: &staticResolver{keys: map[string]ed25519.PublicKey{testNode: pub}}}
	h.hub = &Hub{Resolver: h.resolver, OnConnect: func(NodeInfo) { h.connects.Add(1) }}
	mux := http.NewServeMux()
	mux.Handle(ConnectPath, h.hub)
	h.server = httptest.NewServer(mux)
	h.url = "ws" + strings.TrimPrefix(h.server.URL, "http") + ConnectPath
	t.Cleanup(h.server.Close)
	return h
}

// startNode runs a tunnel client serving a tiny HTTP API, like vamanager2-node does.
func startNode(t *testing.T, url string, key ed25519.PrivateKey) (*Client, chan error, context.CancelFunc) {
	t.Helper()
	c := &Client{URL: url, NodeUUID: testNode, Key: key, Version: "test", OS: "windows", MinBackoff: 20 * time.Millisecond, MaxBackoff: 100 * time.Millisecond}
	api := http.NewServeMux()
	api.HandleFunc("/api/system", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello from node") })
	srv := &http.Server{Handler: api}
	go func() { _ = srv.Serve(c.Listener()) }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() { cancel(); _ = srv.Close() })
	return c, done, cancel
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func get(t *testing.T, hub *Hub, path string) (string, error) {
	t.Helper()
	client := &http.Client{Transport: hub.Transport(), Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + testNode + path)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func keypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func TestHTTPOverTunnel(t *testing.T) {
	pub, priv := keypair(t)
	h := newHarness(t, pub)
	startNode(t, h.url, priv)

	waitFor(t, "node to connect", func() bool { return h.hub.IsConnected(testNode) })
	body, err := get(t, h.hub, "/api/system")
	if err != nil || body != "hello from node" {
		t.Fatalf("got %q, %v", body, err)
	}
	if got := h.hub.Connected(); len(got) != 1 || got[0].Version != "test" || got[0].OS != "windows" {
		t.Fatalf("unexpected connected list %+v", got)
	}
}

func TestOfflineNodeDialFails(t *testing.T) {
	pub, _ := keypair(t)
	h := newHarness(t, pub)
	if _, err := h.hub.Dial(context.Background(), testNode); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("expected ErrNodeOffline, got %v", err)
	}
}

func TestWrongKeyIsRejected(t *testing.T) {
	pub, _ := keypair(t)
	_, otherPriv := keypair(t)
	h := newHarness(t, pub)

	var sawBadSig atomic.Bool
	c := &Client{URL: h.url, NodeUUID: testNode, Key: otherPriv, MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond,
		OnState: func(s State, err error) {
			if errors.Is(err, ErrBadSignature) {
				sawBadSig.Store(true)
			}
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Run(ctx) }()

	waitFor(t, "bad signature to be reported", sawBadSig.Load)
	if h.hub.IsConnected(testNode) {
		t.Fatal("node with the wrong key must not be connected")
	}
}

func TestRevokedNodeStops(t *testing.T) {
	pub, priv := keypair(t)
	h := newHarness(t, pub)
	h.resolver.setErr(testNode, ErrRevoked)

	_, done, _ := startNode(t, h.url, priv)
	select {
	case err := <-done:
		if !errors.Is(err, ErrRevoked) {
			t.Fatalf("expected ErrRevoked, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client did not stop after being revoked")
	}
}

func TestRevokeWhileConnectedDisconnectsAndStops(t *testing.T) {
	pub, priv := keypair(t)
	h := newHarness(t, pub)
	_, done, _ := startNode(t, h.url, priv)
	waitFor(t, "node to connect", func() bool { return h.hub.IsConnected(testNode) })

	// What the gateway does when the Panel revokes a node.
	h.resolver.setErr(testNode, ErrRevoked)
	if !h.hub.Disconnect(testNode) {
		t.Fatal("Disconnect reported no session")
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrRevoked) {
			t.Fatalf("expected ErrRevoked, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client did not stop after revoke")
	}
	if h.hub.IsConnected(testNode) {
		t.Fatal("revoked node still connected")
	}
}

func TestReconnectsAfterDrop(t *testing.T) {
	pub, priv := keypair(t)
	h := newHarness(t, pub)
	startNode(t, h.url, priv)
	waitFor(t, "first connect", func() bool { return h.connects.Load() == 1 })

	// Simulate the tunnel dropping (Cloudflare restart, network blip).
	h.hub.Disconnect(testNode)
	waitFor(t, "reconnect", func() bool { return h.connects.Load() >= 2 && h.hub.IsConnected(testNode) })

	body, err := get(t, h.hub, "/api/system")
	if err != nil || body != "hello from node" {
		t.Fatalf("after reconnect got %q, %v", body, err)
	}
}

func TestNewSessionReplacesOld(t *testing.T) {
	pub, priv := keypair(t)
	h := newHarness(t, pub)
	startNode(t, h.url, priv)
	waitFor(t, "first connect", func() bool { return h.hub.IsConnected(testNode) })
	startNode(t, h.url, priv) // same node connects again (e.g. restarted before the old socket timed out)
	waitFor(t, "second session", func() bool { return h.connects.Load() >= 2 })
	if n := len(h.hub.Connected()); n != 1 {
		t.Fatalf("expected one session per node, got %d", n)
	}
}

func TestChallengeSignature(t *testing.T) {
	pub, priv := keypair(t)
	nonce := make([]byte, nonceSize)
	_, _ = rand.Read(nonce)
	sig := SignChallenge(priv, nonce, testNode)
	if !VerifyChallenge(pub, nonce, testNode, sig) {
		t.Fatal("valid signature rejected")
	}
	if VerifyChallenge(pub, nonce, "another-node", sig) {
		t.Fatal("signature must be bound to the node uuid")
	}
	other := make([]byte, nonceSize)
	if VerifyChallenge(pub, other, testNode, sig) {
		t.Fatal("signature must be bound to the nonce")
	}
}

func TestBackoff(t *testing.T) {
	min, max := time.Second, 60*time.Second
	for attempt := 0; attempt < 20; attempt++ {
		d := Backoff(attempt, min, max)
		if d < min/2 || d > max {
			t.Fatalf("attempt %d: delay %v out of range", attempt, d)
		}
	}
	if d := Backoff(30, min, max); d < max/2 {
		t.Fatalf("large attempts should be near the cap, got %v", d)
	}
}
