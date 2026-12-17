package gateway

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	testNode   = "11111111-1111-4111-8111-111111111111"
	testServer = "22222222-2222-4222-8222-222222222222"
)

type fakeAuth struct {
	mu     sync.Mutex
	logins []SFTPLogin
	key    ssh.PublicKey
}

func (f *fakeAuth) SFTPAuth(_ context.Context, l SFTPLogin) (*SFTPGrant, error) {
	f.mu.Lock()
	f.logins = append(f.logins, l)
	f.mu.Unlock()
	ok := l.Username == "alice.22222222" && ((l.Type == "password" && l.Password == "hunter2") ||
		(l.Type == "public_key" && f.key != nil && l.Password == string(ssh.MarshalAuthorizedKey(f.key))))
	if !ok {
		return nil, ErrSFTPDenied
	}
	return &SFTPGrant{Node: testNode, Server: testServer, Token: "signed-token"}, nil
}

// fakeNode answers the upgrade like a node and serves SFTP from a folder.
type fakeNode struct {
	root    string
	offline bool
	refuse  string
	headers chan http.Header
}

func (n *fakeNode) Dial(_ context.Context, node string) (net.Conn, error) {
	if n.offline || node != testNode {
		return nil, errors.New("offline")
	}
	a, b := net.Pipe()
	go func() {
		defer b.Close()
		br := bufio.NewReader(b)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		n.headers <- req.Header
		if req.URL.Path != "/api/servers/"+testServer+"/sftp" || n.refuse != "" {
			msg := n.refuse
			if msg == "" {
				msg = "wrong path"
			}
			_, _ = io.WriteString(b, "HTTP/1.1 403 Forbidden\r\nContent-Type: application/json\r\nConnection: close\r\n\r\n{\"error\":\""+msg+"\"}")
			return
		}
		_, _ = io.WriteString(b, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: vam-sftp\r\nConnection: Upgrade\r\n\r\n")
		srv, err := sftp.NewServer(struct {
			io.Reader
			io.WriteCloser
		}{br, b}, sftp.WithServerWorkingDirectory(n.root))
		if err != nil {
			return
		}
		_ = srv.Serve()
	}()
	return a, nil
}

func startSFTP(t *testing.T, node *fakeNode, auth *fakeAuth) string {
	t.Helper()
	key, err := LoadOrCreateHostKey(filepath.Join(t.TempDir(), "host_key"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &SFTPServer{Nodes: node, Auth: auth, HostKey: key, Logf: t.Logf}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { l.Close() })
	return l.Addr().String()
}

func dial(addr string, auth ...ssh.AuthMethod) (*ssh.Client, error) {
	return ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User: "alice.22222222", Auth: auth, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
	})
}

