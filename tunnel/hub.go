package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

// KeyResolver looks up the public key the Panel stored for a node at pairing time.
// It returns ErrUnknownNode or ErrRevoked when the node must be refused.
type KeyResolver interface {
	NodeKey(ctx context.Context, nodeUUID string) (ed25519.PublicKey, error)
}

// NodeInfo describes a connected node.
type NodeInfo struct {
	UUID        string    `json:"uuid"`
	Version     string    `json:"version"`
	OS          string    `json:"os,omitempty"` // linux | windows-wsl2 | windows
	RemoteAddr  string    `json:"remote_addr"`
	ConnectedAt time.Time `json:"connected_at"`
}

// ErrNodeOffline is returned by Dial when the node has no live tunnel.
var ErrNodeOffline = errors.New("tunnel: node is not connected")

type nodeSession struct {
	info NodeInfo
	sess *yamux.Session
}

// Hub is the gateway side: it accepts node tunnels, verifies them, and lets the
// gateway open streams to a node by UUID.
type Hub struct {
	Resolver KeyResolver
	Upgrader websocket.Upgrader
	// RemoteIP extracts the client address (e.g. from CF-Connecting-IP). Optional.
	RemoteIP     func(*http.Request) string
	OnConnect    func(NodeInfo)
	OnDisconnect func(NodeInfo)
	Logf         func(format string, args ...any)

	mu    sync.RWMutex
	nodes map[string]*nodeSession
}

func (h *Hub) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
	}
}

// ServeHTTP handles a node connecting to ConnectPath.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws, err := h.Upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	remote := r.RemoteAddr
	if h.RemoteIP != nil {
		if ip := h.RemoteIP(r); ip != "" {
			remote = ip
		}
	}

	info, err := h.authenticate(r.Context(), ws)
	if err != nil {
		h.logf("tunnel: refused node from %s: %v", remote, err)
		_ = ws.Close()
		return
	}
	info.RemoteAddr = remote
	info.ConnectedAt = time.Now().UTC()

	sess, err := yamux.Client(newWSConn(ws), yamuxConfig())
	if err != nil {
		_ = ws.Close()
		return
	}
	ns := &nodeSession{info: info, sess: sess}
	h.register(ns)
	h.logf("tunnel: node %s connected from %s (version %s)", info.UUID, remote, info.Version)

	<-sess.CloseChan()
	if h.unregister(ns) {
		h.logf("tunnel: node %s disconnected", info.UUID)
	}
}

func (h *Hub) authenticate(ctx context.Context, ws *websocket.Conn) (NodeInfo, error) {
	_ = ws.SetReadDeadline(time.Now().Add(HandshakeTimeout))
	defer ws.SetReadDeadline(time.Time{})

	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return NodeInfo{}, err
	}
	if err := ws.WriteJSON(message{Type: "challenge", Nonce: base64.StdEncoding.EncodeToString(nonce)}); err != nil {
		return NodeInfo{}, err
	}

	var auth message
	if err := ws.ReadJSON(&auth); err != nil {
		return NodeInfo{}, err
	}
	refuse := func(code string, err error) (NodeInfo, error) {
		_ = ws.WriteJSON(message{Type: "error", Code: code})
		return NodeInfo{}, err
	}
	sig, err := base64.StdEncoding.DecodeString(auth.Signature)
	if auth.Type != "auth" || auth.Node == "" || len(auth.Node) > 64 || err != nil {
		return refuse(CodeBadRequest, errors.New("malformed auth message"))
	}

	pub, err := h.Resolver.NodeKey(ctx, auth.Node)
	switch {
	case errors.Is(err, ErrRevoked):
		return refuse(CodeRevoked, err)
	case errors.Is(err, ErrUnknownNode):
		return refuse(CodeUnknownNode, err)
	case err != nil:
		return refuse(CodeUnavailable, err)
	}
	if !VerifyChallenge(pub, nonce, auth.Node, sig) {
		return refuse(CodeBadSignature, ErrBadSignature)
	}
	if err := ws.WriteJSON(message{Type: "ok"}); err != nil {
		return NodeInfo{}, err
	}
	return NodeInfo{UUID: auth.Node, Version: auth.Version, OS: auth.OS}, nil
}

// register stores the session, replacing (and closing) an older one for the same node.
func (h *Hub) register(ns *nodeSession) {
	h.mu.Lock()
	if h.nodes == nil {
		h.nodes = map[string]*nodeSession{}
	}
	old := h.nodes[ns.info.UUID]
	h.nodes[ns.info.UUID] = ns
	h.mu.Unlock()
	if old != nil {
		_ = old.sess.Close()
	}
	if h.OnConnect != nil {
		h.OnConnect(ns.info)
	}
}

// unregister removes the session if it is still the current one for its node.
func (h *Hub) unregister(ns *nodeSession) bool {
	h.mu.Lock()
	current := h.nodes[ns.info.UUID] == ns
	if current {
		delete(h.nodes, ns.info.UUID)
	}
	h.mu.Unlock()
	if current && h.OnDisconnect != nil {
		h.OnDisconnect(ns.info)
	}
	return current
}

// Dial opens a new stream to the node.
func (h *Hub) Dial(ctx context.Context, nodeUUID string) (net.Conn, error) {
	h.mu.RLock()
	ns := h.nodes[nodeUUID]
	h.mu.RUnlock()
	if ns == nil {
		return nil, ErrNodeOffline
	}
	type result struct {
		c   net.Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := ns.sess.Open()
		ch <- result{c, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, ErrNodeOffline
		}
		return r.c, nil
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.c != nil {
				_ = r.c.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// Disconnect drops a node's tunnel immediately (used when a node is revoked).
func (h *Hub) Disconnect(nodeUUID string) bool {
	h.mu.RLock()
	ns := h.nodes[nodeUUID]
	h.mu.RUnlock()
	if ns == nil {
		return false
	}
	_ = ns.sess.Close()
	return true
}

// Connected lists the nodes with a live tunnel, sorted by UUID.
func (h *Hub) Connected() []NodeInfo {
	h.mu.RLock()
	out := make([]NodeInfo, 0, len(h.nodes))
	for _, ns := range h.nodes {
		out = append(out, ns.info)
	}
	h.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].UUID < out[j].UUID })
	return out
}

// IsConnected reports whether a node has a live tunnel.
func (h *Hub) IsConnected(nodeUUID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.nodes[nodeUUID] != nil
}

// Transport returns an http.RoundTripper that sends requests for http://<node-uuid>/...
// through the node's tunnel.
func (h *Hub) Transport() *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			return h.Dial(ctx, strings.ToLower(host))
		},
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0, // long operations stream; the caller sets deadlines
		ForceAttemptHTTP2:     false,
	}
}
