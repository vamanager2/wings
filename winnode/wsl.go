package winnode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// WSL drives wsl.exe for one distro.
type WSL struct {
	Cmd    Commander
	Exe    string // wsl.exe
	Distro string
}

func (w *WSL) wsl(ctx context.Context, args ...string) ([]byte, error) {
	return w.Cmd.Run(ctx, w.Exe, args...)
}

// Exists reports whether the distro is registered (for the current Windows user).
func (w *WSL) Exists(ctx context.Context) (bool, error) {
	out, err := w.wsl(ctx, "--list", "--quiet")
	if err != nil {
		// No distro at all makes some wsl.exe versions exit non-zero.
		if strings.Contains(strings.ToLower(string(out)), "no installed distributions") {
			return false, nil
		}
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.EqualFold(strings.TrimSpace(line), w.Distro) {
			return true, nil
		}
	}
	return false, nil
}

func (w *WSL) Import(ctx context.Context, dir, rootfs string) error {
	_, err := w.wsl(ctx, "--import", w.Distro, dir, rootfs, "--version", "2")
	return err
}

func (w *WSL) Terminate(ctx context.Context) error {
	_, err := w.wsl(ctx, "--terminate", w.Distro)
	return err
}

// Shutdown stops the WSL VM (needed for .wslconfig changes to apply).
func (w *WSL) Shutdown(ctx context.Context) error {
	_, err := w.wsl(ctx, "--shutdown")
	return err
}

func (w *WSL) Unregister(ctx context.Context) error {
	_, err := w.wsl(ctx, "--unregister", w.Distro)
	return err
}

// Exec runs a program as root inside the distro (starting it if needed).
func (w *WSL) Exec(ctx context.Context, args ...string) ([]byte, error) {
	return w.wsl(ctx, append([]string{"-d", w.Distro, "-u", "root", "--exec"}, args...)...)
}

// Sh runs a shell script as root inside the distro; args are $1, $2, ...
func (w *WSL) Sh(ctx context.Context, script string, args ...string) ([]byte, error) {
	return w.Exec(ctx, append([]string{"/bin/sh", "-c", script, "sh"}, args...)...)
}

// HoldOpen runs a process in the distro until it ends or ctx does; while it runs WSL
// does not stop the idle distro.
func (w *WSL) HoldOpen(ctx context.Context) error {
	_, err := w.Exec(ctx, "/bin/sleep", "infinity")
	return err
}

// --- the node inside the distro ----------------------------------------------------------

const (
	nodeBin    = "/usr/local/bin/vamanager2-node"
	nodeConfig = "/etc/vamanager2/config.yml"
	nodeUnit   = "vamanager2-node"
)

// RelayBrief mirrors the node's relay summary.
type RelayBrief struct {
	Provider string `json:"provider"`
	State    string `json:"state"`
	Error    string `json:"error,omitempty"`
}

// NodeStatus is `vamanager2-node status --json`.
type NodeStatus struct {
	Phase         string      `json:"phase"`
	Edition       string      `json:"edition"`
	PanelURL      string      `json:"panel_url,omitempty"`
	PairingCode   string      `json:"pairing_code,omitempty"`
	CodeExpiresAt time.Time   `json:"code_expires_at,omitempty"`
	SetupCode     string      `json:"setup_code,omitempty"`
	SetupURL      string      `json:"setup_url,omitempty"`
	NodeUUID      string      `json:"node_uuid,omitempty"`
	Error         string      `json:"error,omitempty"`
	Relay         *RelayBrief `json:"relay,omitempty"`
}

func (w *WSL) NodeStatus(ctx context.Context) (*NodeStatus, error) {
	out, err := w.Exec(ctx, nodeBin, "--config", nodeConfig, "status", "--json")
	if err != nil {
		return nil, err
	}
	s := strings.TrimSpace(string(out))
	if i := strings.LastIndex(s, "\n{"); i >= 0 { // skip anything printed before the JSON
		s = s[i+1:]
	}
	var st NodeStatus
	if err := json.Unmarshal([]byte(s), &st); err != nil {
		return nil, fmt.Errorf("unexpected node status: %w", err)
	}
	return &st, nil
}

