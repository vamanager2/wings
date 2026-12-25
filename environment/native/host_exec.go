//go:build !windows

package native

import (
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ExecHost runs processes without isolation or limits. Native environments
// are only used on Windows; this host exists so the environment can be tested
// on Linux.
type ExecHost struct{}

func (ExecHost) Remove(string, string) error { return nil }

func (ExecHost) Start(spec ProcessSpec) (Process, error) {
	cmd := exec.Command(spec.Path, spec.Args...) //nolint:gosec // the program is resolved by ResolveProgram
	cmd.Dir = spec.Dir
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + spec.Home, "TMPDIR=" + spec.Home}, spec.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	_ = w.Close()
	return &execProcess{cmd: cmd, stdin: stdin, out: r}, nil
}

type execProcess struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *os.File
}

func (p *execProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *execProcess) Output() io.Reader     { return p.out }

func (p *execProcess) Wait() (int, bool, error) {
	err := p.cmd.Wait()
	if err != nil {
		if _, ok := err.(*exec.ExitError); ok {
			err = nil
		}
	}
	return p.cmd.ProcessState.ExitCode(), false, err
}

// Kill ends the process group.
func (p *execProcess) Kill() error {
	return syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
}

// Usage reads the process's resident memory and CPU time from /proc.
func (p *execProcess) Usage() (Usage, error) { return procUsage(p.cmd.Process.Pid) }

func procPath(pid int, name string) string { return "/proc/" + strconv.Itoa(pid) + "/" + name }

func procUsage(pid int) (Usage, error) {
	b, err := os.ReadFile(procPath(pid, "stat"))
	if err != nil {
		return Usage{}, err
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+2:])
	if len(f) < 22 {
		return Usage{}, io.ErrUnexpectedEOF
	}
	utime, _ := strconv.ParseInt(f[11], 10, 64)
	stime, _ := strconv.ParseInt(f[12], 10, 64)
	rss, _ := strconv.ParseInt(f[21], 10, 64)
	const ticks = 100 // USER_HZ
	return Usage{
		Memory:  uint64(rss) * uint64(os.Getpagesize()), //nolint:gosec // positive
		CPUTime: time.Duration(utime+stime) * time.Second / ticks,
	}, nil
}

func (p *execProcess) SetLimits(int64, int64) error { return nil }
