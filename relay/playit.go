package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Linking a playit account uses the official CLI's claim flow:
//
//	playit claim generate              -> claim code
//	playit claim url <code>            -> https://playit.gg/claim/<code>, opened by the user
//	playit claim exchange <code> --wait N  -> prints the agent secret once approved

// ClaimTimeout is how long a claim link stays valid.
var ClaimTimeout = 15 * time.Minute

const (
	ClaimWaiting = "waiting"
	ClaimLinked  = "linked"
	ClaimFailed  = "failed"
)

var (
	claimCodeRe = regexp.MustCompile(`^[0-9a-f]{6,64}$`)
	secretRe    = regexp.MustCompile(`^[A-Za-z0-9_\-]{16,256}$`)
)

type PlayitStatus struct {
	Linked     bool   `json:"linked"`
	Claim      string `json:"claim,omitempty"` // waiting | linked | failed
	ClaimURL   string `json:"claim_url,omitempty"`
	ClaimError string `json:"claim_error,omitempty"`
}

type playitClaim struct {
	url     string
	state   string
	err     string
	expires time.Time
	cancel  context.CancelFunc
}

func (m *Manager) claimStatusLocked(linked bool) *PlayitStatus {
	ps := &PlayitStatus{Linked: linked}
	if c := m.claim; c != nil {
		ps.Claim, ps.ClaimError = c.state, c.err
		if c.state == ClaimWaiting {
			ps.ClaimURL = c.url
		}
	}
	return ps
}

// LinkPlayit starts (or continues) linking a playit account and returns the URL the
// user opens to approve this node. When approved, the secret is stored encrypted and
// the agent starts if playit is the chosen provider.
func (m *Manager) LinkPlayit() (string, error) {
	m.mu.Lock()
	if c := m.claim; c != nil && c.state == ClaimWaiting && time.Now().Before(c.expires) {
		m.mu.Unlock()
		return c.url, nil
	}
	ctx := m.ctx
	m.mu.Unlock()

	cli, err := exec.LookPath(m.opts.PlayitCLI)
	if err != nil {
		return "", errors.New("the playit program is not installed on this node")
	}
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	code, err := lastLine(runCtx, cli, "claim", "generate")
	if err != nil {
		return "", fmt.Errorf("playit claim generate: %w", err)
	}
	if !claimCodeRe.MatchString(code) {
		return "", fmt.Errorf("playit claim generate returned an unexpected code")
	}
	name := m.opts.AgentName
	if name == "" {
		name = "vamanager2-node"
	}
	u, err := lastLine(runCtx, cli, "claim", "url", code, "--name", name, "--type", "self-managed")
	if err != nil {
		return "", fmt.Errorf("playit claim url: %w", err)
	}
	if !strings.HasPrefix(u, "https://playit.gg/") {
		return "", fmt.Errorf("playit claim url returned an unexpected link")
	}

	claimCtx, claimCancel := context.WithTimeout(ctx, ClaimTimeout+time.Minute)
	c := &playitClaim{url: u, state: ClaimWaiting, expires: time.Now().Add(ClaimTimeout), cancel: claimCancel}
	m.mu.Lock()
	if old := m.claim; old != nil {
		old.cancel()
	}
	m.claim = c
	m.mu.Unlock()

	go m.exchange(claimCtx, cli, code, c)
	return u, nil
}

func (m *Manager) exchange(ctx context.Context, cli, code string, c *playitClaim) {
	defer c.cancel()
	secret, err := lastLine(ctx, cli, "claim", "exchange", code, "--wait", fmt.Sprint(int(ClaimTimeout.Seconds())))
	if err == nil && !secretRe.MatchString(secret) {
		err = errors.New("playit returned an unexpected secret")
	}
	var sealed string
	if err == nil {
		sealed, err = m.sealer.seal(secret)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claim != c {
		return // replaced by a newer link
	}
	if err != nil {
		c.state, c.err = ClaimFailed, "The playit link was not approved in time or was rejected."
		m.opts.Logf("relay: linking playit failed: %v", err)
		return
	}
	m.st.Playit.Secret = sealed
	if err := m.save(); err != nil {
		c.state, c.err = ClaimFailed, err.Error()
		return
	}
	c.state = ClaimLinked
	m.opts.Logf("relay: playit account linked")
	if m.st.Provider == ProviderPlayit {
		m.applyLocked()
	}
}

// UnlinkPlayit forgets the playit secret (the agent stops). The agent still shows in
// the playit account until it is deleted there.
func (m *Manager) UnlinkPlayit() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claim != nil {
		m.claim.cancel()
		m.claim = nil
	}
	m.st.Playit.Secret = ""
	if err := m.save(); err != nil {
		return err
	}
	if m.agent == ProviderPlayit {
		m.applyLocked()
	}
	return nil
}

// lastLine runs a command and returns the last non-empty line of its output.
func lastLine(ctx context.Context, bin string, args ...string) (string, error) {
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = agentEnv()
	hideWindow(cmd)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errOut.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, lastOf(msg))
		}
		return "", err
	}
	line := lastOf(out.String())
	if line == "" {
		return "", errors.New("no output")
	}
	return line, nil
}

func lastOf(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}
