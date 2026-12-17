package winnode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// Service phases (State.Phase).
const (
	PhaseStarting  = "starting"
	PhaseMigrating = "migrating" // moving a WSL-based node over (done by the installer)
	PhaseRunning   = "running"
	PhaseError     = "error"
	PhaseStopping  = "stopping"
)

// State is what service-status.json, the status page and the tray app show.
type State struct {
	Phase    string      `json:"phase"`
	Message  string      `json:"message,omitempty"`
	Edition  string      `json:"edition"`
	Node     *NodeStatus `json:"node,omitempty"`
	Warnings []string    `json:"warnings,omitempty"`
	// LastUpdate is the last update from the Panel, if any.
	LastUpdate *UpdateInfo `json:"last_update,omitempty"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

// Online reports whether the node is connected to its Panel.
func (s State) Online() bool { return s.Node != nil && s.Node.Phase == "connected" }

// Service keeps the native node running: it starts vamanager2-node.exe, starts it
// again when it exits, and polls its status for the status page and tray app.
type Service struct {
	Paths  Paths
	Config Config
	Node   *Node
	// Net removes the node's firewall rules when the node is uninstalled (the node
	// itself keeps them in line with its game ports while it runs).
	Net *NetSync
	// Agents are the relay agents to keep installed in AgentsDir.
	Agents    []Agent
	AgentsDir string
	// Upkeep installs what game servers need from Windows (the Visual C++ runtime)
	// if missing, and finishes cleanups the installer could not. Like the agents, it
	// is retried hourly while it fails.
	Upkeep func(ctx context.Context) error
	// Updates installs updates the node downloaded from the Panel; nil turns them off.
	Updates *Updates
	Logf    func(string, ...any)

	PollInterval time.Duration
	// RestartDelay is the pause before the node is started again after it exited; it
	// doubles, up to MaxRestartDelay, while the node keeps exiting soon after starting.
	RestartDelay    time.Duration
	MaxRestartDelay time.Duration
	// StopTimeout is how long the node may take to stop its servers and exit.
	StopTimeout time.Duration

	mu      sync.Mutex
	state   State
	paused  bool // uninstalling
	running *running
	exitMsg string // why the node is not running, for the status page
	// installing is when the service started an update's installer.
	installing time.Time
}

// running is the current node process.
type running struct {
	p      Process
	exited chan struct{}
}

func (s *Service) defaults() {
	if s.Logf == nil {
		s.Logf = func(string, ...any) {}
	}
	if s.PollInterval == 0 {
		s.PollInterval = 5 * time.Second
	}
	if s.RestartDelay == 0 {
		s.RestartDelay = 5 * time.Second
	}
	if s.MaxRestartDelay == 0 {
		s.MaxRestartDelay = 2 * time.Minute
	}
	if s.StopTimeout == 0 {
		s.StopTimeout = 100 * time.Second
	}
	if s.Updates != nil && s.Updates.GiveUp == 0 {
		s.Updates.GiveUp = 10 * time.Minute
	}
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
	s.state.UpdatedAt = time.Now().UTC()
	st := s.state
	s.mu.Unlock()
	s.writeFiles(st)
}

// writeFiles publishes service-status.json and pairing.txt (just the pairing code, for
// scripts and the installer).
func (s *Service) writeFiles(st State) {
	if b, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = writeStatusFile(s.Paths.Status(), append(b, '\n'), 0o644)
	}
	code := ""
	if st.Node != nil && st.Node.Phase == "pairing" {
		code = st.Node.PairingCode
	}
	if code == "" {
		_ = os.Remove(s.Paths.Pairing())
	} else {
		_ = writeStatusFile(s.Paths.Pairing(), []byte(code+"\r\n"), 0o644)
	}
}

func (s *Service) isPaused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

func (s *Service) current() *running {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// Run starts the node and keeps it running until ctx ends, then stops it. Failures are
// shown in the state and retried; Run only returns when ctx ends.
func (s *Service) Run(ctx context.Context) {
	s.defaults()
	s.update(func(st *State) { st.Phase, st.Message = PhaseStarting, "" })
	for {
		err := s.prepare()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			break
		}
		s.Logf("preparing the node failed: %v (retrying in %s)", err, s.MaxRestartDelay)
		s.update(func(st *State) { st.Phase, st.Message = PhaseError, err.Error() })
		sleepCtx(ctx, s.MaxRestartDelay)
	}
	s.finishUpdate()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.supervise(ctx)
	}()
	go func() {
		defer wg.Done()
		s.keepAgents(ctx)
	}()
	s.update(func(st *State) { st.Phase, st.Message = PhaseRunning, "" })

	t := time.NewTicker(s.PollInterval)
	defer t.Stop()
	for {
		if !s.isPaused() {
			s.poll(ctx)
			s.checkUpdate()
		}
		select {
		case <-ctx.Done():
			s.update(func(st *State) { st.Phase, st.Message = PhaseStopping, "" })
			wg.Wait() // the supervisor stops the node
			return
		case <-t.C:
		}
	}
}

func (s *Service) prepare() error {
	for _, d := range []string{s.Paths.Data, s.Paths.Logs()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if !fileExists(s.Node.Exe) {
		return fmt.Errorf("%s is missing; run the installer again", s.Node.Exe)
	}
	// A self-hosted node that is not paired yet pairs with the Panel the installer
	// was given; a paired node keeps its Panel.
	if s.Config.Edition == "selfhosted" && s.Config.PanelURL != "" && !fileExists(s.Paths.NodeConfig()) {
		if err := writeFileAtomic(s.Paths.PanelURL(), []byte(strings.TrimRight(s.Config.PanelURL, "/")+"\n"), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// keepAgents installs missing relay agents and runs Upkeep, trying again every hour
// while either fails: the node runs without the agents, in Direct mode, and only
// Bedrock servers need what Upkeep installs.
func (s *Service) keepAgents(ctx context.Context) {
	if len(s.Agents) == 0 && s.Upkeep == nil {
		return
	}
	for ctx.Err() == nil {
		var errs []error
		if len(s.Agents) > 0 {
			if err := FetchAgents(ctx, nil, s.AgentsDir, s.Agents, s.Logf); err != nil {
				errs = append(errs, fmt.Errorf("installing the relay agents: %w", err))
			}
		}
		if s.Upkeep != nil {
			errs = append(errs, s.Upkeep(ctx))
		}
		err := errors.Join(errs...)
		if err == nil || ctx.Err() != nil {
			return
		}
		s.Logf("%v (trying again in an hour)", err)
		sleepCtx(ctx, time.Hour)
	}
}

// supervise starts the node and starts it again whenever it exits, until ctx ends;
// then it stops the node.
func (s *Service) supervise(ctx context.Context) {
	delay := s.RestartDelay
	for ctx.Err() == nil {
		if s.isPaused() {
			sleepCtx(ctx, time.Second)
			continue
		}
		started := time.Now()
		r, err := s.start()
		if err != nil {
			s.Logf("starting the node failed: %v", err)
			s.setExit("The node could not be started: " + err.Error())
		} else {
			s.Logf("the node is running (process %s)", pidOf(r.p))
			select {
			case <-r.exited:
			case <-ctx.Done():
				s.stopNode()
				return
			}
			if s.isPaused() {
				continue
			}
		}
		if time.Since(started) > 10*time.Minute {
			delay = s.RestartDelay
		}
		s.Logf("starting the node again in %s", delay)
		sleepCtx(ctx, delay)
		delay = min(delay*2, s.MaxRestartDelay)
	}
}

func (s *Service) start() (*running, error) {
	out, err := newCappedWriter(s.Paths.NodeConsole(), 4<<20)
	if err != nil {
		return nil, err
	}
	p, err := s.Node.Launch(s.Node.Spec(out))
	if err != nil {
		_ = out.Close()
		return nil, err
	}
	r := &running{p: p, exited: make(chan struct{})}
	s.mu.Lock()
	s.running, s.exitMsg = r, ""
	s.mu.Unlock()
	go func() {
		err := p.Wait()
		_ = out.Close()
		msg := "The node stopped"
		if err != nil {
			msg += " (" + err.Error() + ")"
		}
		s.mu.Lock()
		paused := s.paused
		if s.running == r {
			s.running = nil
		}
		s.mu.Unlock()
		if !paused {
			s.Logf("%s", strings.ToLower(msg[:1])+msg[1:])
			s.setExit(msg + "; it is started again shortly. See the logs for why.")
		}
		close(r.exited)
	}()
	return r, nil
}

func (s *Service) setExit(msg string) {
	s.mu.Lock()
	s.exitMsg = msg
	s.mu.Unlock()
}

// stopNode asks the node to stop and waits for it; if it takes longer than
// StopTimeout it is killed.
func (s *Service) stopNode() {
	r := s.current()
	if r == nil {
		return
	}
	s.Logf("stopping the node")
	r.p.Stop()
	t := time.NewTimer(s.StopTimeout)
	defer t.Stop()
	select {
	case <-r.exited:
		s.Logf("the node stopped")
		return
	case <-t.C:
	}
	s.Logf("the node did not stop within %s; ending it", s.StopTimeout)
	r.p.Kill()
	select {
	case <-r.exited:
	case <-time.After(15 * time.Second):
		s.Logf("the node did not end")
	}
}

func (s *Service) poll(ctx context.Context) {
	s.mu.Lock()
	up, exitMsg := s.running != nil, s.exitMsg
	s.mu.Unlock()
	if !up {
		// The node's status files would still show its last state.
		s.update(func(st *State) {
			st.Node = nil
			st.Message = exitMsg
			if st.Message == "" {
				st.Message = "Starting the node"
			}
		})
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	node, err := s.Node.Status(pctx)
	if ctx.Err() != nil {
		return
	}
	s.update(func(st *State) {
		st.Message = ""
		if err != nil {
			st.Message = "The node's status could not be read: " + err.Error()
			return // keep the last status
		}
		st.Node = node
	})
}

// Stop marks the service as stopping (Run stops the node when its context ends).
func (s *Service) Stop() {
	s.update(func(st *State) { st.Phase, st.Message, st.Node = PhaseStopping, "", nil })
}

// Uninstall stops the node, unpairs it (the Panel removes it) and removes the firewall
// rules it made. Deleting data (purge) is left to the uninstaller, which runs after
// the service is gone.
func (s *Service) Uninstall(ctx context.Context) error {
	s.defaults()
	s.mu.Lock()
	s.paused = true
	s.mu.Unlock()
	s.update(func(st *State) { st.Phase, st.Message, st.Node = PhaseStopping, "Uninstalling", nil })
	s.stopNode()
	var errs []error
	if err := s.Net.RemoveAll(ctx); err != nil {
		errs = append(errs, err)
	}
	if fileExists(s.Paths.NodeConfig()) {
		if err := s.Node.Reset(ctx); err != nil {
			s.Logf("unpairing: %v", err)
			errs = append(errs, errors.New("could not remove the node from the Panel; remove it there by hand"))
		}
	}
	return errors.Join(errs...)
}

func pidOf(p Process) string {
	if e, ok := p.(*execProcess); ok && e.cmd.Process != nil {
		return fmt.Sprint(e.cmd.Process.Pid)
	}
	return "started"
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
