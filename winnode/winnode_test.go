package winnode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCmd answers commands by the first matching substring of "name args...".
type fakeCmd struct {
	mu      sync.Mutex
	calls   []string
	replies map[string]string
	fail    map[string]error
	block   map[string]bool // block until ctx ends (sleep infinity)
}

func newFake() *fakeCmd {
	return &fakeCmd{replies: map[string]string{}, fail: map[string]error{}, block: map[string]bool{}}
}

func (f *fakeCmd) set(match, reply string) {
	f.mu.Lock()
	f.replies[match] = reply
	f.mu.Unlock()
}

func (f *fakeCmd) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	var reply string
	var err error
	var block bool
	for k, v := range f.block {
		if v && strings.Contains(line, k) {
			block = true
		}
	}
	best := ""
	for k := range f.replies {
		if strings.Contains(line, k) && len(k) > len(best) {
			best = k
		}
	}
	if best != "" {
		reply = f.replies[best]
	}
	for k, e := range f.fail {
		if strings.Contains(line, k) {
			err = e
		}
	}
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []byte(reply), err
}

func (f *fakeCmd) called(sub string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func (f *fakeCmd) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

func TestDecodeOutputHandlesUTF16(t *testing.T) {
	utf16 := []byte{0xff, 0xfe, 'V', 0, 'A', 0, 'M', 0, '\r', 0, '\n', 0}
	if got := decodeOutput(utf16); got != "VAM\r\n" {
		t.Fatalf("got %q", got)
	}
	if got := decodeOutput([]byte("Ubuntu\nVAManager2\n")); got != "Ubuntu\nVAManager2\n" {
		t.Fatalf("utf-8 changed: %q", got)
	}
}

func TestExists(t *testing.T) {
	f := newFake()
	w := &WSL{Cmd: f, Exe: "wsl.exe", Distro: DistroName}
	f.set("--list", "Ubuntu\r\nvamanager2\r\n")
	if ok, err := w.Exists(context.Background()); err != nil || !ok {
		t.Fatalf("exists = %v, %v", ok, err)
	}
	f.set("--list", "Ubuntu\r\n")
	if ok, _ := w.Exists(context.Background()); ok {
		t.Fatal("found a distro that is not there")
	}
	f.set("--list", "Windows Subsystem for Linux has no installed distributions.")
	f.fail["--list"] = errors.New("exit status 1")
	if ok, err := w.Exists(context.Background()); err != nil || ok {
		t.Fatalf("no distros: %v, %v", ok, err)
	}
}

func TestNetSyncOnlyTouchesItsOwnRules(t *testing.T) {
	f := newFake()
	n := &NetSync{Cmd: f, Netsh: "netsh.exe", State: filepath.Join(t.TempDir(), "network.json")}
	ctx := context.Background()
	ports := []Port{{25565, "tcp"}, {25565, "udp"}}

	if err := n.Apply(ctx, ports, NetNAT, "172.20.0.2"); err != nil {
		t.Fatal(err)
	}
	if f.called("firewall add rule name=VAManager2 game port 25565/tcp") != 1 ||
		f.called("firewall add rule name=VAManager2 game port 25565/udp") != 1 {
		t.Fatalf("firewall rules not added: %v", f.calls)
	}
	if f.called("portproxy add v4tov4 listenaddress=0.0.0.0 listenport=25565 connectaddress=172.20.0.2") != 1 {
		t.Fatalf("portproxy not added: %v", f.calls)
	}

	f.reset()
	if err := n.Apply(ctx, ports, NetNAT, "172.20.0.2"); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("an unchanged sync ran commands: %v", f.calls)
	}

	f.reset() // the distro got a new address
	_ = n.Apply(ctx, ports, NetNAT, "172.20.0.9")
	if f.called("connectaddress=172.20.0.9") != 1 || f.called("firewall") != 0 {
		t.Fatalf("address change: %v", f.calls)
	}

	f.reset() // the server was deleted
	_ = n.Apply(ctx, []Port{{25565, "udp"}}, NetNAT, "172.20.0.9")
	if f.called("firewall delete rule name=VAManager2 game port 25565/tcp") != 1 || f.called("portproxy delete v4tov4 listenaddress=0.0.0.0 listenport=25565") != 1 {
		t.Fatalf("removal: %v", f.calls)
	}
	if f.called("25565/udp") != 0 {
		t.Fatalf("kept rule touched: %v", f.calls)
	}

	f.reset()
	_ = n.RemoveAll(ctx)
	if f.called("delete") != 1 || f.called("add") != 0 {
		t.Fatalf("remove all: %v", f.calls)
	}

	// A failed add is retried on the next sync.
	f.reset()
	f.fail["add rule"] = errors.New("access denied")
	if err := n.Apply(ctx, ports, NetMirrored, ""); err == nil {
		t.Fatal("expected an error")
	}
	delete(f.fail, "add rule")
	f.reset()
	_ = n.Apply(ctx, ports, NetMirrored, "")
	if f.called("add rule") != 2 || f.called("portproxy") != 0 {
		t.Fatalf("retry / mirrored: %v", f.calls)
	}
}

