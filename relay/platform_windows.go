package relay

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// playitSocket is the named pipe playitd listens on for its CLI.
func playitSocket(string) string { return `\\.\pipe\vamanager2-playitd` }

// agentEnv is the environment the agents run with: not the node's own, only
// what Windows programs need to find their system and profile folders.
func agentEnv() []string {
	var env []string
	for _, k := range []string{"PATH", "SystemRoot", "SystemDrive", "windir", "ProgramData", "ProgramFiles",
		"USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP", "COMPUTERNAME"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// prepareCmd hides the agent's console window. Windows has no SIGTERM for
// another process, so the agent is ended when the relay stops it.
func prepareCmd(cmd *exec.Cmd) {
	hideWindow(cmd)
	cmd.Cancel = func() error { return cmd.Process.Kill() }
}

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}
