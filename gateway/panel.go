package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pterodactyl/wings/tunnel"
)

// PanelClient talks to the Panel's internal gateway API (Laravel), authenticated with the
// shared gateway secret.
type PanelClient struct {
	BaseURL string // e.g. http://panel (inside the compose network)
	Secret  string
	HTTP    *http.Client
}

func (p *PanelClient) client() *http.Client {
	if p.HTTP != nil {
		return p.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (p *PanelClient) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(p.BaseURL, "/")+path, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SecretHeader, p.Secret)
	return p.client().Do(req)
}

// NodeKey implements tunnel.KeyResolver.
//
//	GET /api/internal/gateway/nodes/{uuid}  -> 200 {"public_key":"<base64>"} | 404 unknown | 410 revoked
func (p *PanelClient) NodeKey(ctx context.Context, nodeUUID string) (ed25519.PublicKey, error) {
	resp, err := p.do(ctx, http.MethodGet, "/api/internal/gateway/nodes/"+url.PathEscape(nodeUUID), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, tunnel.ErrUnknownNode
	case http.StatusGone:
		return nil, tunnel.ErrRevoked
	default:
		return nil, fmt.Errorf("gateway: panel returned %d for node key", resp.StatusCode)
	}
	var body struct {
		PublicKey string `json:"public_key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(body.PublicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("gateway: panel returned an invalid key for node %s", nodeUUID)
	}
	return key, nil
}

// Event is a connection change reported to the Panel.
type Event struct {
	Type string          `json:"type"` // connected | disconnected
	Node tunnel.NodeInfo `json:"node"`
	At   time.Time       `json:"at"`
}

// Reporter receives connection events.
type Reporter interface {
	Report(Event)
}

// PanelReporter posts events to the Panel in the background, retrying briefly, and sends a
// full heartbeat of connected nodes periodically so the Panel's online state self-heals
// (for example after a gateway restart).
type PanelReporter struct {
	Panel *PanelClient
	Logf  func(string, ...any)

	queue chan Event
	once  sync.Once
}

func (r *PanelReporter) logf(f string, a ...any) {
	if r.Logf != nil {
		r.Logf(f, a...)
	}
}

func (r *PanelReporter) init() {
	r.once.Do(func() { r.queue = make(chan Event, 1024) })
}

func (r *PanelReporter) Report(e Event) {
	r.init()
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	select {
	case r.queue <- e:
	default:
		r.logf("gateway: event queue full, dropping %s for %s (heartbeat will correct it)", e.Type, e.Node.UUID)
	}
}

// Run delivers events and sends heartbeats until ctx ends.
func (r *PanelReporter) Run(ctx context.Context, hub *tunnel.Hub, every time.Duration) {
	r.init()
	tick := time.NewTicker(every)
	defer tick.Stop()
	r.heartbeat(ctx, hub)
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-r.queue:
			r.send(ctx, "/api/internal/gateway/events", e)
		case <-tick.C:
			r.heartbeat(ctx, hub)
		}
	}
}

func (r *PanelReporter) heartbeat(ctx context.Context, hub *tunnel.Hub) {
	r.send(ctx, "/api/internal/gateway/heartbeat", map[string]any{"nodes": hub.Connected(), "at": time.Now().UTC()})
}

func (r *PanelReporter) send(ctx context.Context, path string, body any) {
	for attempt := 0; attempt < 3; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		resp, err := r.Panel.do(cctx, http.MethodPost, path, body)
		cancel()
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode < 300 {
				return
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		r.logf("gateway: reporting to panel failed (%s): %v", path, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(attempt+1) * time.Second):
		}
	}
}
