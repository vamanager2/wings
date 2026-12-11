//go:build windows

package config

import (
	"os"
	"path/filepath"
	"strings"
)

// windowsBase is %ProgramData%\VAManager2, where a Windows node keeps
// everything: configuration, server files, backups and logs.
func windowsBase() string {
	pd := os.Getenv("ProgramData")
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, "VAManager2")
}

func defaultLocation() string { return filepath.Join(windowsBase(), "config.yml") }

// applyPlatformDefaults replaces the Linux defaults from the struct tags with
// Windows paths and turns off what only applies to Docker containers.
func applyPlatformDefaults(c *Configuration) {
	b := windowsBase()
	c.System.RootDirectory = filepath.Join(b, "data")
	c.System.LogDirectory = filepath.Join(b, "logs")
	c.System.Data = filepath.Join(b, "volumes")
	c.System.ArchiveDirectory = filepath.Join(b, "archives")
	c.System.BackupDirectory = filepath.Join(b, "backups")
	c.System.TmpDirectory = filepath.Join(b, "tmp")
	c.System.Passwd.Enable = false
	c.System.Passwd.Directory = filepath.Join(b, "run", "etc")
	c.System.MachineID.Enable = false
	c.System.MachineID.Directory = filepath.Join(b, "run", "machine-id")

	// The relay agents are installed with the node, in its program folder.
	agents := filepath.Join(programDirectory(), "agents")
	c.Relay.PlayitCLI = filepath.Join(agents, "playit.exe")
	c.Relay.Playitd = filepath.Join(agents, "playitd.exe")
	c.Relay.Pangolin = filepath.Join(agents, "pangolin.exe")
}

// programDirectory is the folder the node's executable is installed in.
func programDirectory() string {
	exe, err := os.Executable()
	if err != nil {
		return filepath.Join(os.Getenv("ProgramFiles"), "VAManager2 Node")
	}
	return filepath.Dir(exe)
}

// DefaultRootDirectory is where the node keeps its data before a
// configuration file exists.
func DefaultRootDirectory() string { return filepath.Join(windowsBase(), "data") }

// RunDirectory holds runtime state (relay status and the like).
func RunDirectory() string { return filepath.Join(windowsBase(), "run") }

// NativeProcesses reports whether servers run as plain processes (the native
// Windows node) instead of in Docker containers.
func NativeProcesses() bool { return true }

// BaseDirectory is %ProgramData%\VAManager2.
func BaseDirectory() string { return windowsBase() }

// normalizePlatformPaths replaces Linux paths in a configuration file (one written
// by the Panel with its Linux defaults, or brought over from a node that ran in WSL)
// with this node's Windows paths, and turns off the container-only options again.
func normalizePlatformPaths(c *Configuration) {
	var d Configuration
	applyPlatformDefaults(&d)
	for _, f := range []struct{ v, def *string }{
		{&c.System.RootDirectory, &d.System.RootDirectory},
		{&c.System.LogDirectory, &d.System.LogDirectory},
		{&c.System.Data, &d.System.Data},
		{&c.System.ArchiveDirectory, &d.System.ArchiveDirectory},
		{&c.System.BackupDirectory, &d.System.BackupDirectory},
		{&c.System.TmpDirectory, &d.System.TmpDirectory},
		{&c.System.Passwd.Directory, &d.System.Passwd.Directory},
		{&c.System.MachineID.Directory, &d.System.MachineID.Directory},
		{&c.Relay.PlayitCLI, &d.Relay.PlayitCLI},
		{&c.Relay.Playitd, &d.Relay.Playitd},
		{&c.Relay.Pangolin, &d.Relay.Pangolin},
	} {
		if *f.v == "" || strings.HasPrefix(*f.v, "/") {
			*f.v = *f.def
		}
	}
	c.System.Passwd.Enable = false
	c.System.MachineID.Enable = false
}
