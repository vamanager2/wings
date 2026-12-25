//go:build !windows

package native

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pterodactyl/wings/environment"
)

// runExternalServer is the helper process: a Minecraft server started in a terminal.
// It logs, locks its world and ends when a file named "stop" appears.
func runExternalServer(dir string) {
	log, err := os.Create(filepath.Join(dir, "logs", "latest.log"))
	if err != nil {
		panic(err)
	}
	log.WriteString("Loading Minecraft\n")
	f, err := os.OpenFile(filepath.Join(dir, "world", "session.lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		panic(err)
	}
	f.WriteString("x")
	if err := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
		panic(err)
	}
	if os.Getenv("NATIVE_TEST_SLOW") == "" {
		log.WriteString("Done (1.0s)! For help, type \"help\"\n")
	}
	os.WriteFile(filepath.Join(dir, "ready"), nil, 0o644)
	for range 3000 {
		if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
			log.WriteString("Stopping the server\n")
			return
		}
		if b, err := os.ReadFile(filepath.Join(dir, "say")); err == nil {
			os.Remove(filepath.Join(dir, "say"))
			log.Write(b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startExternal(t *testing.T, env *Environment, extraEnv ...string) *exec.Cmd {
	t.Helper()
	for _, d := range []string{"logs", "world"} {
		if err := os.MkdirAll(filepath.Join(env.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"ready", "stop"} {
		os.Remove(filepath.Join(env.dir, f))
	}
	java := filepath.Join(t.TempDir(), "java") // the node only takes over Java
	if err := os.Link(os.Args[0], java); err != nil {
		b, err := os.ReadFile(os.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(java, b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(java)
	cmd.Env = append(append(os.Environ(), "NATIVE_TEST_EXTERNAL="+env.dir), extraEnv...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait() //nolint:errcheck
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	eventually(t, "the helper to start", func() bool {
		_, err := os.Stat(filepath.Join(env.dir, "ready"))
		return err == nil
	})
	return cmd
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func newExternalEnv(t *testing.T) (*Environment, *console) {
	t.Helper()
	env, c, _ := newTestEnv(t, "java -jar server.jar", 0)
	if err := env.Create(); err != nil {
		t.Fatal(err)
	}
	env.startedLine = func(l []byte) bool { return bytes.Contains(l, []byte("Done (")) }
	env.remoteCommand = func(_ context.Context, cmd string) (string, error) {
		if cmd == "stop" {
			return "Stopping", os.WriteFile(filepath.Join(env.dir, "stop"), nil, 0o644)
		}
		return "answer to " + cmd, nil
	}
	return env, c
}

func TestExternalServerIsTakenOver(t *testing.T) {
	env, c := newExternalEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go env.Watch(ctx, 20*time.Millisecond)

	startExternal(t, env)
	eventually(t, "running", func() bool { return env.State() == environment.ProcessRunningState })
	if !env.External() {
		t.Fatal("not marked as external")
	}
	c.waitFor(t, "Loading Minecraft")
	if up, _ := env.Uptime(ctx); up <= 0 || up > 60_000 {
		t.Fatalf("uptime = %d ms", up)
	}
	if err := os.WriteFile(filepath.Join(env.dir, "say"), []byte("Ann joined\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "Ann joined")
	if err := env.SendCommand("list"); err != nil {
		t.Fatal(err)
	}
	c.waitFor(t, "answer to list")
	if err := env.Start(ctx); err != nil { // already running: nothing to do
		t.Fatal(err)
	}

	if err := env.WaitForStop(ctx, 5*time.Second, false); err != nil {
		t.Fatal(err)
	}
	waitOffline(t, env)
	c.waitFor(t, "Stopping the server")
	if !env.WasExternal() {
		t.Fatal("forgot that the server was external; it would be restarted as crashed")
	}

	// Started again in the terminal: found again.
	startExternal(t, env)
	eventually(t, "running again", func() bool { return env.State() == environment.ProcessRunningState })
}

func TestExternalServerStarting(t *testing.T) {
	env, _ := newExternalEnv(t)
	startExternal(t, env, "NATIVE_TEST_SLOW=1")
	if !env.adoptExternal() {
		t.Fatal("not taken over")
	}
	if env.State() != environment.ProcessStartingState {
		t.Fatalf("state = %s, want starting", env.State())
	}
}

// Without RCON the server cannot be asked to stop. It must never be killed instead: its
// world is not saved.
func TestExternalServerIsNotKilledByStop(t *testing.T) {
	env, c := newExternalEnv(t)
	env.remoteCommand = func(context.Context, string) (string, error) { return "", errors.New("RCON is off") }
	cmd := startExternal(t, env)
	if !env.adoptExternal() {
		t.Fatal("not taken over")
	}
	if err := env.WaitForStop(context.Background(), time.Second, true); err == nil || !strings.Contains(err.Error(), "RCON is off") {
		t.Fatalf("err = %v", err)
	}
	if env.State() != environment.ProcessRunningState || unix.Kill(cmd.Process.Pid, 0) != nil {
		t.Fatalf("the server was stopped (state %s)", env.State())
	}
	if err := env.SendCommand("list"); err == nil {
		t.Fatal("command accepted")
	}
	_ = c
	// Kill is explicit, and does end it.
	if err := env.Terminate(context.Background(), "SIGKILL"); err != nil {
		t.Fatal(err)
	}
	waitOffline(t, env)
}

func TestExternalWorldLinkedElsewhere(t *testing.T) {
	other, _ := newExternalEnv(t)
	startExternal(t, other)
	env, _ := newExternalEnv(t)
	if err := os.Symlink(filepath.Join(other.dir, "world"), filepath.Join(env.dir, "world")); err != nil {
		t.Fatal(err)
	}
	if env.adoptExternal() {
		t.Fatal("took over another server's process through a link")
	}
}

func TestLogTailFollowsNewFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(s string) {
		t.Helper()
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	tail := &logTail{dir: dir, since: time.Now()}
	want := func(lines ...string) {
		t.Helper()
		var got []string
		for _, l := range tail.read() {
			got = append(got, string(l))
		}
		if strings.Join(got, "|") != strings.Join(lines, "|") {
			t.Fatalf("got %q, want %q", got, lines)
		}
	}
	want()
	write("one\r\ntw")
	want("one")
	write("o\n" + strings.Repeat("x", maxLogLine*2) + "\nend\n")
	want("two", strings.Repeat("x", maxLogLine), "end")
	os.Rename(p, p+".1")
	write("new day\n")
	want("new day")

	// A log from before the process started is not its log.
	old := time.Now().Add(-time.Hour)
	os.Chtimes(p, old, old)
	tail = &logTail{dir: dir, since: time.Now()}
	want()
}
