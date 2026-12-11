//go:build windows

package winnode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// VCRuntimeInstalled reports whether the 64-bit Visual C++ 2015-2022 runtime is
// installed: its registry entry and the DLLs the Bedrock server loads.
func VCRuntimeInstalled() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\VisualStudio\14.0\VC\Runtimes\x64`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return false
	}
	defer k.Close()
	if v, _, err := k.GetIntegerValue("Installed"); err != nil || v != 1 {
		return false
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return false
	}
	for _, dll := range []string{"vcruntime140.dll", "vcruntime140_1.dll", "msvcp140.dll"} {
		if !fileExists(filepath.Join(sys, dll)) {
			return false
		}
	}
	return true
}

// EnsureVCRuntime installs the Visual C++ runtime if it is missing. The installer
// is downloaded into dir, which must be writable only by administrators (it runs
// with their rights), checked against its pinned digest, and removed afterwards.
func EnsureVCRuntime(ctx context.Context, client *http.Client, dir string, logf func(string, ...any)) error {
	if VCRuntimeInstalled() {
		return nil
	}
	if client == nil {
		client = &http.Client{}
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	logf("downloading the Microsoft Visual C++ runtime (Bedrock servers need it)")
	exe := filepath.Join(dir, VCRuntime.Name)
	if err := fetchAgent(ctx, client, exe, VCRuntime); err != nil {
		return fmt.Errorf("downloading the Visual C++ runtime: %w", err)
	}
	defer os.Remove(exe)
	logf("installing the Microsoft Visual C++ runtime")
	cmd := exec.CommandContext(ctx, exe, "/install", "/quiet", "/norestart")
	hideWindow(cmd)
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && vcRuntimeExitOK(exit.ExitCode()) {
		err = nil
	}
	if err != nil {
		return fmt.Errorf("installing the Visual C++ runtime: %w", err)
	}
	return nil
}
