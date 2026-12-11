//go:build windows

package winnode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/pterodactyl/wings/environment/native"
)

// DefaultPaths are under %ProgramData%\VAManager2.
func DefaultPaths() (Paths, error) {
	pd, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return Paths{}, err
	}
	return Paths{Data: filepath.Join(pd, "VAManager2")}, nil
}

func system32(exe string) string {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return exe
	}
	return filepath.Join(dir, exe)
}

// WSLExe and NetshExe are the full paths (never looked up through PATH).
func WSLExe() string   { return system32("wsl.exe") }
func NetshExe() string { return system32("netsh.exe") }

// ReadControlToken reads the token the uninstaller uses to reach the service.
func ReadControlToken(p Paths) (string, error) {
	b, err := os.ReadFile(p.ControlToken())
	return strings.TrimSpace(string(b)), err
}

// InstallOptions are given by the installer.
type InstallOptions struct {
	Edition    string
	PanelURL   string
	InstallDir string
	Exe        string // this program, registered as the service binary
	Logf       func(string, ...any)
}

// LockDownData closes the data folder to everyone but SYSTEM and Administrators.
// It holds the node's identity key and the service's control token from the start,
// and Setup runs downloads from it, so this is done before anything is written
// (ProgramData lets every user read, and create files in, new folders). The node
// does the same on its first start after pairing, and also opens the Java runtimes
// to the servers' accounts. Once the node has done that (its marker file is there)
// it is not redone, which would walk every server's files.
func LockDownData(p Paths) error {
	if fileExists(filepath.Join(p.Data, ".vam2-lockdown")) {
		return nil
	}
	if err := native.LockDown(p.Data); err != nil {
		return fmt.Errorf("restricting access to %s: %w", p.Data, err)
	}
	return nil
}

// Install sets up (or upgrades) the service and starts it. The node's configuration,
// identity and game servers are kept on upgrades; a node that ran in WSL is moved over
// first.
func Install(ctx context.Context, p Paths, o InstallOptions) error {
	if err := LockDownData(p); err != nil {
		return err
	}
	if err := os.MkdirAll(p.Logs(), 0o755); err != nil {
		return err
	}
	if !fileExists(filepath.Join(o.InstallDir, NodeExe)) {
		return fmt.Errorf("%s is missing from %s", NodeExe, o.InstallDir)
	}
	cfg := Config{Edition: o.Edition, PanelURL: o.PanelURL, InstallDir: o.InstallDir}
	if old, err := p.LoadConfig(); err == nil && cfg.PanelURL == "" {
		cfg.PanelURL = old.PanelURL // upgrades without /PANEL= keep the address
	}
	if err := p.SaveConfig(cfg); err != nil {
		return err
	}
	if err := writeControlToken(ctx, p); err != nil {
		return err
	}
	if err := eventlog.InstallAsEventCreate(ServiceName, eventlog.Error|eventlog.Warning|eventlog.Info); err != nil &&
		!strings.Contains(err.Error(), "exists") {
		o.Logf("warning: event log source: %v", err)
	}

	if p.NeedsWSLMigration() {
		if err := migrateFromWSL(ctx, p, o); err != nil {
			return fmt.Errorf("moving the node from WSL failed; its game servers are still in WSL, run Setup again to retry: %w", err)
		}
	}
	if err := installService(o.Exe, []string{"run"}, "LocalSystem", "", o.Logf); err != nil {
		return err
	}
	// The WSL-based node's account is not needed once its data is moved (its distro
	// file stays in %ProgramData%\VAManager2\distro as a backup).
	if _, _, _, err := windows.LookupSID("", ServiceAccount); err == nil && !p.NeedsWSLMigration() {
		o.Logf("removing the %s account the WSL-based node used", ServiceAccount)
		if err := DeleteServiceAccount(p.PendingProfile()); err != nil {
			o.Logf("warning: %v", err)
		}
	}
	return nil
}

