//go:build windows

package winnode

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"time"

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
	updates := windowsUpdates(cfg, logf)
	updateDir := ""
	if updates != nil {
		updateDir = p.Updates()
	}
	return &Service{
		Paths:  p,
		Config: cfg,
		Node: &Node{
			Cmd:       ExecCommander{},
			Exe:       filepath.Join(cfg.InstallDir, NodeExe),
			Config:    p.NodeConfig(),
			Launch:    StartProcess,
			UpdateDir: updateDir,
		},
		Updates:   updates,
		Net:       &NetSync{Cmd: ExecCommander{}, Netsh: NetshExe(), State: p.Network()},
		Agents:    WindowsAgents,
		AgentsDir: AgentsDir(cfg.InstallDir),
		Upkeep: func(ctx context.Context) error {
			return errors.Join(EnsureVCRuntime(ctx, nil, p.Tmp(), logf), CleanupProfiles(p))
		},
		Logf: logf,
	}, nil
}

// Serve runs the status page and the service until ctx ends; the node is stopped
// before it returns.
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
	s.Stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

type handler struct {
	logf func(string, ...any)
	// work runs until ctx ends or it is done (a one-off run returns by itself).
	work func(ctx context.Context) error
	// oneOff: returning from work stops the service normally.
	oneOff bool
}

func (h *handler) Execute(_ []string, req <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.work(ctx) }()
	accepts := svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown
	changes <- svc.Status{State: svc.Running, Accepts: accepts}
	h.logf("service started")
	for {
		select {
		case err := <-done:
			if h.oneOff {
				return false, 0
			}
			h.logf("service stopped unexpectedly: %v", err)
			return true, 2
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown, svc.PreShutdown:
				cancel()
				// Stopping the game servers takes a while; keep telling Windows we are
				// making progress.
				t := time.NewTicker(5 * time.Second)
				check := uint32(1)
				changes <- svc.Status{State: svc.StopPending, CheckPoint: check, WaitHint: 30000}
			wait:
				for {
					select {
					case <-done:
						break wait
					case <-t.C:
						check++
						changes <- svc.Status{State: svc.StopPending, CheckPoint: check, WaitHint: 30000}
					}
				}
				t.Stop()
				h.logf("service stopped")
				return false, 0
			}
		}
	}
}

// serviceLog logs to the service log file and the Event Log.
func serviceLog(p Paths) (func(string, ...any), func()) {
	_ = mkdirLogs(p)
	file := &FileLog{Path: p.ServiceLog(), MaxSize: 5 << 20}
	elog, err := eventlog.Open(ServiceName)
	if err != nil {
		return file.Printf, func() {}
	}
	var mu sync.Mutex
	last := ""
	return func(f string, a ...any) {
		file.Printf(f, a...)
		msg := sprintf(f, a...)
		mu.Lock()
		repeat := msg == last
		last = msg
		mu.Unlock()
		if !repeat { // a failing step retries every few seconds; log it once
			_ = elog.Info(1, msg)
		}
	}, func() { _ = elog.Close() }
}

// RunService runs as the Windows service.
func RunService() error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	logf, closeLog := serviceLog(p)
	defer closeLog()
	return svc.Run(ServiceName, &handler{logf: logf, work: func(ctx context.Context) error {
		s, err := NewWindowsService(logf)
		if err != nil {
			logf("cannot start: %v", err)
			return err
		}
		return Serve(ctx, s)
	}})
}

// RunMigrationService is the one-off service run, as the WSL-based node's account,
// that exports the node from its distro (see migrate.go).
func RunMigrationService() error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	logf, closeLog := serviceLog(p)
	defer closeLog()
	return svc.Run(ServiceName, &handler{logf: logf, oneOff: true, work: func(ctx context.Context) error {
		r := MigrationResult{OK: true}
		w := &WSL{Cmd: ExecCommander{}, Exe: WSLExe(), Distro: DistroName}
		ok, err := w.Exists(ctx)
		switch {
		case err != nil:
			r = MigrationResult{Error: "WSL is not available: " + err.Error()}
		case !ok:
			r.Empty = true // the distro was never created
		default:
			logf("exporting the node from the %s WSL distro", DistroName)
			if err := w.Export(ctx, p.MigrationArchive()); errors.Is(err, ErrNothingToExport) {
				r.Empty = true
			} else if err != nil {
				r = MigrationResult{Error: err.Error()}
			}
		}
		if r.Error != "" {
			logf("the export failed: %s", r.Error)
		}
		return p.WriteMigrationResult(r)
	}})
}

// IsService reports whether the process was started by the service control manager.
func IsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}
