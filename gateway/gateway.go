// Package gateway is the Panel-side process that holds node tunnels.
//
// It runs next to the Panel (Laravel) and is reached through the Panel's web server:
//
//	/api/node/connect                         nodes open their tunnel here (public)
//	/api/node-proxy/{node}/{path}             browser console/upload/download, proxied to the node (public,
//	                                          only the token-protected paths a browser needs)
//	/internal/nodes/{node}/{path}             Panel -> node API calls (shared secret)
//	/internal/control/nodes/{node}/disconnect drop a node's tunnel, e.g. after revoke (shared secret)
//	/internal/status                          connected nodes (shared secret)
//	/healthz
//
// Node keys and revocation live in the Panel database; the gateway asks the Panel for them
// on every connection (PanelResolver) and reports connects/disconnects back (Reporter).
package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strings"

	"github.com/gorilla/websocket"

	"github.com/pterodactyl/wings/tunnel"
)

const (
	PublicProxyPrefix   = "/api/node-proxy/"
	InternalProxyPrefix = "/internal/nodes/"
	SecretHeader        = "X-Gateway-Secret"
)

// Paths a browser (or another node, for transfers) may reach through the public proxy. All of them are
// protected by short-lived JWTs that the Panel signs with the node's token.
var publicPaths = []*regexp.Regexp{
	regexp.MustCompile(`^/api/servers/[0-9a-fA-F-]{36}/ws$`),
	regexp.MustCompile(`^/download/backup$`),
	regexp.MustCompile(`^/download/file$`),
	regexp.MustCompile(`^/upload/file$`),
	// Chunked uploads: the session is created with the upload JWT, its random id then
	// authorizes the chunks.
	regexp.MustCompile(`^/upload/session$`),
	regexp.MustCompile(`^/upload/session/[A-Za-z0-9_-]{43}$`),
	// Server transfers: the source node pushes the archive to the target node, in one
	// request or, through a session created with the transfer JWT, in chunks.
	regexp.MustCompile(`^/api/transfers$`),
	regexp.MustCompile(`^/api/transfers/session$`),
	regexp.MustCompile(`^/api/transfers/session/[A-Za-z0-9_-]{43}$`),
	regexp.MustCompile(`^/api/transfers/session/[A-Za-z0-9_-]{43}/(complete|abort)$`),
}

var nodeIDPattern = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

// Config for a gateway.
type Config struct {
	Secret string
	// TrustedProxies whose forwarding headers are believed. Nil means DefaultTrustedProxies.
	TrustedProxies []*net.IPNet
	// AllowedOrigins for the node WebSocket upgrade. Nodes are not browsers and send no
	// Origin, so the default only accepts requests without one.
	CheckOrigin func(*http.Request) bool
	Logf        func(string, ...any)
}

// Gateway wires a tunnel.Hub to HTTP.
type Gateway struct {
	Hub    *tunnel.Hub
	cfg    Config
	proxy  *httputil.ReverseProxy
	handle http.Handler
}

// New builds a gateway. resolver supplies node keys; reporter (optional) is told about
// connects and disconnects.
func New(cfg Config, resolver tunnel.KeyResolver, reporter Reporter) *Gateway {
	if cfg.TrustedProxies == nil {
		cfg.TrustedProxies, _ = ParseTrustedProxies(DefaultTrustedProxies)
	}
	if cfg.CheckOrigin == nil {
		cfg.CheckOrigin = func(r *http.Request) bool { return r.Header.Get("Origin") == "" }
	}
	g := &Gateway{cfg: cfg}
	g.Hub = &tunnel.Hub{
		Resolver: resolver,
		Upgrader: websocket.Upgrader{CheckOrigin: cfg.CheckOrigin, ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10},
		RemoteIP: func(r *http.Request) string { return ClientIP(r, cfg.TrustedProxies) },
		Logf:     cfg.Logf,
	}
	if reporter != nil {
		g.Hub.OnConnect = func(n tunnel.NodeInfo) { reporter.Report(Event{Type: "connected", Node: n}) }
		g.Hub.OnDisconnect = func(n tunnel.NodeInfo) { reporter.Report(Event{Type: "disconnected", Node: n}) }
	}

	g.proxy = &httputil.ReverseProxy{
		Rewrite:       func(r *httputil.ProxyRequest) {}, // target is set per request below
		Transport:     g.Hub.Transport(),
		FlushInterval: -1, // stream console output and downloads immediately
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			status := http.StatusBadGateway
			msg := "The node could not be reached."
			if errors.Is(err, tunnel.ErrNodeOffline) {
				status, msg = http.StatusServiceUnavailable, "The node is offline."
			}
			writeJSON(w, status, map[string]string{"error": msg})
		},
	}

	mux := http.NewServeMux()
	mux.Handle(tunnel.ConnectPath, g.Hub)
	mux.HandleFunc(PublicProxyPrefix, g.publicProxy)
	mux.HandleFunc(InternalProxyPrefix, g.requireSecret(g.internalProxy))
	mux.HandleFunc("/internal/control/nodes/", g.requireSecret(g.control))
	mux.HandleFunc("/internal/status", g.requireSecret(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"nodes": g.Hub.Connected()})
	}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	g.handle = mux
	return g
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.handle.ServeHTTP(w, r) }