// migrateFromWSL runs the service once as the WSL node's account to export the node's
// data from its distro, then unpacks it into the native layout.
func migrateFromWSL(ctx context.Context, p Paths, o InstallOptions) error {
	o.Logf("moving the node and its game servers from WSL to Windows")
	if err := os.MkdirAll(p.Migrate(), 0o755); err != nil {
		return err
	}
	// The account writes the export here (the native node may have locked the folder).
	if _, err := (ExecCommander{}).Run(ctx, system32("icacls.exe"), p.Migrate(), "/grant", ServiceAccount+":(OI)(CI)M", "/Q"); err != nil {
		return err
	}
	_ = os.Remove(p.MigrationResult())
	password, err := RandomPassword()
	if err != nil {
		return err
	}
	if err := EnsureServiceAccount(password); err != nil {
		return err
	}
	o.Logf("exporting the node from the %s WSL distro (this can take a while for large servers)", DistroName)
	if err := installService(o.Exe, []string{"migrate-wsl"}, `.\`+ServiceAccount, password, o.Logf); err != nil {
		return err
	}
	if err := waitStopped(ctx, 3*time.Hour); err != nil {
		return err
	}
	r, err := p.ReadMigrationResult()
	if err != nil {
		return fmt.Errorf("the export left no result: %w", err)
	}
	if !r.OK {
		return errors.New(r.Error)
	}
	if r.Empty {
		o.Logf("the WSL distro has no node data; nothing to move")
		return p.MarkMigrated(MigrationReport{})
	}
	o.Logf("unpacking the export")
	rep, err := ImportWSLExport(p.MigrationArchive(), p, o.Logf)
	if err != nil {
		return err
	}
	if err := p.MarkMigrated(rep); err != nil {
		return err
	}
	_ = os.Remove(p.MigrationArchive())
	o.Logf("moved %d files from WSL", rep.Files)
	return nil
}

func writeControlToken(ctx context.Context, p Paths) error {
	if t, err := ReadControlToken(p); err == nil && len(t) == 64 {
		return nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	if err := os.WriteFile(p.ControlToken(), []byte(hex.EncodeToString(b)), 0o600); err != nil {
		return err
	}
	// Administrators (the uninstaller) and SYSTEM (the service) only.
	_, err := ExecCommander{}.Run(ctx, system32("icacls.exe"), p.ControlToken(), "/inheritance:r", "/grant:r", "*S-1-5-32-544:F", "*S-1-5-18:F", "/Q")
	return err
}

// preshutdownTimeout is how long Windows waits at shutdown for the service to stop the
// game servers (they save their worlds).
const preshutdownTimeout = 3 * time.Minute

// installService creates or updates the service to run exe with args as account, and
// starts it.
func installService(exe string, args []string, account, password string, logf func(string, ...any)) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	conf := mgr.Config{
		DisplayName:      ServiceDisplayName,
		Description:      ServiceDescription,
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: true,
		ServiceStartName: account,
		Password:         password,
		ErrorControl:     mgr.ErrorNormal,
	}
	s, err := m.OpenService(ServiceName)
	if err == nil {
		logf("updating the %s service", ServiceName)
		_ = stopService(s, 3*time.Minute)
		old, err := s.Config()
		if err != nil {
			s.Close()
			return err
		}
		old.BinaryPathName = `"` + exe + `" ` + strings.Join(args, " ")
		old.DisplayName, old.Description = conf.DisplayName, conf.Description
		old.StartType, old.DelayedAutoStart = conf.StartType, conf.DelayedAutoStart
		old.ServiceStartName, old.Password = conf.ServiceStartName, conf.Password
		if err := s.UpdateConfig(old); err != nil {
			s.Close()
			return err
		}
	} else {
		logf("creating the %s service", ServiceName)
		if s, err = m.CreateService(ServiceName, exe, conf, args...); err != nil {
			return err
		}
	}
	defer s.Close()
	recovery := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 2 * time.Minute},
	}
	if args[0] != "run" {
		recovery = nil // a one-off run is not restarted
	}
	if err := s.ResetRecoveryActions(); err != nil {
		return err
	}
	if len(recovery) > 0 {
		if err := s.SetRecoveryActions(recovery, uint32((24 * time.Hour).Seconds())); err != nil {
			return err
		}
		_ = s.SetRecoveryActionsOnNonCrashFailures(true)
	}
	info := struct{ timeout uint32 }{uint32(preshutdownTimeout.Milliseconds())}
	if err := windows.ChangeServiceConfig2(s.Handle, windows.SERVICE_CONFIG_PRESHUTDOWN_INFO, (*byte)(unsafe.Pointer(&info))); err != nil {
		logf("warning: could not set the shutdown time: %v", err)
	}
	return s.Start()
}

func stopService(s *mgr.Service, timeout time.Duration) error {
	st, err := s.Query()
	if err != nil || st.State == svc.Stopped {
		return err
	}
	if _, err := s.Control(svc.Stop); err != nil && st.State != svc.StopPending {
		return err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st, err = s.Query(); err != nil || st.State == svc.Stopped {
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.New("the service did not stop in time")
}

// waitStopped waits until the service has run and stopped.
func waitStopped(ctx context.Context, timeout time.Duration) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return err
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == svc.Stopped {
			return nil
		}
		select {
		case <-ctx.Done():
			_ = stopService(s, time.Minute)
			return errors.New("the export did not finish in time")
		case <-time.After(2 * time.Second):
		}
	}
}

// StartService starts the service if it is not running.
func StartService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return err
	}
	defer s.Close()
	if st, err := s.Query(); err == nil && (st.State == svc.Running || st.State == svc.StartPending) {
		return nil
	}
	return s.Start()
}

// RemoveService stops and deletes the service and its event log source.
func RemoveService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return nil // not installed
	}
	defer s.Close()
	stopErr := stopService(s, 3*time.Minute)
	if err := s.Delete(); err != nil {
		return errors.Join(stopErr, err)
	}
	_ = eventlog.Remove(ServiceName)
	if stopErr != nil {
		return fmt.Errorf("the service was removed but did not stop cleanly: %w", stopErr)
	}
	return nil
}