// WaitForSystemd waits until systemd in the distro has finished booting.
func (w *WSL) WaitForSystemd(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	// Exits non-zero for "degraded", which is fine for us.
	out, _ := w.Exec(ctx, "/usr/bin/systemctl", "is-system-running", "--wait")
	state := strings.TrimSpace(string(out))
	if ctx.Err() != nil {
		return state, errors.New("systemd in the WSL distro did not finish starting")
	}
	return state, nil
}

// syncScript copies the node files from the Windows install dir ($1) into the distro
// when they changed, and (re)starts the node if anything did.
const syncScript = `set -e
src="$(wslpath -u "$1")"
changed=""
put() { if ! cmp -s "$src/$1" "$2"; then install -D -m "$3" "$src/$1" "$2"; changed=1; fi; }
put vamanager2-node /usr/local/bin/vamanager2-node 0755
put vamanager2-fetch-agents.sh /usr/local/bin/vamanager2-fetch-agents 0755
put vamanager2-node.service /etc/systemd/system/vamanager2-node.service 0644
systemctl daemon-reload
systemctl enable vamanager2-node > /dev/null 2>&1
if [ -n "$changed" ]; then systemctl restart vamanager2-node; echo updated; else systemctl start vamanager2-node; echo unchanged; fi`

// SyncNode installs the node files from linuxDir (a Windows path) and starts the node.
// It reports whether anything was updated.
func (w *WSL) SyncNode(ctx context.Context, linuxDir string) (bool, error) {
	out, err := w.Sh(ctx, syncScript, linuxDir)
	if err != nil {
		return false, err
	}
	return strings.Contains(string(out), "updated"), nil
}

// SetPanelURL points an unpaired self-hosted node at a Panel (a paired one is left alone).
func (w *WSL) SetPanelURL(ctx context.Context, panelURL string) error {
	_, err := w.Sh(ctx, `test -f /etc/vamanager2/config.yml && exit 0
install -d -m 0700 /etc/vamanager2
printf '%s\n' "$1" > /etc/vamanager2/panel-url`, panelURL)
	return err
}

func (w *WSL) StopNode(ctx context.Context) error {
	_, err := w.Exec(ctx, "/usr/bin/systemctl", "stop", nodeUnit)
	return err
}

// ResetNode unpairs the node (the Panel removes it) and disables it.
func (w *WSL) ResetNode(ctx context.Context) error {
	_, err := w.Exec(ctx, nodeBin, "--config", nodeConfig, "reset", "--yes")
	_, _ = w.Exec(ctx, "/usr/bin/systemctl", "disable", "--now", nodeUnit)
	return err
}

// Address is the distro's IPv4 address (NAT networking).
func (w *WSL) Address(ctx context.Context) (string, error) {
	out, err := w.Exec(ctx, "/usr/bin/hostname", "-I")
	if err != nil {
		return "", err
	}
	for _, f := range strings.Fields(string(out)) {
		if strings.Count(f, ".") == 3 {
			return f, nil
		}
	}
	return "", errors.New("the WSL distro has no IPv4 address")
}

// PublishedPorts lists the host ports Docker publishes (the game servers' allocations).
func (w *WSL) PublishedPorts(ctx context.Context) ([]Port, error) {
	out, err := w.Exec(ctx, "/usr/bin/docker", "ps", "--format", "{{.Ports}}")
	if err != nil {
		return nil, err
	}
	return ParseDockerPorts(string(out)), nil
}

// NodeLogs returns the end of the node's journal.
func (w *WSL) NodeLogs(ctx context.Context, lines int) ([]byte, error) {
	return w.Exec(ctx, "/usr/bin/journalctl", "-u", nodeUnit, "-n", fmt.Sprint(lines), "--no-pager", "-o", "short-iso")
}
