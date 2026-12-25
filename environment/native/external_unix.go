//go:build !windows

package native

import (
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// externalProcess is a server started outside the node. Like ExecHost, it exists so
// the environment can be tested on Linux.
type externalProcess struct {
	pid     int
	started time.Time
}

func openExternal(pid int, _ time.Time) (ExternalProcess, error) {
	b, err := os.ReadFile(procPath(pid, "stat"))
	if err != nil {
		return nil, err
	}
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+2:]))
	var si syscall.Sysinfo_t
	if err := syscall.Sysinfo(&si); err != nil {
		return nil, err
	}
	ticks, _ := strconv.ParseInt(f[19], 10, 64) // since boot, 100 a second
	boot := time.Now().Add(-time.Duration(si.Uptime) * time.Second)
	return &externalProcess{pid: pid, started: boot.Add(time.Duration(ticks) * 10 * time.Millisecond)}, nil
}

func (p *externalProcess) Started() time.Time    { return p.started }
func (p *externalProcess) Stdin() io.WriteCloser { return nil }
func (p *externalProcess) Output() io.Reader     { return nil }
func (p *externalProcess) EndLauncher()          {}

func (p *externalProcess) Wait() (int, bool, error) {
	for syscall.Kill(p.pid, 0) == nil {
		time.Sleep(20 * time.Millisecond)
	}
	return 0, false, nil
}

func (p *externalProcess) Kill() error                  { return syscall.Kill(p.pid, syscall.SIGKILL) }
func (p *externalProcess) Usage() (Usage, error)        { return procUsage(p.pid) }
func (p *externalProcess) SetLimits(int64, int64) error { return nil }
