package gateway

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// SFTP through the gateway.
//
// Nodes connected by tunnel open no ports, so their own SFTP servers cannot be reached. The
// gateway listens for SFTP instead, for every node: it ends the SSH connection, asks the
// Panel to check the credentials (the username, user.serverid, also names the server and
// so the node), and opens a stream to that node through its tunnel. The Panel's answer
// includes a short-lived token signed with the node's own secret; the node checks it and
// serves the SFTP protocol on the stream for that user, with the permissions the Panel
// gave them.

// SFTPLogin is a login attempt the Panel checks.
type SFTPLogin struct {
	Type     string `json:"type"` // password | public_key
	Username string `json:"username"`
	Password string `json:"password"` // the password, or the public key in authorized_keys format
	IP       string `json:"ip"`
}

// SFTPGrant is the Panel's answer to a good login.
type SFTPGrant struct {
	Node   string `json:"node"`
	Server string `json:"server"`
	Token  string `json:"token"`
}

var (
	// ErrSFTPDenied is a wrong username, password or key, or no SFTP permission.
	ErrSFTPDenied = errors.New("gateway: sftp login refused")
	// ErrSFTPThrottled is too many failed logins.
	ErrSFTPThrottled = errors.New("gateway: too many sftp login attempts")
)

// SFTPAuthenticator checks logins; PanelClient is the real one.
type SFTPAuthenticator interface {
	SFTPAuth(ctx context.Context, login SFTPLogin) (*SFTPGrant, error)
}

// SFTPAuth implements SFTPAuthenticator.
//
//	POST /api/internal/gateway/sftp/auth -> 200 {node, server, token} | 403 | 409 (server busy or suspended) | 429
func (p *PanelClient) SFTPAuth(ctx context.Context, login SFTPLogin) (*SFTPGrant, error) {
	resp, err := p.do(ctx, http.MethodPost, "/api/internal/gateway/sftp/auth", login)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
		return nil, ErrSFTPDenied
	case http.StatusTooManyRequests:
		return nil, ErrSFTPThrottled
	default:
		return nil, fmt.Errorf("gateway: panel returned %d for an sftp login", resp.StatusCode)
	}
	var g SFTPGrant
	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
		return nil, err
	}
	if !nodeIDPattern.MatchString(g.Node) || !nodeIDPattern.MatchString(g.Server) || g.Token == "" {
		return nil, errors.New("gateway: panel returned an incomplete sftp grant")
	}
	return &g, nil
}

// NodeDialer opens a stream to a node (tunnel.Hub).
type NodeDialer interface {
	Dial(ctx context.Context, nodeUUID string) (net.Conn, error)
}

// SFTPServer is the gateway's SFTP listener.
type SFTPServer struct {
	Nodes   NodeDialer
	Auth    SFTPAuthenticator
	HostKey ssh.Signer
	Logf    func(string, ...any)
	// MaxConnections open at once (default 64).
	MaxConnections int
	// HandshakeTimeout for the SSH handshake and login (default 30s).
	HandshakeTimeout time.Duration
	// ProxyProtocol requires a PROXY protocol (v1 or v2) header on every connection and
	// takes the client's address from it. Turn it on only when nothing but the relay that
	// sends the header can reach the listener, since a client could otherwise forge it.
	ProxyProtocol bool

	open atomic.Int32
	wg   sync.WaitGroup
}

// SFTPUpgrade is what the node's GET /api/servers/{server}/sftp upgrades to.
const SFTPUpgrade = "vam-sftp"

func (s *SFTPServer) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *SFTPServer) config(ip string) *ssh.ServerConfig {
	login := func(meta ssh.ConnMetadata, typ, secret string) (*ssh.Permissions, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		g, err := s.Auth.SFTPAuth(ctx, SFTPLogin{Type: typ, Username: meta.User(), Password: secret, IP: ip})
		if err != nil {
			if !errors.Is(err, ErrSFTPDenied) {
				s.logf("sftp: login for %q from %s: %v", meta.User(), ip, err)
			}
			return nil, ErrSFTPDenied
		}
		return &ssh.Permissions{Extensions: map[string]string{"node": g.Node, "server": g.Server, "token": g.Token}}, nil
	}
	conf := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			return login(meta, "password", string(password))
		},
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			return login(meta, "public_key", string(ssh.MarshalAuthorizedKey(key)))
		},
		MaxAuthTries:  6,
		ServerVersion: "SSH-2.0-VAManager2",
	}
	conf.AddHostKey(s.HostKey)
	return conf
}

