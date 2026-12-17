//go:build !windows

package native

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pterodactyl/wings/environment"
)

// holdLock is the helper process: it locks the file like a running Minecraft
// server, says so, and waits to be killed.
func holdLock(path string) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		panic(err)
	}
	lk := unix.Flock_t{Type: unix.F_WRLCK}
	if err := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &lk); err != nil {
		panic(err)
	}
	os.Stdout.WriteString("locked\n")
	time.Sleep(time.Minute)
}

func TestWorldLock(t *testing.T) {
	dir := t.TempDir()
	if got := worldLock(dir); got != "" {
		t.Fatalf("no world: got %q", got)
	}
	write := func(name, s string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("world/session.lock", "x")
	if got := worldLock(dir); got != filepath.Join(dir, "world", "session.lock") {
		t.Fatalf("default world: got %q", got)
	}
	write("server.properties", "#c\nlevel-name = Vita\r\nmotd=x\n")
	if got := worldLock(dir); got != "" {
		t.Fatalf("named world without a lock: got %q", got)
	}
	write("Vita/session.lock", "x")
	if got := worldLock(dir); got != filepath.Join(dir, "Vita", "session.lock") {
		t.Fatalf("named world: got %q", got)
	}
	write("server.properties", "level-name=../outside\n")
	write("../outside/session.lock", "x")
	if got := worldLock(dir); got != "" {
		t.Fatalf("level-name escaped the server's files: %q", got)
	}
}

func TestStartRefusesWorldInUse(t *testing.T) {
	env, c, _ := newTestEnv(t, "java -jar server.jar", 0)
	if err := env.Create(); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(env.dir, "world", "session.lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// An unlocked session.lock (left by a server that stopped) is fine.
	if h, err := findLockHolder(lock); err != nil || h != nil {
		t.Fatalf("unlocked file: holder %v, err %v", h, err)
	}

	helper := exec.Command(os.Args[0], "-test.run=^$")
	helper.Env = append(os.Environ(), "NATIVE_TEST_HOLD_LOCK="+lock)
	out, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = helper.Process.Kill(); _ = helper.Wait() })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("helper said %q, %v", line, err)
	}

	err = env.Start(context.Background())
	if err == nil {
		t.Fatal("started while another process has the world open")
	}
	if env.State() != environment.ProcessOfflineState {
		t.Fatalf("state = %s", env.State())
	}
	for _, want := range []string{"already running outside VAManager", "PID " + strconv.Itoa(helper.Process.Pid), "world/session.lock"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}

	_ = helper.Process.Kill()
	_ = helper.Wait()
	if err := env.Start(context.Background()); err != nil {
		t.Fatalf("start after the other copy ended: %v", err)
	}
	c.waitFor(t, "Done (")
}
