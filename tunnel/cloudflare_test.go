package tunnel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCloudflareBlockDetection(t *testing.T) {
	mk := func(status int, h map[string]string) *http.Response {
		r := &http.Response{StatusCode: status, Header: http.Header{}, Request: httptest.NewRequest("GET", "https://manager.example.com/api/node/connect", nil)}
		for k, v := range h {
			r.Header.Set(k, v)
		}
		return r
	}
	blocked := []*http.Response{
		mk(403, map[string]string{"Cf-Mitigated": "challenge", "Server": "cloudflare", "Content-Type": "text/html"}),
		mk(403, map[string]string{"Server": "cloudflare", "Content-Type": "text/html; charset=UTF-8"}),
		mk(302, map[string]string{"Location": "https://team.cloudflareaccess.com/cdn-cgi/access/login"}),
	}
	for i, r := range blocked {
		if err := CloudflareBlock(r); !errors.Is(err, ErrCloudflareBlocked) {
			t.Errorf("case %d: expected a Cloudflare block, got %v", i, err)
		}
	}
	allowed := []*http.Response{
		nil,
		mk(200, map[string]string{"Server": "cloudflare", "Content-Type": "application/json"}),
		mk(403, map[string]string{"Server": "cloudflare", "Content-Type": "application/json"}), // the Panel's own 403
		mk(403, map[string]string{"Server": "nginx", "Content-Type": "text/html"}),
	}
	for i, r := range allowed {
		if err := CloudflareBlock(r); err != nil {
			t.Errorf("case %d: unexpected block %v", i, err)
		}
	}
}

func TestClientReportsCloudflareBlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Server", "cloudflare")
		w.Header().Set("Cf-Mitigated", "challenge")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html>Just a moment...</html>"))
	}))
	defer srv.Close()
	_, priv := keypair(t)

	got := make(chan error, 1)
	c := &Client{URL: "ws" + strings.TrimPrefix(srv.URL, "http") + ConnectPath, NodeUUID: testNode, Key: priv,
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond,
		OnState: func(s State, err error) {
			if err != nil {
				select {
				case got <- err:
				default:
				}
			}
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = c.Run(ctx) }()

	select {
	case err := <-got:
		if !errors.Is(err, ErrCloudflareBlocked) || !strings.Contains(err.Error(), "/api/node/") {
			t.Fatalf("expected an explained Cloudflare block, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no error reported")
	}
}
