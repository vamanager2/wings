//go:build !windows

package winnode

import "os/exec"

func hideWindow(*exec.Cmd) {}
