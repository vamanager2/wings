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
	// Server transfers: the source node pushes the archive to the target node.
	regexp.MustCompile(`^/api/transfers$`),
}

var nodeIDPattern = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

// Config for a gateway.
type Config struct {
	Secret string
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
	if cfg.CheckOrigin == nil {
		cfg.CheckOrigin = func(r *http.Request) bool { return r.Header.Get("Origin") == "" }
	}
	g := &Gateway{cfg: cfg}
	g.Hub = &tunnel.Hub{
		Resolver: resolver,
		Upgrader: websocket.Upgrader{CheckOrigin: cfg.CheckOrigin, ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10},
		RemoteIP: ClientIP,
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
	// JWT in the query string or websocket auth message only.
	r.Header.Del("Cookie")
	r.Header.Del("Authorization")
	r.Header.Del("X-XSRF-TOKEN")
	g.forward(w, r, node, path)
}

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

// ClientIP returns the visitor address, preferring Cloudflare's CF-Connecting-IP.
func ClientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); net.ParseIP(ip) != nil {
		return ip
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if ip := strings.TrimSpace(first); net.ParseIP(ip) != nil {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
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