// fakeProc is a node process the test controls.
type fakeProc struct {
	spec    LaunchSpec
	exit    chan error
	stopped chan struct{}
	killed  chan struct{}
	once    sync.Once
	// stopExits makes Stop end the process (a node that shuts down cleanly).
	stopExits bool
}

func (p *fakeProc) Wait() error { return <-p.exit }

func (p *fakeProc) Stop() {
	p.once.Do(func() {
		close(p.stopped)
		if p.stopExits {
			p.exit <- nil
		}
	})
}

func (p *fakeProc) Kill() {
	select {
	case <-p.killed:
	default:
		close(p.killed)
		p.exit <- errors.New("killed")
	}
}

// fakeLauncher records the node processes the service starts.
type fakeLauncher struct {
	mu        sync.Mutex
	procs     []*fakeProc
	fail      error
	stopExits bool
}

func (l *fakeLauncher) Launch(spec LaunchSpec) (Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fail != nil {
		return nil, l.fail
	}
	_, _ = spec.Output.Write([]byte("node output\n"))
	p := &fakeProc{spec: spec, exit: make(chan error, 2), stopped: make(chan struct{}), killed: make(chan struct{}), stopExits: l.stopExits}
	l.procs = append(l.procs, p)
	return p, nil
}

func (l *fakeLauncher) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.procs)
}

func (l *fakeLauncher) last() *fakeProc {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.procs[len(l.procs)-1]
}

