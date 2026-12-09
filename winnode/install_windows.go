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

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

// DefaultPaths are under %ProgramData%\VAManager2.
func DefaultPaths() (Paths, error) {
	pd, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return Paths{}, err
	}
	return Paths{Data: filepath.Join(pd, "VAManager2")}, nil
}

// WindowsBuild is the OS build number (19045 = Windows 10 22H2, 22621 = Windows 11 22H2).
func WindowsBuild() int { return int(windows.RtlGetVersion().BuildNumber) }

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

// Install sets up (or upgrades) the service and starts it. Keys, configuration and the
// distro (game server data) are kept on upgrades.
func Install(ctx context.Context, p Paths, o InstallOptions) error {
	run := ExecCommander{}
	for _, d := range []string{p.Data, p.Logs()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	cfg := Config{Edition: o.Edition, PanelURL: o.PanelURL, InstallDir: o.InstallDir}
	if old, err := p.LoadConfig(); err == nil && cfg.PanelURL == "" {
		cfg.PanelURL = old.PanelURL // upgrades without /PANEL= keep the address
	}
	if err := p.SaveConfig(cfg); err != nil {
		return err
	}

	password, err := RandomPassword()
	if err != nil {
		return err
	}
	o.Logf("setting up the %s account", ServiceAccount)
	if err := EnsureServiceAccount(password); err != nil {
		return err
	}
	// The service account writes status, logs and the distro under ProgramData.
	if _, err := run.Run(ctx, system32("icacls.exe"), p.Data, "/grant", ServiceAccount+":(OI)(CI)M", "/T", "/Q"); err != nil {
		return err
	}
	if err := writeControlToken(ctx, p); err != nil {
		return err
	}
	if MirroredSupported(WindowsBuild()) {
		// Mirrored networking filters inbound traffic with the Hyper-V firewall; allow it for
		// WSL (game ports are opened in Windows Firewall by the service).
		if _, err := run.Run(ctx, system32(`WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-Command",
			"Set-NetFirewallHyperVVMSetting -Name '{40E0AC32-46A5-438A-A0B2-2B479E8F2E90}' -DefaultInboundAction Allow"); err != nil {
			o.Logf("warning: could not configure the Hyper-V firewall for WSL: %v", err)
		}
	}
	if err := eventlog.InstallAsEventCreate(ServiceName, eventlog.Error|eventlog.Warning|eventlog.Info); err != nil &&
		!strings.Contains(err.Error(), "exists") {
		o.Logf("warning: event log source: %v", err)
	}
	return installService(o.Exe, password, o.Logf)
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
	// Administrators (the uninstaller, and the service account) and SYSTEM only.
	_, err := ExecCommander{}.Run(ctx, system32("icacls.exe"), p.ControlToken(), "/inheritance:r", "/grant:r", "*S-1-5-32-544:F", "*S-1-5-18:F", "/Q")
	return err
}

func installService(exe, password string, logf func(string, ...any)) error {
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
		ServiceStartName: `.\` + ServiceAccount,
		Password:         password,
		ErrorControl:     mgr.ErrorNormal,
	}
	s, err := m.OpenService(ServiceName)
	if err == nil {
		logf("updating the %s service", ServiceName)
		_ = stopService(s, 2*time.Minute)
		old, err := s.Config()
		if err != nil {
			s.Close()
			return err
		}
		old.BinaryPathName = `"` + exe + `" run`
		old.DisplayName, old.Description = conf.DisplayName, conf.Description
		old.StartType, old.DelayedAutoStart = conf.StartType, conf.DelayedAutoStart
		old.ServiceStartName, old.Password = conf.ServiceStartName, conf.Password
		if err := s.UpdateConfig(old); err != nil {
			s.Close()
			return err
		}
	} else {
		logf("creating the %s service", ServiceName)
		if s, err = m.CreateService(ServiceName, exe, conf, "run"); err != nil {
			return err
		}
	}
	defer s.Close()
	recovery := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 2 * time.Minute},
	}
	if err := s.SetRecoveryActions(recovery, uint32((24 * time.Hour).Seconds())); err != nil {
		return err
	}
	_ = s.SetRecoveryActionsOnNonCrashFailures(true)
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
