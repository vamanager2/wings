//go:build !windows

package native

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/remote"
)

func TestMain(m *testing.M) {
	if dir := os.Getenv("NATIVE_TEST_EXTERNAL"); dir != "" {
		runExternalServer(dir)
		return
	}
	if path := os.Getenv("NATIVE_TEST_HOLD_LOCK"); path != "" {
		holdLock(path)
		return
	}
	externalInterval = 20 * time.Millisecond
	c, err := config.NewAtPath("")
	if err != nil {
		panic(err)
	}
	c.AuthenticationToken = "test"
	config.Set(c)
	os.Exit(m.Run())
}

// fakeJava behaves like a Minecraft server: it prints its arguments and the
// "Done" line, echoes commands, exits on "stop", crashes on "crash" and
// ignores "stop" when started with -Dstubborn.
const fakeJava = `#!/bin/sh
echo "args: $*"
echo "Done (1.0s)! For help, type \"help\""
stubborn=0
case "$*" in *-Dstubborn*) stubborn=1;; esac
while read -r line; do
  case "$line" in
    stop) echo "Stopping the server"; [ "$stubborn" = 1 ] || exit 0;;
    crash) echo "Exception in server tick loop"; exit 3;;
    *) echo "> $line";;
  esac
done
`

type stubRuntimes struct {
	path    string
	version int
}

func (s *stubRuntimes) Java(_ context.Context, version int, progress func(string)) (string, error) {
	s.version = version
	progress("Using Java " + string(rune('0'+version/10)) + string(rune('0'+version%10)))
	return s.path, nil
}

type console struct {
	mu    sync.Mutex
	lines []string
}

func (c *console) add(b []byte) {
	c.mu.Lock()
	c.lines = append(c.lines, string(b))
	c.mu.Unlock()
}

func (c *console) waitFor(t *testing.T, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, l := range c.lines {
			if strings.Contains(l, substr) {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Fatalf("console never showed %q; got %q", substr, c.lines)
}

func newTestEnv(t *testing.T, startup string, memoryMB int64) (*Environment, *console, *stubRuntimes) {
	t.Helper()
	tmp := t.TempDir()
	java := filepath.Join(tmp, "java")
	if err := os.WriteFile(java, []byte(fakeJava), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := &stubRuntimes{path: java}
	cfg := environment.NewConfiguration(environment.Settings{
		Limits: environment.Limits{MemoryLimit: memoryMB},
	}, []string{"STARTUP=" + startup, "SERVER_JARFILE=server.jar", "TZ=UTC"})
	win := false
	env := New(Options{
		ID:       "test",
		Dir:      filepath.Join(tmp, "server"),
		Home:     filepath.Join(tmp, "home"),
		Host:     ExecHost{},
		Runtimes: rt,
		Windows:  &win,
	}, &Metadata{
		Image: "ghcr.io/pterodactyl/yolks:java_17",
		Stop:  remote.ProcessStopConfiguration{Type: remote.ProcessStopCommand, Value: "stop"},
	}, cfg)
	c := &console{}
	env.SetLogCallback(c.add)
	t.Cleanup(func() { _ = env.Terminate(context.Background(), "SIGKILL") })
	return env, c, rt
}

func waitOffline(t *testing.T, env *Environment) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for env.State() != environment.ProcessOfflineState {
		if time.Now().After(deadline) {
			t.Fatalf("state is still %s", env.State())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartConsoleStop(t *testing.T) {
	env, c, rt := newTestEnv(t, "java -Xms128M -XX:MaxRAMPercentage=95.0 -jar {{SERVER_JARFILE}}", 2048)
	if err := env.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if env.State() != environment.ProcessStartingState {
		t.Fatalf("state = %s", env.State())
	}
	c.waitFor(t, "Done (")
	if rt.version != 17 {
		t.Fatalf("Java %d requested, want 17 from the image", rt.version)
	}
	// The JVM is told the server's memory, before the egg's flags.
	c.waitFor(t, "args: -XX:MaxRAM=2048m -Xms128M -XX:MaxRAMPercentage=95.0 -jar server.jar")

	if err := env.SendCommand("say hello"); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "> say hello")
	if hist, _ := env.Readlog(10); len(hist) < 3 {
		t.Fatalf("history = %q", hist)
	}
	if running, _ := env.IsRunning(context.Background()); !running {
		t.Fatal("not running")
	}

	if err := env.WaitForStop(context.Background(), 5*time.Second, false); err != nil {
		t.Fatal(err)
	}
	waitOffline(t, env)
	if code, oom, _ := env.ExitState(); code != 0 || oom {
		t.Fatalf("exit = %d oom=%v", code, oom)
	}
	if err := env.SendCommand("say late"); err == nil {
		t.Fatal("command accepted while stopped")
	}
}

func TestCrashExitCode(t *testing.T) {
	env, c, _ := newTestEnv(t, "java -jar server.jar", 0)
	if err := env.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "Done (")
	// No memory limit: nothing is added.
	c.waitFor(t, "args: -jar server.jar")
	if err := env.SendCommand("crash"); err != nil {
		t.Fatal(err)
	}
	waitOffline(t, env)
	if code, _, _ := env.ExitState(); code != 3 {
		t.Fatalf("exit = %d", code)
	}
}

func TestWaitForStopTerminatesStubbornServer(t *testing.T) {
	env, c, _ := newTestEnv(t, "java -Dstubborn -jar server.jar", 0)
	if err := env.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "Done (")
	start := time.Now()
	if err := env.WaitForStop(context.Background(), 300*time.Millisecond, true); err != nil {
		t.Fatal(err)
	}
	if env.State() != environment.ProcessOfflineState {
		t.Fatalf("state = %s", env.State())
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("took too long")
	}
	c.waitFor(t, "Stopping the server")
}

func TestStartRefusesShellStartup(t *testing.T) {
	env, _, _ := newTestEnv(t, "java -jar server.jar && rm -rf /", 0)
	if err := env.Start(context.Background()); err == nil {
		t.Fatal("started a startup command that needs a shell")
	}
	if env.State() != environment.ProcessOfflineState {
		t.Fatalf("state = %s", env.State())
	}
}

func TestCommandsRejectControlCharacters(t *testing.T) {
	env, c, _ := newTestEnv(t, "java -jar server.jar", 0)
	if err := env.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "Done (")
	if err := env.SendCommand("say hi\nop attacker"); err == nil {
		t.Fatal("command with a newline accepted")
	}
}

func TestLineRing(t *testing.T) {
	r := newLineRing(3)
	for _, l := range []string{"a", "b", "c", "d"} {
		r.Add(l)
	}
	if got := strings.Join(r.Last(10), ""); got != "bcd" {
		t.Fatalf("got %q", got)
	}
	if got := strings.Join(r.Last(2), ""); got != "cd" {
		t.Fatalf("got %q", got)
	}
}
