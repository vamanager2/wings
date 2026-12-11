package native

import (
	"io"
	"time"
)

// ProcessSpec describes a server process to start.
type ProcessSpec struct {
	// ServerID is the server's UUID. The Windows host runs every server under
	// its own local account derived from it.
	ServerID string
	Path     string
	Args     []string
	// Dir is the server directory, the working directory of the process.
	Dir string
	// Home is a per-server directory outside the server files for the
	// process's home, application data and temporary files.
	Home string
	// Env holds the server's variables (KEY=value); the host adds what the
	// operating system needs.
	Env []string
	// MemoryLimit is the most memory the process tree may commit, in bytes;
	// 0 means unlimited.
	MemoryLimit int64
	// CPULimit is a percentage of one CPU core (200 is two cores); 0 means
	// unlimited.
	CPULimit int64
}

// Usage is a snapshot of a process tree's resource use.
type Usage struct {
	Memory  uint64
	CPUTime time.Duration
}

// Process is a running server process tree.
type Process interface {
	// Stdin is the process's standard input.
	Stdin() io.WriteCloser
	// Output is standard output and standard error together.
	Output() io.Reader
	// Wait blocks until the process exits and returns its exit code and
	// whether it was stopped for exceeding its memory limit.
	Wait() (exitCode int, oomKilled bool, err error)
	// Kill ends the process and everything it started.
	Kill() error
	Usage() (Usage, error)
	// SetLimits changes the memory and CPU limits of the running process.
	SetLimits(memory, cpu int64) error
}

// Host starts server processes with resource limits and isolation.
type Host interface {
	Start(spec ProcessSpec) (Process, error)
	// Remove deletes what the host created for a server (its account, home).
	Remove(serverID, home string) error
}
