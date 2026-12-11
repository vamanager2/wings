//go:build !windows

package relay

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func playitSocket(runDir string) string { return filepath.Join(runDir, "playitd.sock") }

// agentEnv is the environment the agents run with: not the node's own.
func agentEnv() []string {
	env := []string{"PATH=" + os.Getenv("PATH")}
	if h := os.Getenv("HOME"); h != "" {
		env = append(env, "HOME="+h)
	}
	return env
}

// prepareCmd makes a supervised agent stop with SIGTERM.
func prepareCmd(cmd *exec.Cmd) {
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
}

func hideWindow(*exec.Cmd) {}