func newTestService(t *testing.T) (*Service, *fakeCmd, *fakeLauncher) {
	t.Helper()
	f := newFake()
	l := &fakeLauncher{stopExits: true}
	dir := t.TempDir()
	install := filepath.Join(dir, "program")
	if err := os.MkdirAll(install, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(install, NodeExe)
	if err := os.WriteFile(exe, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := Paths{Data: filepath.Join(dir, "data")}
	s := &Service{
		Paths:  p,
		Config: Config{Edition: "selfhosted", PanelURL: "https://panel.test/", InstallDir: install},
		Node:   &Node{Cmd: f, Exe: exe, Config: p.NodeConfig(), Launch: l.Launch},
		Logf:   t.Logf,

		PollInterval: 10 * time.Millisecond, RestartDelay: 10 * time.Millisecond,
		MaxRestartDelay: 40 * time.Millisecond, StopTimeout: 200 * time.Millisecond,
	}
	s.Net = &NetSync{Cmd: f, Netsh: "netsh.exe", State: p.Network()}
	f.set("status --json", `{"phase":"pairing","edition":"selfhosted","panel_url":"https://panel.test","pairing_code":"BXKS-7Q4M","relay":{"provider":"direct","state":"ok"}}`)
	return s, f, l
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestServiceStartsTheNativeNode(t *testing.T) {
	s, f, l := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()

	waitUntil(t, "pairing.txt", func() bool { _, err := os.Stat(s.Paths.Pairing()); return err == nil })
	if l.count() != 1 {
		t.Fatalf("started %d nodes", l.count())
	}
	spec := l.last().spec
	if spec.Exe != s.Node.Exe || strings.Join(spec.Args, " ") != "--config "+s.Paths.NodeConfig() ||
		len(spec.Env) != 1 || spec.Env[0] != "VAM2_STOP_ON_STDIN_EOF=1" {
		t.Fatalf("spec = %+v", spec)
	}
	if b, _ := os.ReadFile(s.Paths.PanelURL()); string(b) != "https://panel.test\n" {
		t.Fatalf("panel-url = %q", b)
	}
	if b, _ := os.ReadFile(s.Paths.Pairing()); strings.TrimSpace(string(b)) != "BXKS-7Q4M" {
		t.Fatalf("pairing.txt = %q", b)
	}
	if b, _ := os.ReadFile(s.Paths.NodeConsole()); string(b) != "node output\n" {
		t.Fatalf("console log = %q", b)
	}
	if f.called("status --json") == 0 || f.called("netsh") != 0 {
		t.Fatalf("calls: %v", f.calls)
	}

	cancel()
	<-done
	select {
	case <-l.last().stopped:
	default:
		t.Fatal("the node was not asked to stop")
	}
	var st State
	b, _ := os.ReadFile(s.Paths.Status())
	if err := json.Unmarshal(b, &st); err != nil || st.Phase != PhaseStopping {
		t.Fatalf("service-status.json = %s", b)
	}
}

func TestServiceKeepsAPairedNodesPanel(t *testing.T) {
	s, _, _ := newTestService(t)
	_ = os.MkdirAll(s.Paths.Data, 0o755)
	_ = os.WriteFile(s.Paths.NodeConfig(), []byte("uuid: x\n"), 0o600)
	_ = os.WriteFile(s.Paths.PanelURL(), []byte("https://chosen.test\n"), 0o600)
	if err := s.prepare(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(s.Paths.PanelURL()); string(b) != "https://chosen.test\n" {
		t.Fatalf("panel-url changed: %q", b)
	}
}

func TestServiceRestartsANodeThatExits(t *testing.T) {
	s, _, l := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitUntil(t, "online", func() bool { return s.State().Node != nil })

	l.last().exit <- errors.New("exit status 2")
	waitUntil(t, "offline", func() bool { return s.State().Node == nil })
	if !strings.Contains(s.State().Message, "exit status 2") {
		t.Fatalf("message = %q", s.State().Message)
	}
	waitUntil(t, "restart", func() bool { return l.count() == 2 })
	waitUntil(t, "online again", func() bool { return s.State().Node != nil && s.State().Message == "" })
	cancel()
	<-done
}

func TestServiceRetriesAFailedStart(t *testing.T) {
	s, _, l := newTestService(t)
	l.fail = errors.New("access denied")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitUntil(t, "error", func() bool { return strings.Contains(s.State().Message, "access denied") })
	l.mu.Lock()
	l.fail = nil
	l.mu.Unlock()
	waitUntil(t, "recovery", func() bool { return l.count() == 1 && s.State().Node != nil })
	cancel()
	<-done
}

func TestServiceNeedsTheNode(t *testing.T) {
	s, _, _ := newTestService(t)
	_ = os.Remove(s.Node.Exe)
	if err := s.prepare(); err == nil || !strings.Contains(err.Error(), "run the installer again") {
		t.Fatalf("err = %v", err)
	}
}

func TestServiceKillsANodeThatDoesNotStop(t *testing.T) {
	s, _, l := newTestService(t)
	l.stopExits = false
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitUntil(t, "started", func() bool { return l.count() == 1 && s.current() != nil })
	cancel()
	<-done
	select {
	case <-l.last().killed:
	default:
		t.Fatal("the node was not killed")
	}
}

func TestUninstall(t *testing.T) {
	s, f, l := newTestService(t)
	_ = os.MkdirAll(s.Paths.Data, 0o755)
	_ = s.Net.Apply(context.Background(), []Port{{25565, "tcp"}}, NetMirrored, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitUntil(t, "started", func() bool { return s.current() != nil })

	// Not paired: nothing to tell the Panel.
	f.reset()
	if err := s.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.called("firewall delete") != 1 || f.called("reset --yes") != 0 {
		t.Fatalf("uninstall: %v", f.calls)
	}
	select {
	case <-l.last().stopped:
	default:
		t.Fatal("the node was not stopped first")
	}
	time.Sleep(50 * time.Millisecond)
	if l.count() != 1 {
		t.Fatal("the node was started again while uninstalling")
	}

	_ = os.WriteFile(s.Paths.NodeConfig(), []byte("uuid: x\n"), 0o600)
	f.fail["reset --yes"] = errors.New("panel unreachable")
	if err := s.Uninstall(context.Background()); err == nil || !strings.Contains(err.Error(), "remove it there by hand") {
		t.Fatalf("err = %v", err)
	}
	if f.called("--config "+s.Paths.NodeConfig()+" reset --yes") != 1 {
		t.Fatalf("calls: %v", f.calls)
	}
	cancel()
	<-done
}

func TestHandler(t *testing.T) {
	s, f, _ := newTestService(t)
	s.defaults()
	f.set("status --json", `{"phase":"pairing","panel_url":"https://panel.test","pairing_code":"BXKS-7Q4M"}`)
	s.running = &running{p: &fakeProc{}, exited: make(chan struct{})}
	s.poll(context.Background())
	h := &Handler{Svc: s, Token: func() (string, error) { return "secret-token", nil }}

	do := func(method, path, host string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Host = host
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	if w := do("GET", "/", "evil.example:8098", nil); w.Code != http.StatusForbidden {
		t.Fatalf("foreign host: %d", w.Code)
	}
	w := do("GET", "/", "127.0.0.1:8098", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `aria-label="BXKS-7Q4M"`) || !strings.Contains(w.Body.String(), "https://panel.test/nodes") {
		t.Fatalf("page: %d %s", w.Code, w.Body.String())
	}
	w = do("GET", "/api/status", "localhost:8098", nil)
	var got State
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Node.PairingCode != "BXKS-7Q4M" {
		t.Fatalf("api: %s", w.Body.String())
	}
	if w := do("GET", "/setup", "127.0.0.1:8098", nil); w.Code != http.StatusFound {
		t.Fatalf("setup outside Setup Mode: %d", w.Code)
	}

	_ = os.MkdirAll(s.Paths.Logs(), 0o755)
	_ = os.WriteFile(s.Paths.NodeLog(), []byte("INFO node line\n"), 0o644)
	if w := do("GET", "/logs", "127.0.0.1:8098", nil); !strings.Contains(w.Body.String(), "INFO node line") {
		t.Fatalf("logs: %s", w.Body.String())
	}

	_ = os.WriteFile(s.Paths.NodeConfig(), []byte("uuid: x\n"), 0o600)
	if w := do("POST", "/api/control/uninstall", "127.0.0.1:8098", map[string]string{"X-Control-Token": "wrong"}); w.Code != http.StatusForbidden {
		t.Fatalf("bad token: %d", w.Code)
	}
	if w := do("POST", "/api/control/uninstall", "127.0.0.1:8098", map[string]string{"X-Control-Token": "secret-token", "Origin": "https://evil.example"}); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", w.Code)
	}
	if f.called("reset --yes") != 0 {
		t.Fatal("uninstall ran without authorization")
	}
	s.running = nil
	if w := do("POST", "/api/control/uninstall", "127.0.0.1:8098", map[string]string{"X-Control-Token": "secret-token"}); w.Code != http.StatusNoContent {
		t.Fatalf("uninstall: %d %s", w.Code, w.Body.String())
	}
	if f.called("reset --yes") != 1 {
		t.Fatal("not unpaired")
	}
}

func TestSetupProxy(t *testing.T) {
	s, f, _ := newTestService(t)
	s.defaults()
	f.set("status --json", `{"phase":"setup","setup_code":"ABCD-1234","setup_url":"http://localhost:8099/setup"}`)
	s.running = &running{p: &fakeProc{}, exited: make(chan struct{})}
	s.poll(context.Background())
	h := &Handler{Svc: s, Token: func() (string, error) { return "", nil }}
	r := httptest.NewRequest("GET", "/", nil)
	r.Host = "127.0.0.1:8098"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `href="/setup"`) || !strings.Contains(w.Body.String(), `aria-label="ABCD-1234"`) {
		t.Fatalf("setup page link missing: %s", w.Body.String())
	}
	// Nothing listens on 127.0.0.1:8099 in the test: the proxy answers 502, which shows it
	// tried the node's Setup Mode port.
	r = httptest.NewRequest("GET", "/setup", nil)
	r.Host = "127.0.0.1:8098"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("proxy: %d", w.Code)
	}
}

func TestNodeStatusSkipsNoise(t *testing.T) {
	f := newFake()
	n := &Node{Cmd: f, Exe: "node.exe", Config: "c.yml"}
	f.set("status --json", "some warning\n{\"phase\":\"connected\",\"node_uuid\":\"u\"}\n")
	st, err := n.Status(context.Background())
	if err != nil || st.Phase != "connected" || st.NodeUUID != "u" {
		t.Fatalf("%+v %v", st, err)
	}
	f.set("status --json", "garbage")
	if _, err := n.Status(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
}

func TestCappedWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.log")
	w, err := newCappedWriter(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if n, err := w.Write([]byte("0123456")); n != 7 || err != nil {
			t.Fatal(n, err)
		}
	}
	_ = w.Close()
	b, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(b), "0123456012\r\n[output cut off") {
		t.Fatalf("%q", b)
	}
}

func TestPixelFont(t *testing.T) {
	for r, g := range glyphs {
		for _, row := range g {
			if len(row) != 5 {
				t.Fatalf("glyph %q has a row of %d", r, len(row))
			}
		}
	}
	svg := PixelSVG("ab-1", 4, "#fff")
	if !strings.Contains(svg, `width="92" height="28"`) || !strings.Contains(svg, `aria-label="AB-1"`) {
		t.Fatal(svg)
	}
	if strings.Contains(PixelSVG(`"><script>`, 1, "#fff"), "<script>") {
		t.Fatal("text not escaped")
	}
}

func TestFileLogRotates(t *testing.T) {
	l := &FileLog{Path: filepath.Join(t.TempDir(), "service.log"), MaxSize: 100}
	for i := 0; i < 10; i++ {
		l.Printf("line %d with some padding", i)
	}
	if _, err := os.Stat(l.Path + ".old"); err != nil {
		t.Fatal("not rotated")
	}
	if fi, _ := os.Stat(l.Path); fi.Size() > 200 {
		t.Fatalf("log too big: %d", fi.Size())
	}
}

func TestWaitReadyAndINI(t *testing.T) {
	p := Paths{Data: t.TempDir()}
	s := &Service{Paths: p, Config: Config{Edition: "cloud"}}
	s.update(func(st *State) { st.Phase = PhaseMigrating })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() {
		time.Sleep(50 * time.Millisecond)
		s.update(func(st *State) {
			st.Phase = PhaseRunning
			st.Node = &NodeStatus{Phase: "pairing", PairingCode: "BXKS-7Q4M", PanelURL: "https://panel.test/"}
		})
	}()
	st := WaitReady(ctx, p, 10*time.Millisecond)
	if !st.Ready() {
		t.Fatalf("not ready: %+v", st)
	}
	ini := st.INI()
	for _, want := range []string{"ready=1\r\n", "pairing_code=BXKS-7Q4M\r\n", "panel_url=https://panel.test\r\n"} {
		if !strings.Contains(ini, want) {
			t.Fatalf("ini missing %q:\n%s", want, ini)
		}
	}

	short, cancel2 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel2()
	s.update(func(st *State) { st.Phase, st.Message, st.Node = PhaseError, "WSL\nmissing", nil })
	st = WaitReady(short, p, 5*time.Millisecond)
	if st.Ready() || !strings.Contains(st.INI(), "message=WSL missing\r\n") {
		t.Fatalf("timeout state: %s", st.INI())
	}
}

func TestTrayView(t *testing.T) {
	if v := NewTrayView(nil, errors.New("refused")); v.Icon != "offline" || !strings.Contains(v.Status, "not running") {
		t.Fatalf("%+v", v)
	}
	v := NewTrayView(&State{Phase: PhaseRunning, Node: &NodeStatus{Phase: "pairing", PairingCode: "BXKS-7Q4M", PanelURL: "https://p.test/"}}, nil)
	if v.Icon != "waiting" || v.Code != "BXKS-7Q4M" || v.PanelURL != "https://p.test" {
		t.Fatalf("%+v", v)
	}
	v = NewTrayView(&State{Phase: PhaseRunning, Node: &NodeStatus{Phase: "connected", Relay: &RelayBrief{Provider: "playit", State: "ok"}}}, nil)
	if v.Icon != "online" || v.Status != "Online" || v.Relay != "playit (ok)" || v.Code != "" {
		t.Fatalf("%+v", v)
	}
	if v := NewTrayView(&State{Phase: PhaseError, Message: "boom"}, nil); v.Icon != "offline" || v.Status != "Problem: boom" {
		t.Fatalf("%+v", v)
	}
}
