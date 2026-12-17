package winnode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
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

// LaunchSpec is the node process the service starts.
type LaunchSpec struct {
	Exe  string
	Args []string
	Env  []string // added to the service's environment
	// Output receives what the process prints.
	Output io.Writer
}

// Process is a running node.
type Process interface {
	// Wait returns when the process has exited.
	Wait() error
	// Stop asks the node to shut down: it stops its game servers and exits.
	Stop()
	// Kill ends the process (and on Windows everything it started).
	Kill()
}

// Launcher starts a node process.
type Launcher func(spec LaunchSpec) (Process, error)

// Node runs vamanager2-node.exe.
type Node struct {
	Cmd    Commander
	Exe    string
	Config string // config.yml
	Launch Launcher
	// UpdateDir is where the node leaves updates from the Panel for the service; empty
	// turns updates off.
	UpdateDir string
}

// Spec is how the service starts the node: it stops when its standard input closes,
// as Windows has no SIGTERM to send a child process.
func (n *Node) Spec(output io.Writer) LaunchSpec {
	env := []string{"VAM2_STOP_ON_STDIN_EOF=1"}
	if n.UpdateDir != "" {
		env = append(env, "VAM2_UPDATE_DIR="+n.UpdateDir)
	}
	return LaunchSpec{
		Exe:    n.Exe,
		Args:   []string{"--config", n.Config},
		Env:    env,
		Output: output,
	}
}

// Status runs `vamanager2-node status --json`, which reads the node's status files (it
// works whether or not the node is running).
func (n *Node) Status(ctx context.Context) (*NodeStatus, error) {
	out, err := n.Cmd.Run(ctx, n.Exe, "--config", n.Config, "status", "--json")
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

// Reset unpairs the node: the Panel removes it, the node forgets its pairing.
func (n *Node) Reset(ctx context.Context) error {
	_, err := n.Cmd.Run(ctx, n.Exe, "--config", n.Config, "reset", "--yes")
	return err
}

// --- processes ----------------------------------------------------------------------------

// execProcess is a node started with os/exec.
type execProcess struct {
	cmd   *exec.Cmd
	stdin io.Closer
	once  sync.Once
	// onExit releases what the platform attached to the process (the Windows job).
	onExit func()
}

// StartProcess starts the node with a pipe as its standard input.
func StartProcess(spec LaunchSpec) (Process, error) {
	cmd := exec.Command(spec.Exe, spec.Args...)
	cmd.Env = append(os.Environ(), spec.Env...)
	cmd.Stdout, cmd.Stderr = spec.Output, spec.Output
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &execProcess{cmd: cmd, stdin: stdin}
	p.onExit = attachProcess(cmd)
	return p, nil
}

func (p *execProcess) Wait() error {
	err := p.cmd.Wait()
	if p.onExit != nil {
		p.onExit()
	}
	return err
}

func (p *execProcess) Stop() { p.once.Do(func() { _ = p.stdin.Close() }) }

func (p *execProcess) Kill() { killProcess(p.cmd) }

// cappedWriter writes to a file until it holds max bytes; the rest is dropped (the
// node keeps its own log; this only needs to catch what it prints when it crashes).
type cappedWriter struct {
	mu   sync.Mutex
	f    *os.File
	left int64
}

func newCappedWriter(path string, max int64) (*cappedWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	return &cappedWriter{f: f, left: max}, nil
}

func (w *cappedWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.left > 0 {
		n := int64(len(b))
		if n > w.left {
			n = w.left
		}
		_, _ = w.f.Write(b[:n])
		w.left -= n
		if w.left == 0 {
			_, _ = w.f.WriteString("\r\n[output cut off here; the node log has everything]\r\n")
		}
	}
	return len(b), nil
}

func (w *cappedWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Close()
}
