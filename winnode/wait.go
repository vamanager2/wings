package winnode

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"
)

// ReadState reads status.json.
func ReadState(p Paths) (State, error) {
	var st State
	b, err := os.ReadFile(p.Status())
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

// Ready reports whether the installer can show something useful: a pairing code, a setup
// code, or a paired node.
func (s State) Ready() bool {
	n := s.Node
	if s.Phase != PhaseRunning || n == nil {
		return false
	}
	switch n.Phase {
	case "pairing":
		return n.PairingCode != ""
	case "setup":
		return n.SetupCode != ""
	case "connected", "connecting":
		return true
	}
	return false
}

// WaitReady polls status.json until the node is Ready or ctx ends, and returns the last
// state seen.
func WaitReady(ctx context.Context, p Paths, interval time.Duration) State {
	var last State
	for {
		if st, err := ReadState(p); err == nil {
			last = st
			if st.Ready() {
				return st
			}
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(interval):
		}
	}
}

// INI renders the state for the installer (Inno Setup reads it with GetIniString).
func (s State) INI() string {
	clean := func(v string) string { return strings.NewReplacer("\r", " ", "\n", " ").Replace(v) }
	var b strings.Builder
	b.WriteString("[node]\r\n")
	put := func(k, v string) { b.WriteString(k + "=" + clean(v) + "\r\n") }
	put("ready", map[bool]string{true: "1", false: "0"}[s.Ready()])
	put("phase", s.Phase)
	put("message", s.Message)
	if n := s.Node; n != nil {
		put("node_phase", n.Phase)
		put("pairing_code", n.PairingCode)
		put("setup_code", n.SetupCode)
		put("panel_url", strings.TrimRight(n.PanelURL, "/"))
	}
	return b.String()
}
