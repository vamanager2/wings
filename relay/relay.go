// Package relay gives game servers on this node a public address without port
// forwarding. The node runs and supervises the relay agent of the chosen provider:
//
//   - playit:   the official playit agent (playitd), linked to a playit account with the
//     official claim flow. Tunnels are created by the user in playit (the Panel shows
//     exactly which), because playit has no documented API for creating them.
//   - pangolin: the Pangolin site connector (`pangolin up site`, outbound WireGuard). The
//     Panel creates the TCP/UDP resources through Pangolin's API; the API key never
//     leaves the Panel.
//   - direct:   classic port forwarding; no agent.
//
// Credentials are stored encrypted in relay.json next to the node configuration.
package relay

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

const (
	ProviderDirect   = "direct"
	ProviderPlayit   = "playit"
	ProviderPangolin = "pangolin"
)

// Agent states reported to the Panel.
const (
	StateOK            = "ok"             // agent running
	StateStarting      = "starting"       // agent (re)starting
	StateDown          = "down"           // agent keeps crashing
	StateNotLinked     = "not_linked"     // playit: no account linked yet
	StateNotConfigured = "not_configured" // pangolin: no site credentials yet
	StateMissingAgent  = "missing_agent"  // the agent binary is not installed
)

// ErrInvalid wraps configuration errors caused by the request.
var ErrInvalid = errors.New("relay: invalid configuration")

var ErrUnknownProvider = fmt.Errorf("%w: unknown provider", ErrInvalid)

// Options configures a Manager.
type Options struct {
	// Dir holds relay.json (the node configuration directory).
	Dir string
	// RunDir is a root-only directory on tmpfs for files the agents read at start
	// (the decrypted playit secret). Removed when the agent stops.
	RunDir   string
	Identity ed25519.PrivateKey
	// Agent binaries; looked up in PATH when not absolute.
	PlayitCLI string
	Playitd   string
	Pangolin  string
	AgentName string
	Logf      func(string, ...any)
}

type stored struct {
	Provider string `json:"provider"`
	Playit   struct {
		Secret string `json:"secret,omitempty"` // sealed
	} `json:"playit"`
	Pangolin struct {
		Endpoint string `json:"endpoint,omitempty"`
		SiteID   string `json:"site_id,omitempty"`
		Secret   string `json:"secret,omitempty"` // sealed
	} `json:"pangolin"`
}

// PangolinCredentials are pushed by the Panel after it created the node's site.
type PangolinCredentials struct {
	Endpoint string `json:"endpoint"`
	SiteID   string `json:"site_id"`
	Secret   string `json:"secret"`
}

// Status is what the Panel shows next to the node.
type Status struct {
	Provider string        `json:"provider"`
	State    string        `json:"state"`
	Error    string        `json:"error,omitempty"`
	Agent    *ProcessState `json:"agent,omitempty"`
	Playit   *PlayitStatus `json:"playit,omitempty"`
	Pangolin *struct {
		Configured bool   `json:"configured"`
		Endpoint   string `json:"endpoint,omitempty"`
		SiteID     string `json:"site_id,omitempty"`
	} `json:"pangolin,omitempty"`
}

type Manager struct {
	opts   Options
	sealer *sealer

	mu    sync.Mutex
	st    stored
	ctx   context.Context
	sup   *Supervisor
	agent string // provider whose agent sup runs
	claim *playitClaim
}