func TestSFTPThroughTheGateway(t *testing.T) {
	node := &fakeNode{root: t.TempDir(), headers: make(chan http.Header, 4)}
	if err := os.WriteFile(filepath.Join(node.root, "server.properties"), []byte("motd=hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	auth := &fakeAuth{}
	addr := startSFTP(t, node, auth)

	conn, err := dial(addr, ssh.Password("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	h := <-node.headers
	if h.Get("Authorization") != "Bearer signed-token" || h.Get("Upgrade") != SFTPUpgrade {
		t.Fatalf("node got headers %v", h)
	}

	f, err := client.Open("server.properties")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "motd=hi" {
		t.Fatalf("read %q", b)
	}
	w, err := client.Create("world.zip")
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 3<<20)
	if _, err := w.Write([]byte(big)); err != nil {
		t.Fatal(err)
	}
	w.Close()
	client.Close()
	got, _ := os.ReadFile(filepath.Join(node.root, "world.zip"))
	if len(got) != len(big) {
		t.Fatalf("uploaded %d bytes", len(got))
	}

	// The token is for one session: a second one on the same connection is refused.
	if _, err := sftp.NewClient(conn); err == nil {
		t.Fatal("second session accepted")
	}

	if l := auth.logins[0]; l.Type != "password" || l.IP != "127.0.0.1" {
		t.Fatalf("login %+v", l)
	}
}

func TestSFTPPublicKeyLogin(t *testing.T) {
	node := &fakeNode{root: t.TempDir(), headers: make(chan http.Header, 4)}
	_, priv, _ := ed25519.GenerateKey(nil)
	signer, _ := ssh.NewSignerFromKey(priv)
	addr := startSFTP(t, node, &fakeAuth{key: signer.PublicKey()})

	conn, err := dial(addr, ssh.PublicKeys(signer))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := sftp.NewClient(conn); err != nil {
		t.Fatal(err)
	}
}

func TestSFTPRefusals(t *testing.T) {
	node := &fakeNode{root: t.TempDir(), headers: make(chan http.Header, 4)}
	addr := startSFTP(t, node, &fakeAuth{})

	if _, err := dial(addr, ssh.Password("wrong")); err == nil {
		t.Fatal("wrong password accepted")
	}

	node.offline = true
	conn, err := dial(addr, ssh.Password("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sftp.NewClient(conn); err == nil {
		t.Fatal("session with the node offline")
	}
	conn.Close()

	node.offline, node.refuse = false, "This SFTP session is not authorized."
	conn, err = dial(addr, ssh.Password("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := sftp.NewClient(conn); err == nil {
		t.Fatal("session the node refused")
	}
}

func TestHostKeyIsKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k")
	a, err := LoadOrCreateHostKey(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreateHostKey(p)
	if err != nil {
		t.Fatal(err)
	}
	if ssh.FingerprintSHA256(a.PublicKey()) != ssh.FingerprintSHA256(b.PublicKey()) {
		t.Fatal("host key changed")
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("host key mode %v", st.Mode())
	}
}

func TestSFTPProxyProtocol(t *testing.T) {
	v2 := func(ip net.IP) []byte {
		b := append([]byte{}, proxyV2Sig...)
		b = append(b, 0x21, 0x11, 0, 12)
		b = append(b, ip.To4()...)
		return append(b, 127, 0, 0, 1, 0x30, 0x39, 0x07, 0xe6)
	}
	cases := map[string]struct {
		header []byte
		ip     string
	}{
		"v1":         {[]byte("PROXY TCP4 203.0.113.9 10.0.0.2 51234 2022\r\n"), "203.0.113.9"},
		"v1 ipv6":    {[]byte("PROXY TCP6 2001:db8::7 2001:db8::1 51234 2022\r\n"), "2001:db8::7"},
		"v1 unknown": {[]byte("PROXY UNKNOWN\r\n"), "127.0.0.1"},
		"v2":         {v2(net.ParseIP("198.51.100.7")), "198.51.100.7"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			node := &fakeNode{root: t.TempDir(), headers: make(chan http.Header, 4)}
			auth := &fakeAuth{}
			key, _ := LoadOrCreateHostKey(filepath.Join(t.TempDir(), "k"))
			l, _ := net.Listen("tcp", "127.0.0.1:0")
			defer l.Close()
			go func() {
				_ = (&SFTPServer{Nodes: node, Auth: auth, HostKey: key, ProxyProtocol: true}).Serve(l)
			}()

			raw, err := net.Dial("tcp", l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Write(c.header); err != nil {
				t.Fatal(err)
			}
			sc, chans, reqs, err := ssh.NewClientConn(raw, l.Addr().String(), &ssh.ClientConfig{
				User: "alice.22222222", Auth: []ssh.AuthMethod{ssh.Password("hunter2")}, HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			})
			if err != nil {
				t.Fatal(err)
			}
			ssh.NewClient(sc, chans, reqs).Close()
			auth.mu.Lock()
			defer auth.mu.Unlock()
			if got := auth.logins[0].IP; got != c.ip {
				t.Fatalf("login from %q, want %q", got, c.ip)
			}
		})
	}

	// Without the header the connection is dropped.
	node := &fakeNode{root: t.TempDir(), headers: make(chan http.Header, 4)}
	key, _ := LoadOrCreateHostKey(filepath.Join(t.TempDir(), "k"))
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	go func() { _ = (&SFTPServer{Nodes: node, Auth: &fakeAuth{}, HostKey: key, ProxyProtocol: true}).Serve(l) }()
	if _, err := dial(l.Addr().String(), ssh.Password("hunter2")); err == nil {
		t.Fatal("connection without a PROXY header accepted")
	}
}
