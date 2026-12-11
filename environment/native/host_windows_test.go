//go:build windows

package native

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/remote"
)

// These tests need the fake server built for Windows:
//
//	GOOS=windows go build -o fakeserver.exe ./environment/native/testdata/fakeserver
//
// and its path in NATIVE_FAKE_SERVER. They run the Windows host without
// per-server accounts (Isolate off), as creating accounts needs a real,
// elevated Windows.

func TestMain(m *testing.M) {
	c, err := config.NewAtPath("")
	if err != nil {
		panic(err)
	}
	c.AuthenticationToken = "test"
	config.Set(c)
	os.Exit(m.Run())
}

type fixedJava string

func (f fixedJava) Java(context.Context, int, func(string)) (string, error) { return string(f), nil }

type winConsole struct {
	mu    sync.Mutex
	lines []string
}

func (c *winConsole) add(b []byte) {
	c.mu.Lock()
	c.lines = append(c.lines, string(b))
	c.mu.Unlock()
}

func (c *winConsole) find(prefix string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.lines {
		if strings.HasPrefix(l, prefix) {
			return l, true
		}
	}
	return "", false
}

func (c *winConsole) waitFor(t *testing.T, prefix string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if l, ok := c.find(prefix); ok {
			return l
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Fatalf("console never showed %q; got %q", prefix, c.lines)
	return ""
}

func newWindowsTestEnv(t *testing.T, startup string) (*Environment, *winConsole, string) {
	t.Helper()
	fake := os.Getenv("NATIVE_FAKE_SERVER")
	if fake == "" {
		t.Skip("NATIVE_FAKE_SERVER is not set")
	}
	tmp := t.TempDir()
	cfg := environment.NewConfiguration(environment.Settings{
		Limits: environment.Limits{MemoryLimit: 1024, CpuLimit: 100},
	}, []string{"STARTUP=" + startup, "SERVER_JARFILE=server.jar", "PATH=C:\\evil", "USERPROFILE=C:\\evil"})
	home := filepath.Join(tmp, "home")
	env := New(Options{
		ID:       "11111111-2222-3333-4444-555555555555",
		Dir:      filepath.Join(tmp, "server"),
		Home:     home,
		Host:     &WindowsHost{Isolate: false},
		Runtimes: fixedJava(fake),
	}, &Metadata{
		Image: "ghcr.io/pterodactyl/yolks:java_21",
		Stop:  remote.ProcessStopConfiguration{Type: remote.ProcessStopCommand, Value: "stop"},
	}, cfg)
	c := &winConsole{}
	env.SetLogCallback(c.add)
	t.Cleanup(func() { _ = env.Terminate(context.Background(), "SIGKILL") })
	return env, c, home
}

func waitState(t *testing.T, env *Environment, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for env.State() != want {
		if time.Now().After(deadline) {
			t.Fatalf("state is %s, want %s", env.State(), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWindowsHostConsoleAndStop(t *testing.T) {
	os.Setenv("VAM2_NODE_SECRET", "must-not-leak")
	env, c, home := newWindowsTestEnv(t, "java -Xms128M -jar {{SERVER_JARFILE}}")
	if err := env.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "Done (")
	if l := c.waitFor(t, "args: "); l != "args: -XX:MaxRAM=1024m -Xms128M -jar server.jar" {
		t.Fatalf("got %q", l)
	}
	// The process gets its own home, not the node's or a server variable's.
	if l := c.waitFor(t, "home: "); l != "home: "+home {
		t.Fatalf("got %q, want home %q", l, home)
	}
	// The node's own environment is not passed on.
	if l := c.waitFor(t, "node-secret: "); l != "node-secret: " {
		t.Fatalf("node environment leaked: %q", l)
	}

	if err := env.SendCommand("say hi"); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "> say hi")

	if err := env.WaitForStop(context.Background(), 10*time.Second, false); err != nil {
		t.Fatal(err)
	}
	waitState(t, env, environment.ProcessOfflineState)
	if code, _, _ := env.ExitState(); code != 0 {
		t.Fatalf("exit code %d", code)
	}
}

func TestWindowsHostCrashAndKillTree(t *testing.T) {
	env, c, _ := newWindowsTestEnv(t, "java -Dstubborn -jar server.jar")
	if err := env.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "Done (")
	if err := env.SendCommand("spawn"); err != nil {
		t.Fatal(err)
	}
	var childPID uint32
	if _, err := fmt.Sscanf(c.waitFor(t, "child "), "child %d", &childPID); err != nil {
		t.Fatal(err)
	}

	// The server ignores "stop": it is ended, with its child.
	if err := env.WaitForStop(context.Background(), 500*time.Millisecond, true); err != nil {
		t.Fatal(err)
	}
	waitState(t, env, environment.ProcessOfflineState)
	if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, childPID); err == nil {
		ev, _ := windows.WaitForSingleObject(h, 5000)
		_ = windows.CloseHandle(h)
		if ev != windows.WAIT_OBJECT_0 {
			t.Fatal("the server's child process is still running")
		}
	}

	// Crash exit codes are reported.
	env2, c2, _ := newWindowsTestEnv(t, "java -jar server.jar")
	if err := env2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c2.waitFor(t, "Done (")
	if err := env2.SendCommand("crash"); err != nil {
		t.Fatal(err)
	}
	waitState(t, env2, environment.ProcessOfflineState)
	if code, _, _ := env2.ExitState(); code != 3 {
		t.Fatalf("exit code %d", code)
	}
}

func TestWindowsHostUsage(t *testing.T) {
	env, c, _ := newWindowsTestEnv(t, "java -jar server.jar")
	stats := make(chan environment.Stats, 8)
	ch := make(chan []byte, 64)
	env.Events().On(ch)
	go func() {
		for b := range ch {
			_ = b
		}
	}()
	if err := env.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "Done (")
	p, _ := env.running()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		u, err := p.Usage()
		if err == nil && u.Memory > 0 {
			stats <- environment.Stats{Memory: u.Memory}
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	select {
	case s := <-stats:
		t.Logf("memory in use: %d bytes", s.Memory)
	default:
		t.Fatal("no memory usage reported")
	}
}

func TestAccountName(t *testing.T) {
	if got := AccountName("0A1B2C3D-4E5F-6789-abcd-ef0123456789"); got != "vam2-0a1b2c3d4e5f" || len(got) > 20 {
		t.Fatalf("got %q", got)
	}
}

// usersAccess returns the access mask BUILTIN\Users is granted on path, and
// whether that grant is inherited by what is inside.
func usersAccess(t *testing.T, path string) (mask windows.ACCESS_MASK, inherits bool) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	users, _ := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if sid.Equals(users) {
			mask |= ace.Mask
			inherits = inherits || ace.Header.AceFlags&(windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE) != 0
		}
	}
	return mask, inherits
}

// A locked-down directory made listable lets Users list and open it (Java's
// toRealPath needs both), but grants nothing on what is inside.
func TestAllowUsersList(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "base")
	if err := LockDown(dir); err != nil {
		t.Fatal(err)
	}
	if mask, _ := usersAccess(t, dir); mask != 0 {
		t.Fatalf("Users still has access %#x after LockDown", mask)
	}
	if err := AllowUsersList(dir); err != nil {
		t.Fatal(err)
	}
	const need = windows.FILE_LIST_DIRECTORY | windows.SYNCHRONIZE | windows.FILE_TRAVERSE
	mask, inherits := usersAccess(t, dir)
	if mask&need != need {
		t.Fatalf("Users has %#x on the directory, need %#x", mask, need)
	}
	if inherits {
		t.Fatal("the Users grant is inherited by what is inside")
	}
	child := filepath.Join(dir, "server")
	if err := os.Mkdir(child, 0o750); err != nil {
		t.Fatal(err)
	}
	if mask, _ := usersAccess(t, child); mask != 0 {
		t.Fatalf("Users has %#x on a directory inside", mask)
	}
}