// Serve accepts SFTP connections until the listener is closed.
func (s *SFTPServer) Serve(l net.Listener) error {
	max := s.MaxConnections
	if max <= 0 {
		max = 64
	}
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				s.wg.Wait()
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			return err
		}
		if int(s.open.Add(1)) > max {
			s.open.Add(-1)
			_ = conn.Close()
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.open.Add(-1)
			s.handle(conn)
		}()
	}
}

func (s *SFTPServer) handle(conn net.Conn) {
	defer conn.Close()
	ip, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
	timeout := s.HandshakeTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if s.ProxyProtocol {
		client, br, err := readProxyHeader(conn)
		if err != nil {
			s.logf("sftp: connection from %s: %v", ip, err)
			return
		}
		if client != "" {
			ip = client
		}
		conn = &bufferedConn{Conn: conn, r: br}
	}
	sconn, chans, reqs, err := ssh.NewServerConn(conn, s.config(ip))
	if err != nil {
		return
	}
	defer sconn.Close()
	_ = conn.SetDeadline(time.Time{})
	go ssh.DiscardRequests(reqs)

	ext := sconn.Permissions.Extensions
	used := false // the token is good for one session
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "only sftp sessions are supported")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		if used {
			_, _ = ch.Stderr().Write([]byte("Open one SFTP session per connection.\r\n"))
			_ = ch.Close()
			go ssh.DiscardRequests(chReqs)
			continue
		}
		used = true
		go s.session(ch, chReqs, ext["node"], ext["server"], ext["token"], sconn.User())
	}
}

func (s *SFTPServer) session(ch ssh.Channel, reqs <-chan *ssh.Request, node, server, token, user string) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "subsystem" || len(req.Payload) < 4 || string(req.Payload[4:]) != "sftp" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		stream, rest, err := s.openNode(node, server, token)
		if err != nil {
			s.logf("sftp: %s on server %s: %v", user, server, err)
			_ = req.Reply(false, nil)
			_, _ = ch.Stderr().Write([]byte(err.Error() + "\r\n"))
			return
		}
		_ = req.Reply(true, nil)
		go ssh.DiscardRequests(reqs)
		pipe(ch, stream, rest)
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		return
	}
}

// openNode opens a stream to the node and upgrades it to an SFTP session.
func (s *SFTPServer) openNode(node, server, token string) (net.Conn, *bufio.Reader, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := s.Nodes.Dial(ctx, node)
	if err != nil {
		return nil, nil, errors.New("the node this server is on is offline")
	}
	_ = stream.SetDeadline(time.Now().Add(30 * time.Second))
	req, _ := http.NewRequest(http.MethodGet, "http://"+node+"/api/servers/"+url.PathEscape(server)+"/sftp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", SFTPUpgrade)
	if err := req.Write(stream); err != nil {
		stream.Close()
		return nil, nil, errors.New("the node could not be reached")
	}
	br := bufio.NewReader(stream)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		stream.Close()
		return nil, nil, errors.New("the node did not answer")
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		var body struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body)
		resp.Body.Close()
		stream.Close()
		if body.Error == "" {
			body.Error = resp.Status
		}
		return nil, nil, errors.New("the node refused the session: " + body.Error)
	}
	_ = stream.SetDeadline(time.Time{})
	return stream, br, nil
}

// pipe copies both ways until either side ends.
func pipe(ch ssh.Channel, stream net.Conn, rest *bufio.Reader) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(stream, ch)
		if cw, ok := stream.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = stream.Close()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(ch, rest)
		_ = ch.CloseWrite()
		done <- struct{}{}
	}()
	<-done
	_ = stream.Close()
	_ = ch.Close()
	<-done
}

// LoadOrCreateHostKey reads the SFTP host key, making one the first time. Keep the file:
// clients remember the key and warn when it changes.
func LoadOrCreateHostKey(path string) (ssh.Signer, error) {
	if b, err := os.ReadFile(path); err == nil {
		return ssh.ParsePrivateKey(b)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "vamanager2-gateway sftp")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(priv)
}
