package tunnel

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

// State is the connection state reported by the client.
type State string

const (
	StateConnecting State = "connecting"
	StateConnected  State = "connected"
	StateWaiting    State = "waiting" // backing off before the next attempt
)

// Client is the node side of the tunnel. It keeps one outbound connection to the gateway
// open, reconnecting with jittered exponential backoff, and exposes the streams the gateway
// opens through a single net.Listener that survives reconnects. Pass Listener() to
// http.Server.Serve to serve the node API over the tunnel.
type Client struct {
	// URL of the gateway, e.g. wss://manager.example.com/api/node/connect.
	URL      string
	NodeUUID string
	Key      ed25519.PrivateKey
	Version  string
	OS       string // reported to the Panel: linux | windows-wsl2 | windows

	// Optional.
	Dialer     *websocket.Dialer
	Header     http.Header
	MinBackoff time.Duration // default 1s
	MaxBackoff time.Duration // default 60s
	// StableAfter: a session that lived at least this long resets the backoff. Default 30s.
	StableAfter time.Duration
	OnState     func(State, error)

	listener *Listener
	once     sync.Once
}

func (c *Client) init() {
	c.once.Do(func() {
		c.listener = newListener()
		if c.MinBackoff <= 0 {
			c.MinBackoff = time.Second
		}
		if c.MaxBackoff <= 0 {
			c.MaxBackoff = 60 * time.Second
		}
		if c.StableAfter <= 0 {
			c.StableAfter = 30 * time.Second
		}
		if c.Dialer == nil {
			c.Dialer = &websocket.Dialer{
				Proxy:            http.ProxyFromEnvironment,
				HandshakeTimeout: HandshakeTimeout,
			}
		}
	})
}

// Listener returns the listener that yields gateway-opened streams.
func (c *Client) Listener() *Listener {
	c.init()
	return c.listener
}

func (c *Client) setState(s State, err error) {
	if c.OnState != nil {
		c.OnState(s, err)
	}
}

// Run keeps the tunnel up until ctx is cancelled or the gateway reports the node as
// revoked or unknown (ErrRevoked / ErrUnknownNode), which are returned so the caller can
// go back to pairing. Any other failure is retried.
func (c *Client) Run(ctx context.Context) error {
	c.init()
	defer c.listener.Close()

	attempt := 0
	for {
		c.setState(StateConnecting, nil)
		started := time.Now()
		err := c.session(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrRevoked) || errors.Is(err, ErrUnknownNode) {
			return err
		}
		if time.Since(started) >= c.StableAfter {
			attempt = 0
		}
		delay := Backoff(attempt, c.MinBackoff, c.MaxBackoff)
		attempt++
		c.setState(StateWaiting, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// session runs one connection until it fails.
func (c *Client) session(ctx context.Context) error {
	dctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	ws, resp, err := c.Dialer.DialContext(dctx, c.URL, c.Header)
	cancel()
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if block := CloudflareBlock(resp); block != nil {
			return block
		}
		return fmt.Errorf("tunnel: dial: %w", err)
	}

	if err := c.handshake(ws); err != nil {
		_ = ws.Close()
		return err
	}

	sess, err := yamux.Server(newWSConn(ws), yamuxConfig())
	if err != nil {
		_ = ws.Close()
		return err
	}
	c.setState(StateConnected, nil)

	// Close the session when the context ends.
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()

	for {
		stream, err := sess.Accept()
		if err != nil {
			_ = sess.Close()
			return fmt.Errorf("tunnel: session closed: %w", err)
		}
		if !c.listener.deliver(ctx, stream) {
			_ = stream.Close()
			_ = sess.Close()
			return net.ErrClosed
		}
	}
}

func (c *Client) handshake(ws *websocket.Conn) error {
	_ = ws.SetReadDeadline(time.Now().Add(HandshakeTimeout))
	defer ws.SetReadDeadline(time.Time{})

	var challenge message
	if err := ws.ReadJSON(&challenge); err != nil {
		return fmt.Errorf("tunnel: read challenge: %w", err)
	}
	if challenge.Type == "error" {
		return codeToError(challenge.Code)
	}
	nonce, err := base64.StdEncoding.DecodeString(challenge.Nonce)
	if challenge.Type != "challenge" || err != nil || len(nonce) != nonceSize {
		return errors.New("tunnel: malformed challenge")
	}

	sig := SignChallenge(c.Key, nonce, c.NodeUUID)
	if err := ws.WriteJSON(message{
		Type:      "auth",
		Node:      c.NodeUUID,
		Version:   c.Version,
		OS:        c.OS,
		Signature: base64.StdEncoding.EncodeToString(sig),
	}); err != nil {
		return fmt.Errorf("tunnel: send auth: %w", err)
	}

	var reply message
	if err := ws.ReadJSON(&reply); err != nil {
		return fmt.Errorf("tunnel: read auth reply: %w", err)
	}
	switch reply.Type {
	case "ok":
		return nil
	case "error":
		return codeToError(reply.Code)
	default:
		return errors.New("tunnel: unexpected auth reply")
	}
}

// Backoff returns the delay before retry number attempt (0-based): exponential from min,
// capped at max, with jitter in [d/2, d] so many nodes do not reconnect in lockstep.
func Backoff(attempt int, min, max time.Duration) time.Duration {
	d := min
	for i := 0; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// Listener is a net.Listener fed by tunnel sessions. It stays open across reconnects.
type Listener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

var _ net.Listener = (*Listener)(nil)

func newListener() *Listener {
	return &Listener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *Listener) deliver(ctx context.Context, c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.closed:
		return false
	case <-ctx.Done():
		return false
	}
}

func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *Listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *Listener) Addr() net.Addr { return tunnelAddr{} }

type tunnelAddr struct{}

func (tunnelAddr) Network() string { return "tunnel" }
func (tunnelAddr) String() string  { return "tunnel" }