func NewManager(opts Options) (*Manager, error) {
	s, err := newSealer(opts.Identity)
	if err != nil {
		return nil, err
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	m := &Manager{opts: opts, sealer: s, ctx: context.Background()}
	m.st.Provider = ProviderDirect
	b, err := os.ReadFile(m.path())
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &m.st); err != nil {
			return nil, fmt.Errorf("relay: %s: %w", m.path(), err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	return m, nil
}

func (m *Manager) path() string { return filepath.Join(m.opts.Dir, "relay.json") }

func (m *Manager) save() error {
	b, err := json.MarshalIndent(m.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path())
}

// Start launches the agent of the stored provider (after a reboot, tunnels come back
// because the agent reconnects with its stored credentials).
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ctx = ctx
	m.applyLocked()
}

// Stop stops the agent and any pending playit link.
func (m *Manager) Stop() {
	m.mu.Lock()
	sup := m.sup
	m.sup, m.agent = nil, ""
	if m.claim != nil {
		m.claim.cancel()
	}
	m.mu.Unlock()
	if sup != nil {
		sup.Stop()
	}
}

// applyLocked makes the running agent match the stored configuration.
func (m *Manager) applyLocked() {
	proc, ok := m.processLocked()
	if m.sup != nil {
		old := m.sup
		m.sup, m.agent = nil, ""
		old.Stop()
	}
	if !ok {
		return
	}
	m.sup = NewSupervisor(proc, m.opts.Logf)
	m.agent = m.st.Provider
	m.sup.Start(m.ctx)
}

// processLocked returns the agent for the stored provider, if it can run.
func (m *Manager) processLocked() (Process, bool) {
	switch m.st.Provider {
	case ProviderPlayit:
		secret, err := m.sealer.open(m.st.Playit.Secret)
		if err != nil || secret == "" {
			return Process{}, false
		}
		bin, err := exec.LookPath(m.opts.Playitd)
		if err != nil {
			return Process{}, false
		}
		secretFile := filepath.Join(m.opts.RunDir, "playit.secret")
		return Process{
			Name: "playit",
			Path: bin,
			Args: []string{"--secret-path", secretFile, "--socket-path", filepath.Join(m.opts.RunDir, "playitd.sock")},
			Env:  agentEnv(),
			Prepare: func() error {
				if err := os.MkdirAll(m.opts.RunDir, 0o700); err != nil {
					return err
				}
				return os.WriteFile(secretFile, []byte(secret), 0o600)
			},
			Cleanup: func() { _ = os.Remove(secretFile) },
		}, true
	case ProviderPangolin:
		p := m.st.Pangolin
		secret, err := m.sealer.open(p.Secret)
		if err != nil || secret == "" || p.SiteID == "" || p.Endpoint == "" {
			return Process{}, false
		}
		bin, err := exec.LookPath(m.opts.Pangolin)
		if err != nil {
			return Process{}, false
		}
		// Credentials go through the environment, never the command line (visible in ps).
		return Process{
			Name: "pangolin",
			Path: bin,
			Args: []string{"up", "site"},
			Env:  append(agentEnv(), "PANGOLIN_ENDPOINT="+p.Endpoint, "SITE_ID="+p.SiteID, "SITE_SECRET="+secret),
		}, true
	}
	return Process{}, false
}

func agentEnv() []string {
	env := []string{"PATH=" + os.Getenv("PATH")}
	if h := os.Getenv("HOME"); h != "" {
		env = append(env, "HOME="+h)
	}
	return env
}

// Configure switches the provider. Pangolin credentials may be given with it (or
// later, alone, by the Panel re-pushing them after the node lost its state).
func (m *Manager) Configure(provider string, pangolin *PangolinCredentials) error {
	switch provider {
	case ProviderDirect, ProviderPlayit, ProviderPangolin:
	default:
		return ErrUnknownProvider
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if pangolin != nil {
		if err := validateEndpoint(pangolin.Endpoint); err != nil {
			return err
		}
		if pangolin.SiteID == "" || pangolin.Secret == "" {
			return fmt.Errorf("%w: pangolin site id and secret are required", ErrInvalid)
		}
		sealed, err := m.sealer.seal(pangolin.Secret)
		if err != nil {
			return err
		}
		m.st.Pangolin.Endpoint, m.st.Pangolin.SiteID, m.st.Pangolin.Secret = pangolin.Endpoint, pangolin.SiteID, sealed
	}
	changed := m.st.Provider != provider || pangolin != nil
	m.st.Provider = provider
	if err := m.save(); err != nil {
		return err
	}
	if changed || m.sup == nil {
		m.applyLocked()
	}
	return nil
}

func validateEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%w: the pangolin endpoint must be an http(s) URL", ErrInvalid)
	}
	return nil
}

// Status reports the provider and whether its agent runs.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Status{Provider: m.st.Provider, State: StateOK}
	if m.sup != nil {
		ps := m.sup.State()
		st.Agent = &ps
		switch {
		case ps.Running && time.Since(ps.Since) >= 3*time.Second:
			st.State = StateOK
		case ps.Restarts >= 3 && !ps.Running:
			st.State, st.Error = StateDown, ps.LastError
		default:
			st.State = StateStarting
		}
	}
	switch m.st.Provider {
	case ProviderPlayit:
		linked := m.st.Playit.Secret != ""
		st.Playit = m.claimStatusLocked(linked)
		if !linked {
			st.State = StateNotLinked
		} else if _, err := exec.LookPath(m.opts.Playitd); err != nil {
			st.State, st.Error = StateMissingAgent, "the playit agent (playitd) is not installed"
		} else if _, err := m.sealer.open(m.st.Playit.Secret); err != nil {
			st.State, st.Error = StateNotLinked, err.Error()
		}
	case ProviderPangolin:
		p := m.st.Pangolin
		configured := p.Secret != "" && p.SiteID != ""
		st.Pangolin = &struct {
			Configured bool   `json:"configured"`
			Endpoint   string `json:"endpoint,omitempty"`
			SiteID     string `json:"site_id,omitempty"`
		}{configured, p.Endpoint, p.SiteID}
		if !configured {
			st.State = StateNotConfigured
		} else if _, err := exec.LookPath(m.opts.Pangolin); err != nil {
			st.State, st.Error = StateMissingAgent, "the Pangolin connector (pangolin) is not installed"
		}
	}
	return st
}
