package relay

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Brief is the relay summary the node publishes for `vamanager2-node status` and the
// Windows service (which cannot call the authenticated node API).
type Brief struct {
	Provider  string    `json:"provider"`
	State     string    `json:"state"`
	Error     string    `json:"error,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// briefStaleAfter is how old a published summary may be before readers ignore it (the
// node is then not running).
const briefStaleAfter = time.Minute

// PublishStatus writes the relay summary to path now and every interval until ctx ends;
// the file is removed when it does.
func (m *Manager) PublishStatus(ctx context.Context, path string, interval time.Duration) {
	write := func() {
		st := m.Status()
		b, err := json.Marshal(Brief{Provider: st.Provider, State: st.State, Error: st.Error, UpdatedAt: time.Now().UTC()})
		if err != nil {
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return
		}
		tmp := path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, path)
		}
	}
	write()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = os.Remove(path)
			return
		case <-t.C:
			write()
		}
	}
}

// ReadBrief returns the published relay summary, or nil when there is none or it is stale.
func ReadBrief(path string, now time.Time) *Brief {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var br Brief
	if json.Unmarshal(b, &br) != nil || br.Provider == "" || now.Sub(br.UpdatedAt) > briefStaleAfter {
		return nil
	}
	return &br
}
