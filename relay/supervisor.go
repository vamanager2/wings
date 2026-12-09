package relay

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Process describes a relay agent the node keeps running.
type Process struct {
	Name string
	Path string
	Args []string
	Env  []string
	// Prepare runs before every start (e.g. writing a secret file); Cleanup after the
	// supervisor stops for good.
	Prepare func() error
	Cleanup func()
}

// ProcessState is a snapshot of a supervised process.
type ProcessState struct {
	Running   bool      `json:"running"`
	Since     time.Time `json:"since"`
	Restarts  int       `json:"restarts"`
	LastError string    `json:"last_error,omitempty"`
}

// Supervisor keeps one process running: it is restarted with exponential backoff when
// it exits, and its output goes to the node log.
type Supervisor struct {
	proc       Process
	logf       func(string, ...any)
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// StableAfter resets the backoff when the process ran at least this long.
	StableAfter time.Duration

	mu     sync.Mutex
	state  ProcessState
	cancel context.CancelFunc
	done   chan struct{}
}

func NewSupervisor(p Process, logf func(string, ...any)) *Supervisor {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Supervisor{proc: p, logf: logf, MinBackoff: time.Second, MaxBackoff: time.Minute, StableAfter: time.Minute}
}

// Start runs the process until Stop is called or ctx ends.
func (s *Supervisor) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.cancel, s.done = cancel, make(chan struct{})
	s.mu.Unlock()
	go s.loop(ctx)
}

// Stop terminates the process and waits for it to exit.
func (s *Supervisor) Stop() {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (s *Supervisor) State() ProcessState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *Supervisor) set(f func(*ProcessState)) {
	s.mu.Lock()
	f(&s.state)
	s.mu.Unlock()
}

func (s *Supervisor) loop(ctx context.Context) {
	defer close(s.done)
	defer func() {
		if s.proc.Cleanup != nil {
			s.proc.Cleanup()
		}
	}()
	backoff := s.MinBackoff
	for ctx.Err() == nil {
		started := time.Now()
		err := s.runOnce(ctx)
		if ctx.Err() != nil {
			break
		}
		msg := "exited"
		if err != nil {
			msg = err.Error()
		}
		s.set(func(st *ProcessState) { st.Running, st.LastError, st.Since = false, msg, time.Now(); st.Restarts++ })
		if time.Since(started) >= s.StableAfter {
			backoff = s.MinBackoff
		}
		s.logf("relay: %s stopped (%s); restarting in %s", s.proc.Name, msg, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > s.MaxBackoff {
			backoff = s.MaxBackoff
		}
	}
	s.set(func(st *ProcessState) { st.Running, st.Since = false, time.Now() })
}

func (s *Supervisor) runOnce(ctx context.Context) error {
	if s.proc.Prepare != nil {
		if err := s.proc.Prepare(); err != nil {
			return err
		}
	}
	cmd := exec.CommandContext(ctx, s.proc.Path, s.proc.Args...)
	cmd.Env = s.proc.Env
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	s.set(func(st *ProcessState) { st.Running, st.Since, st.LastError = true, time.Now(), "" })
	s.logf("relay: started %s (pid %d)", s.proc.Name, cmd.Process.Pid)
	s.pipeLog(out)
	return cmd.Wait()
}

func (s *Supervisor) pipeLog(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 64*1024)
	for sc.Scan() {
		s.logf("relay: [%s] %s", s.proc.Name, sc.Text())
	}
}
