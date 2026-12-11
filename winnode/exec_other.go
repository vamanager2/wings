//go:build !windows

package winnode

import "os/exec"

func hideWindow(*exec.Cmd) {}

func attachProcess(*exec.Cmd) func() { return nil }

func killProcess(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
