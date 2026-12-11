package winnode

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary doubles as a node: started with WINNODE_FAKE_NODE=1 it prints a line
// and exits when its standard input closes, like the real node does for the service.
func TestMain(m *testing.M) {
	if os.Getenv("WINNODE_FAKE_NODE") == "1" {
		os.Stdout.WriteString("node started " + os.Getenv("VAM2_STOP_ON_STDIN_EOF") + "\n")
		if os.Getenv("WINNODE_IGNORE_STDIN") == "1" {
			time.Sleep(time.Minute)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Stdout.WriteString("node stopped\n")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestStartProcessStopsWhenStdinCloses(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	n := &Node{Exe: exe, Config: "c.yml"}
	spec := n.Spec(out)
	spec.Args = nil
	spec.Env = append(spec.Env, "WINNODE_FAKE_NODE=1")
	p, err := StartProcess(spec)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "start", func() bool { return strings.Contains(out.String(), "node started 1") })
	done := make(chan error, 1)
	go func() { done <- p.Wait() }()
	p.Stop()
	p.Stop() // twice is fine
	select {
	case err := <-done:
		if err != nil || !strings.Contains(out.String(), "node stopped") {
			t.Fatalf("err %v, output %q", err, out.String())
		}
	case <-time.After(10 * time.Second):
		p.Kill()
		t.Fatal("the node did not stop when its input closed")
	}
}

func TestKillEndsTheProcess(t *testing.T) {
	exe, _ := os.Executable()
	out := &syncBuffer{}
	p, err := StartProcess(LaunchSpec{Exe: exe, Env: []string{"WINNODE_FAKE_NODE=1", "WINNODE_IGNORE_STDIN=1"}, Output: out})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "start", func() bool { return strings.Contains(out.String(), "node started") })
	done := make(chan error, 1)
	go func() { done <- p.Wait() }()
	p.Kill()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a killed process exits with an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the process was not killed")
	}
}
