package native

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

// Windows refuses to rename a file that is open without sharing: reading the log must
// never keep the server from replacing it.
func TestLogTailDoesNotBlockRename(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "logs", "latest.log")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tail := &logTail{dir: dir}
		for {
			select {
			case <-stop:
				return
			default:
				tail.read()
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	for i := range 300 {
		if err := os.WriteFile(p, []byte(strings.Repeat("line\n", 5000)), 0o644); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		if err := os.Rename(p, fmt.Sprintf("%s.%d", p, i)); err != nil { // a new name each time, as Minecraft does
			t.Fatalf("round %d: %v", i, err)
		}
	}
}
