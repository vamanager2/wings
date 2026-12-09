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

func TestParseDockerPorts(t *testing.T) {
	out := "0.0.0.0:25565->25565/tcp, [::]:25565->25565/tcp, 0.0.0.0:25565->25565/udp\n" +
		"192.168.1.5:19132->19132/udp\n\n" +
		"0.0.0.0:27015-27016->27015-27016/tcp\n" +
		"8080/tcp\n"
	got := ParseDockerPorts(out)
	want := []Port{{19132, "udp"}, {25565, "tcp"}, {25565, "udp"}, {27015, "tcp"}, {27016, "tcp"}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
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

func newTestService(t *testing.T, build int) (*Service, *fakeCmd) {
	t.Helper()
	f := newFake()
	dir := t.TempDir()
	s := &Service{
		Paths:  Paths{Data: filepath.Join(dir, "data")},
		Config: Config{Edition: "selfhosted", PanelURL: "https://panel.test", InstallDir: `C:\Program Files\VAManager 2.0 Node`},
		WSL:    &WSL{Cmd: f, Exe: "wsl.exe", Distro: DistroName},
		Build:  build, WSLConfig: filepath.Join(dir, "profile", ".wslconfig"),
		Logf:         t.Logf,
		PollInterval: 10 * time.Millisecond, NetInterval: 10 * time.Millisecond,
		RetryDelay: 10 * time.Millisecond, KeepAliveDelay: 10 * time.Millisecond,
	}
	s.Net = &NetSync{Cmd: f, Netsh: "netsh.exe", State: s.Paths.Network()}
	f.set("--list", "Ubuntu\n")
	f.set("is-system-running", "running\n")
	f.set("/bin/sh -c set -e", "updated\n")
	f.set("status --json", `{"phase":"pairing","edition":"selfhosted","panel_url":"https://panel.test","pairing_code":"BXKS-7Q4M","relay":{"provider":"direct","state":"ok"}}`)
	f.set("docker ps", "0.0.0.0:25565->25565/tcp, 0.0.0.0:19132->19132/udp\n")
	f.set("hostname -I", "172.20.0.2 fd00::2\n")
	f.block["/bin/sleep infinity"] = true
	return s, f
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

func TestServiceFirstStartOnWindows10(t *testing.T) {
	s, f := newTestService(t, 19045)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()

	waitUntil(t, "port forwarding", func() bool { return f.called("portproxy add") > 0 })
	waitUntil(t, "pairing.txt", func() bool { _, err := os.Stat(s.Paths.Pairing()); return err == nil })
	cancel()
	<-done

	if f.called("--import VAManager2 "+s.Paths.Distro()+" "+filepath.Join(s.Config.InstallDir, RootfsFile)+" --version 2") != 1 {
		t.Fatalf("distro not imported: %v", f.calls)
	}
	if f.called("wslpath -u") != 1 {
		t.Fatal("node files not synced")
	}
	if f.called("/etc/vamanager2/panel-url") != 1 || f.called("https://panel.test") < 1 {
		t.Fatal("panel URL not written into the distro")
	}
	if b, _ := os.ReadFile(s.Paths.Pairing()); strings.TrimSpace(string(b)) != "BXKS-7Q4M" {
		t.Fatalf("pairing.txt = %q", b)
	}
	if _, err := os.Stat(s.WSLConfig); err == nil {
		t.Fatal("Windows 10 must not get mirrored networking")
	}
	if f.called("listenport=25565 connectaddress=172.20.0.2") != 1 || f.called("listenport=19132") != 0 {
		t.Fatalf("NAT forwarding wrong (UDP cannot be forwarded): %v", f.calls)
	}

	var st State
	b, _ := os.ReadFile(s.Paths.Status())
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if st.Node == nil || st.Node.PairingCode != "BXKS-7Q4M" || st.Network != NetNAT || len(st.Warnings) != 1 {
		t.Fatalf("status.json = %s", b)
	}
}

func TestServiceOnWindows11UsesMirroredNetworking(t *testing.T) {
	s, f := newTestService(t, 22631)
	f.set("--list", "VAManager2\n")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitUntil(t, "firewall", func() bool { return f.called("firewall add rule") == 2 })
	cancel()
	<-done

	if b, _ := os.ReadFile(s.WSLConfig); string(b) != WSLConfigMirrored {
		t.Fatalf(".wslconfig = %q", b)
	}
	if f.called("--shutdown") != 1 {
		t.Fatal("WSL must restart for the networking mode to apply")
	}
	if f.called("--import") != 0 || f.called("portproxy") != 0 {
		t.Fatalf("unexpected: %v", f.calls)
	}
}

func TestServiceRemovesRulesWhenARelayIsChosen(t *testing.T) {
	s, f := newTestService(t, 22631)
	f.set("--list", "VAManager2\n")
	_ = s.Net.Apply(context.Background(), []Port{{25565, "tcp"}}, NetMirrored, "")
	f.set("status --json", `{"phase":"connected","relay":{"provider":"playit","state":"ok"}}`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitUntil(t, "rule removal", func() bool { return f.called("firewall delete rule") == 1 })
	cancel()
	<-done
	if !s.State().Online() {
		t.Fatal("a connected node is online")
	}
	if _, err := os.Stat(s.Paths.Pairing()); err == nil {
		t.Fatal("pairing.txt must go once paired")
	}
}

func TestServiceRetriesAFailedStart(t *testing.T) {
	s, f := newTestService(t, 19045)
	f.fail["--import"] = errors.New("WSL is not installed")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	waitUntil(t, "error state", func() bool { return s.State().Phase == PhaseError })
	if !strings.Contains(s.State().Message, "WSL is not installed") {
		t.Fatalf("message = %q", s.State().Message)
	}
	f.mu.Lock()
	delete(f.fail, "--import")
	f.mu.Unlock()
	waitUntil(t, "recovery", func() bool { return s.State().Phase == PhaseRunning })
	cancel()
	<-done
}

func TestStopAndUninstall(t *testing.T) {
	s, f := newTestService(t, 19045)
	_ = s.Net.Apply(context.Background(), []Port{{25565, "tcp"}}, NetNAT, "172.20.0.2")
	f.reset()
	s.Stop(context.Background())
	if f.called("systemctl stop vamanager2-node") != 1 || f.called("--terminate VAManager2") != 1 {
		t.Fatalf("stop: %v", f.calls)
	}

	f.reset()
	if err := s.Uninstall(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if f.called("reset --yes") != 1 || f.called("firewall delete") != 1 || f.called("portproxy delete") != 1 || f.called("--unregister") != 0 {
		t.Fatalf("uninstall (keep data): %v", f.calls)
	}
	f.reset()
	f.fail["reset --yes"] = errors.New("panel unreachable")
	err := s.Uninstall(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "remove it there by hand") {
		t.Fatalf("err = %v", err)
	}
	if f.called("--unregister VAManager2") != 1 {
		t.Fatal("purge must unregister the distro even if unpairing failed")
	}
}

func TestHandler(t *testing.T) {
	s, f := newTestService(t, 22631)
	s.defaults()
	st := `{"phase":"pairing","panel_url":"https://panel.test","pairing_code":"BXKS-7Q4M"}`
	f.set("status --json", st)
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

	if w := do("POST", "/api/control/uninstall", "127.0.0.1:8098", map[string]string{"X-Control-Token": "wrong"}); w.Code != http.StatusForbidden {
		t.Fatalf("bad token: %d", w.Code)
	}
	if w := do("POST", "/api/control/uninstall", "127.0.0.1:8098", map[string]string{"X-Control-Token": "secret-token", "Origin": "https://evil.example"}); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", w.Code)
	}
	if f.called("reset --yes") != 0 {
		t.Fatal("uninstall ran without authorization")
	}
	if w := do("POST", "/api/control/uninstall?purge=1", "127.0.0.1:8098", map[string]string{"X-Control-Token": "secret-token"}); w.Code != http.StatusNoContent {
		t.Fatalf("uninstall: %d %s", w.Code, w.Body.String())
	}
	if f.called("--unregister") != 1 {
		t.Fatal("purge not applied")
	}
}

func TestSetupProxy(t *testing.T) {
	s, f := newTestService(t, 22631)
	s.defaults()
	f.set("status --json", `{"phase":"setup","setup_code":"ABCD-1234","setup_url":"http://localhost:8099/setup"}`)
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
	s.update(func(st *State) { st.Phase = PhaseImporting })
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
