package winnode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFetchAgents(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("agent " + r.URL.Path))
	}))
	defer srv.Close()
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	agents := []Agent{
		{"playitd.exe", srv.URL + "/playitd", sum("agent /playitd")},
		{"pangolin.exe", srv.URL + "/pangolin", sum("something else")},
	}
	dir := filepath.Join(t.TempDir(), "agents")
	err := FetchAgents(context.Background(), srv.Client(), dir, agents, t.Logf)
	if err == nil || !strings.Contains(err.Error(), "pangolin.exe") || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "playitd.exe")); string(b) != "agent /playitd" {
		t.Fatalf("playitd = %q", b)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("a damaged download must leave nothing behind: %v", entries)
	}

	hits.Store(0)
	if err := FetchAgents(context.Background(), srv.Client(), dir, agents[:1], t.Logf); err != nil || hits.Load() != 0 {
		t.Fatalf("an installed agent is downloaded again: %v, %d", err, hits.Load())
	}
}

func TestWindowsAgentsArePinned(t *testing.T) {
	for _, a := range WindowsAgents {
		if !strings.HasPrefix(a.URL, "https://github.com/") || len(a.SHA256) != 64 || !strings.HasSuffix(a.Name, ".exe") {
			t.Errorf("%+v", a)
		}
	}
}

func TestKeepAgentsRunsPrerequisites(t *testing.T) {
	calls := 0
	s := &Service{Logf: t.Logf, Prerequisites: func(context.Context) error { calls++; return nil }}
	s.keepAgents(context.Background())
	if calls != 1 {
		t.Fatalf("Prerequisites ran %d times, want 1", calls)
	}
}

func TestVCRuntimeExitCodes(t *testing.T) {
	for code, ok := range map[int]bool{0: true, 3010: true, 1638: true, 1: false, 1603: false, 1602: false} {
		if vcRuntimeExitOK(code) != ok {
			t.Errorf("exit code %d: ok=%v, want %v", code, !ok, ok)
		}
	}
	if len(VCRuntime.SHA256) != 64 || !strings.Contains(strings.ToLower(VCRuntime.URL), VCRuntime.SHA256) {
		t.Errorf("the pinned digest does not match the one in Microsoft's URL")
	}
}
