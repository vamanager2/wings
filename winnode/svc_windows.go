//go:build windows

package winnode

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
)

// NewWindowsService builds the service from the installed configuration.
func NewWindowsService(logf func(string, ...any)) (*Service, error) {
	p, err := DefaultPaths()
	if err != nil {
		return nil, err
	}
	cfg, err := p.LoadConfig()
	if err != nil {
		return nil, err
	}
	s := &Service{
		Paths:  p,
		Config: cfg,
		WSL:    &WSL{Cmd: ExecCommander{}, Exe: WSLExe(), Distro: DistroName},
		Net:    &NetSync{Cmd: ExecCommander{}, Netsh: NetshExe(), State: p.Network()},
		Build:  WindowsBuild(),
		Logf:   logf,
	}
	if home, err := windows.GetCurrentProcessToken().GetUserProfileDirectory(); err == nil {
		s.WSLConfig = home + `\.wslconfig`
	}
	return s, nil
}

// Serve runs the status page and the service until ctx ends, then stops the node.
func Serve(ctx context.Context, s *Service) error {
	l, err := net.Listen("tcp", StatusAddr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           &Handler{Svc: s, Token: func() (string, error) { return ReadControlToken(s.Paths) }},
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.Logf("status page: %v", err)
		}
	}()
	s.Run(ctx)
	stopCtx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	s.Stop(stopCtx)
	return srv.Shutdown(stopCtx)
}

type handler struct{ logf func(string, ...any) }

func (h *handler) Execute(_ []string, req <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	s, err := NewWindowsService(h.logf)
	if err != nil {
		h.logf("cannot start: %v", err)
		return true, 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, s) }()
	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	h.logf("service started")
	for {
		select {
		case err := <-done:
			cancel()
			h.logf("service stopped unexpectedly: %v", err)
			return true, 2
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending, WaitHint: 60000}
				cancel()
				<-done
				h.logf("service stopped")
				return false, 0
			}
		}
	}
}

// RunService runs as the Windows service (logging to the Event Log and the log file).
func RunService() error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	_ = mkdirLogs(p)
	file := &FileLog{Path: p.ServiceLog(), MaxSize: 5 << 20}
	elog, err := eventlog.Open(ServiceName)
	logf := file.Printf
	if err == nil {
		defer elog.Close()
		var mu sync.Mutex
		last := ""
		logf = func(f string, a ...any) {
			file.Printf(f, a...)
			msg := sprintf(f, a...)
			mu.Lock()
			repeat := msg == last
			last = msg
			mu.Unlock()
			if !repeat { // a failing step retries every few seconds; log it once
				_ = elog.Info(1, msg)
			}
		}
	}
	return svc.Run(ServiceName, &handler{logf: logf})
}

// IsService reports whether the process was started by the service control manager.
func IsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}
