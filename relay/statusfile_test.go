package relay

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPublishStatusWritesAndRemovesTheSummary(t *testing.T) {
	m := newTestManager(t, t.TempDir(), testKey(t), t.TempDir())
	path := filepath.Join(t.TempDir(), "relay", "status.json")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.PublishStatus(ctx, path, 10*time.Millisecond); close(done) }()

	deadline := time.Now().Add(2 * time.Second)
	var br *Brief
	for br == nil && time.Now().Before(deadline) {
		br = ReadBrief(path, time.Now())
		time.Sleep(5 * time.Millisecond)
	}
	if br == nil || br.Provider != ProviderDirect || br.State != StateOK {
		t.Fatalf("summary = %+v", br)
	}
	if ReadBrief(path, time.Now().Add(2*time.Minute)) != nil {
		t.Fatal("a stale summary must be ignored")
	}
	cancel()
	<-done
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("summary not removed when the node stops")
	}
}
