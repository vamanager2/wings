package winnode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Service phases (State.Phase).
const (
	PhaseStarting  = "starting"
	PhaseImporting = "importing" // first start: creating the WSL distro
	PhaseBooting   = "booting"
	PhaseRunning   = "running"
	PhaseError     = "error"
	PhaseStopping  = "stopping"
)

// State is what status.json, the status page and the tray app show.
type State struct {
	Phase      string      `json:"phase"`
	Message    string      `json:"message,omitempty"`
	Edition    string      `json:"edition"`
	Node       *NodeStatus `json:"node,omitempty"`
	Network    string      `json:"network,omitempty"` // mirrored | nat
	WSLAddress string      `json:"wsl_address,omitempty"`
	Ports      []Port      `json:"ports,omitempty"`
	Warnings   []string    `json:"warnings,omitempty"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

// Online reports whether the node is connected to its Panel.
func (s State) Online() bool { return s.Node != nil && s.Node.Phase == "connected" }

// Service keeps the node running in WSL: on start it creates the distro if needed,
// syncs the node files, keeps the distro alive and then watches the node.
type Service struct {
	Paths  Paths
	Config Config
	WSL    *WSL
	Net    *NetSync
	// Build is the Windows build number (mirrored networking needs 22621+).
	Build int
	// WSLConfig is the service account's %UserProfile%\.wslconfig.
	WSLConfig string
	Logf      func(string, ...any)

	PollInterval time.Duration
	NetInterval  time.Duration
	RetryDelay   time.Duration
	// KeepAliveDelay is the pause before the distro is started again after it stopped.
	KeepAliveDelay time.Duration

	mu      sync.Mutex
	state   State
	paused  bool // uninstalling
	lastNet time.Time
}

func (s *Service) defaults() {
	if s.Logf == nil {
		s.Logf = func(string, ...any) {}
	}
	if s.PollInterval == 0 {
		s.PollInterval = 5 * time.Second
	}
	if s.NetInterval == 0 {
		s.NetInterval = 30 * time.Second
	}
	if s.KeepAliveDelay == 0 {
		s.KeepAliveDelay = 5 * time.Second
	}
	if s.RetryDelay == 0 {
		s.RetryDelay = 30 * time.Second
	}
}

func (s *Service) networkMode() string {
	if MirroredSupported(s.Build) {
		return NetMirrored
	}
	return NetNAT
}

// State returns a copy of the current state.
func (s *Service) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *Service) update(f func(*State)) {
	s.mu.Lock()
	f(&s.state)
	s.state.Edition = s.Config.Edition
	s.state.Network = s.networkMode()
	s.state.UpdatedAt = time.Now().UTC()
	st := s.state
	s.mu.Unlock()
	s.writeFiles(st)
}

// writeFiles publishes status.json and pairing.txt (just the pairing code, for scripts
// and the installer).
func (s *Service) writeFiles(st State) {
	if b, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = writeFileAtomic(s.Paths.Status(), append(b, '\n'), 0o644)
	}
	code := ""
	if st.Node != nil && st.Node.Phase == "pairing" {
		code = st.Node.PairingCode
	}
	if code == "" {
		_ = os.Remove(s.Paths.Pairing())
	} else {
		_ = writeFileAtomic(s.Paths.Pairing(), []byte(code+"\r\n"), 0o644)
	}
}

func (s *Service) isPaused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// Run starts the node and watches it until ctx ends. Failures are shown in the state and
// retried; Run only returns when ctx ends.
func (s *Service) Run(ctx context.Context) {
	s.defaults()
	s.update(func(st *State) { st.Phase, st.Message = PhaseStarting, "" })
	for {
		err := s.prepare(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			break
		}
		s.Logf("starting the node failed: %v (retrying in %s)", err, s.RetryDelay)
		s.update(func(st *State) { st.Phase, st.Message = PhaseError, err.Error() })
		sleepCtx(ctx, s.RetryDelay)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			if !s.isPaused() {
				err := s.WSL.HoldOpen(ctx)
				if ctx.Err() != nil {
					return
				}
				if !s.isPaused() {
					s.Logf("the WSL distro stopped (%v); starting it again", err)
				}
			}
			sleepCtx(ctx, s.KeepAliveDelay)
		}
	}()
	s.update(func(st *State) { st.Phase, st.Message = PhaseRunning, "" })
	s.Logf("the node is running")

	t := time.NewTicker(s.PollInterval)
	defer t.Stop()
	for {
		if !s.isPaused() {
			s.poll(ctx)
		}
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-t.C:
		}
	}
}

func (s *Service) prepare(ctx context.Context) error {
	for _, d := range []string{s.Paths.Data, s.Paths.Logs()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	exists, err := s.WSL.Exists(ctx)
	if err != nil {
		return err
	}
	if MirroredSupported(s.Build) && s.WSLConfig != "" {
		changed, err := EnsureWSLConfig(s.WSLConfig, WSLConfigMirrored)
		if err != nil {
			return err
		}
		if changed && exists {
			s.Logf("networking mode changed; restarting WSL")
			_ = s.WSL.Shutdown(ctx)
		}
	}
	if !exists {
		s.update(func(st *State) {
			st.Phase, st.Message = PhaseImporting, "Setting up the node (first start, takes a few minutes)"
		})
		s.Logf("creating the %s WSL distro", s.WSL.Distro)
		if err := s.WSL.Import(ctx, s.Paths.Distro(), filepath.Join(s.Config.InstallDir, RootfsFile)); err != nil {
			return err
		}
	}
	s.update(func(st *State) { st.Phase, st.Message = PhaseBooting, "Starting the node" })
	if state, err := s.WSL.WaitForSystemd(ctx); err != nil {
		return err
	} else if state != "running" {
		s.Logf("systemd in the distro is %q", state)
	}
	updated, err := s.WSL.SyncNode(ctx, filepath.Join(s.Config.InstallDir, LinuxDir))
	if err != nil {
		return err
	}
	if updated {
		s.Logf("installed the node files from %s", s.Config.InstallDir)
	}
	if s.Config.Edition == "selfhosted" && s.Config.PanelURL != "" {
		if err := s.WSL.SetPanelURL(ctx, s.Config.PanelURL); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) poll(ctx context.Context) {
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	node, err := s.WSL.NodeStatus(pctx)
	if ctx.Err() != nil {
		return
	}
	s.update(func(st *State) {
		st.Node = node
		st.Message = ""
		if err != nil {
			st.Message = "The node is not responding: " + err.Error()
		}
	})
	if node != nil && time.Since(s.lastNet) >= s.NetInterval {
		s.lastNet = time.Now()
		s.syncNetwork(pctx, node)
	}
}

func (s *Service) syncNetwork(ctx context.Context, node *NodeStatus) {
	if node.Relay == nil {
		return // the node is not running (yet); keep the rules as they are
	}
	mode := s.networkMode()
	var ports []Port
	var addr string
	var warnings []string
	if node.Relay.Provider == "direct" {
		var err error
		if ports, err = s.WSL.PublishedPorts(ctx); err != nil {
			s.Logf("listing game ports: %v", err)
			return
		}
		if mode == NetNAT {
			if addr, err = s.WSL.Address(ctx); err != nil {
				s.Logf("finding the distro address: %v", err)
				return
			}
			for _, p := range ports {
				if p.Proto == "udp" {
					warnings = append(warnings, "UDP ports cannot be forwarded on Windows 10; use a relay or Windows 11 22H2+ for UDP games.")
					break
				}
			}
		}
	}
	if err := s.Net.Apply(ctx, ports, mode, addr); err != nil {
		s.Logf("updating firewall/port rules: %v", err)
	}
	s.update(func(st *State) { st.Ports, st.WSLAddress, st.Warnings = ports, addr, warnings })
}

// Stop stops the node and the distro (the service is stopping).
func (s *Service) Stop(ctx context.Context) {
	s.defaults()
	s.update(func(st *State) { st.Phase, st.Message, st.Node = PhaseStopping, "", nil })
	if err := s.WSL.StopNode(ctx); err != nil {
		s.Logf("stopping the node: %v", err)
	}
	if err := s.WSL.Terminate(ctx); err != nil {
		s.Logf("stopping the WSL distro: %v", err)
	}
}

// Uninstall unpairs the node and removes the rules the service made; with purge it also
// deletes the distro (all game server data). The service is stopped afterwards.
func (s *Service) Uninstall(ctx context.Context, purge bool) error {
	s.defaults()
	s.mu.Lock()
	s.paused = true
	s.mu.Unlock()
	var errs []error
	if err := s.Net.RemoveAll(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := s.WSL.ResetNode(ctx); err != nil {
		s.Logf("unpairing: %v", err)
		errs = append(errs, errors.New("could not remove the node from the Panel; remove it there by hand"))
	}
	_ = s.WSL.Terminate(ctx)
	if purge {
		if err := s.WSL.Unregister(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