// splitNodePath turns "/prefix/{node}/rest" into (node, "/rest").
func splitNodePath(path, prefix string) (string, string, bool) {
	rest := strings.TrimPrefix(path, prefix)
	node, tail, _ := strings.Cut(rest, "/")
	if !nodeIDPattern.MatchString(node) {
		return "", "", false
	}
	return strings.ToLower(node), "/" + tail, true
}

func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, node, path string) {
	out := r.Clone(r.Context())
	out.URL.Scheme = "http"
	out.URL.Host = node
	out.URL.Path = path
	out.URL.RawPath = ""
	out.Host = node
	out.RequestURI = ""
	out.Header.Del(SecretHeader)
	g.proxy.ServeHTTP(w, out)
}

func (g *Gateway) publicProxy(w http.ResponseWriter, r *http.Request) {
	node, path, ok := splitNodePath(r.URL.Path, PublicProxyPrefix)
	if !ok || !isPublicPath(path) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found."})
		return
	}
	// Never hand Panel credentials to a node: browsers authenticate to nodes with the
	// JWT in the query string or websocket auth message only. The one exception is a
	// transfer, where the source node authenticates to the target with the transfer JWT
	// the Panel signed, in the Authorization header; anything else there is dropped.
	auth := r.Header.Get("Authorization")
	r.Header.Del("Cookie")
	r.Header.Del("Authorization")
	r.Header.Del("X-XSRF-TOKEN")
	if (path == "/api/transfers" || path == "/api/transfers/session") && bearerJWT.MatchString(auth) {
		r.Header.Set("Authorization", auth)
	}
	g.forward(w, r, node, path)
}

// bearerJWT matches "Bearer header.payload.signature". Panel API keys have no dots.
var bearerJWT = regexp.MustCompile(`^Bearer [A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)

func (g *Gateway) internalProxy(w http.ResponseWriter, r *http.Request) {
	node, path, ok := splitNodePath(r.URL.Path, InternalProxyPrefix)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found."})
		return
	}
	g.forward(w, r, node, path)
}

func (g *Gateway) control(w http.ResponseWriter, r *http.Request) {
	node, action, ok := splitNodePath(r.URL.Path, "/internal/control/nodes/")
	if !ok || action != "/disconnect" || r.Method != http.MethodPost {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Not found."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"disconnected": g.Hub.Disconnect(node)})
}

func (g *Gateway) requireSecret(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get(SecretHeader)
		if g.cfg.Secret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(g.cfg.Secret)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthorized."})
			return
		}
		next(w, r)
	}
}

func isPublicPath(p string) bool {
	for _, re := range publicPaths {
		if re.MatchString(p) {
			return true
		}
	}
	return false
}

// DefaultTrustedProxies are the hops the gateway normally sits behind: the Panel's web
// server and cloudflared on the same host or Docker network. The gateway itself should
// never be reachable from the internet directly.
var DefaultTrustedProxies = []string{"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "::1/128", "fc00::/7"}

// ParseTrustedProxies turns CIDRs or IPs into networks.
func ParseTrustedProxies(list []string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
				s += "/32"
			} else {
				s += "/128"
			}
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy %q", s)
		}
		out = append(out, n)
	}
	return out, nil
}

// ClientIP returns the visitor address. CF-Connecting-IP and X-Forwarded-For are only
// believed when the request comes from a trusted proxy; anyone else could send them.
func ClientIP(r *http.Request, trusted []*net.IPNet) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	ip := net.ParseIP(peer)
	isTrusted := false
	for _, n := range trusted {
		if ip != nil && n.Contains(ip) {
			isTrusted = true
			break
		}
	}
	if !isTrusted {
		return peer
	}
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); net.ParseIP(cf) != nil {
		return cf
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if v := strings.TrimSpace(first); net.ParseIP(v) != nil {
			return v
		}
	}
	return peer
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Shutdown closes every node session.
func (g *Gateway) Shutdown(_ context.Context) {
	for _, n := range g.Hub.Connected() {
		g.Hub.Disconnect(n.UUID)
	}
}
