//go:build windows

package winnode

import (
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/pterodactyl/wings/internal/nodeupdate"
	"github.com/pterodactyl/wings/system"
)

// TrayExe is the tray icon program, installed next to the service.
const TrayExe = "vamanager2-tray.exe"

// windowsUpdates turns on updates from the Panel, if this build has a release key.
func windowsUpdates(cfg Config, logf func(string, ...any)) *Updates {
	key, err := nodeupdate.Key(nodeupdate.PublicKey)
	if err != nil {
		logf("updates from the Panel are off: %v", err)
		return nil
	}
	return &Updates{
		Key:      key,
		Version:  system.Version,
		Platform: runtime.GOOS + "-" + runtime.GOARCH,
		Install:  startDetached,
		AfterUpdate: func() {
			if err := startInUserSession(filepath.Join(cfg.InstallDir, TrayExe)); err != nil {
				logf("the tray icon could not be started again: %v (it starts at the next sign-in)", err)
			}
		},
	}
}

// startDetached starts a program that outlives this service: the installer stops the
// service before it replaces it.
func startDetached(exe string, args []string) error {
	app, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	cmdline, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{exe}, args...)))
	if err != nil {
		return err
	}
	dir, err := windows.UTF16PtrFromString(filepath.Dir(exe))
	if err != nil {
		return err
	}
	si := &windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{}))}
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS | windows.CREATE_BREAKAWAY_FROM_JOB)
	err = windows.CreateProcess(app, cmdline, nil, nil, false, flags, nil, dir, si, &pi)
	if err == windows.ERROR_ACCESS_DENIED {
		// Not in a job, or one that does not allow breaking away: start it plainly.
		err = windows.CreateProcess(app, cmdline, nil, nil, false, flags&^windows.CREATE_BREAKAWAY_FROM_JOB, nil, dir, si, &pi)
	}
	if err != nil {
		return err
	}
	_ = windows.CloseHandle(pi.Thread)
	_ = windows.CloseHandle(pi.Process)
	return nil
}

// startInUserSession starts a program as the user signed in at the console.
func startInUserSession(exe string) error {
	session := windows.WTSGetActiveConsoleSessionId()
	if session == 0xFFFFFFFF {
		return nil // nobody is signed in; the tray starts at sign-in
	}
	var token windows.Token
	if err := windows.WTSQueryUserToken(session, &token); err != nil {
		return err
	}
	defer token.Close()
	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, token, false); err != nil {
		return err
	}
	defer windows.DestroyEnvironmentBlock(env) //nolint:errcheck // nothing to do if it fails
	app, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	cmdline, err := windows.UTF16PtrFromString(windows.EscapeArg(exe))
	if err != nil {
		return err
	}
	desktop, err := windows.UTF16PtrFromString(`winsta0\default`)
	if err != nil {
		return err
	}
	si := &windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{})), Desktop: desktop}
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(token, app, cmdline, nil, nil, false, windows.CREATE_UNICODE_ENVIRONMENT,
		env, nil, si, &pi); err != nil {
		return err
	}
	_ = windows.CloseHandle(pi.Thread)
	_ = windows.CloseHandle(pi.Process)
	return nil
}
