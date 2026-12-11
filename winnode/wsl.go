package winnode

import (
	"context"
	"errors"
	"strings"
	"time"
)

// WSL drives wsl.exe for one distro. Only the migration from the WSL-based node uses
// it, running as that node's service account (whose distro it is).
type WSL struct {
	Cmd    Commander
	Exe    string // wsl.exe
	Distro string
}

func (w *WSL) wsl(ctx context.Context, args ...string) ([]byte, error) {
	return w.Cmd.Run(ctx, w.Exe, args...)
}

// Exists reports whether the distro is registered (for the current Windows user).
func (w *WSL) Exists(ctx context.Context) (bool, error) {
	out, err := w.wsl(ctx, "--list", "--quiet")
	if err != nil {
		// No distro at all makes some wsl.exe versions exit non-zero.
		if strings.Contains(strings.ToLower(string(out)), "no installed distributions") {
			return false, nil
		}
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.EqualFold(strings.TrimSpace(line), w.Distro) {
			return true, nil
		}
	}
	return false, nil
}

func (w *WSL) Terminate(ctx context.Context) error {
	_, err := w.wsl(ctx, "--terminate", w.Distro)
	return err
}

// Exec runs a program as root inside the distro (starting it if needed).
func (w *WSL) Exec(ctx context.Context, args ...string) ([]byte, error) {
	return w.wsl(ctx, append([]string{"-d", w.Distro, "-u", "root", "--exec"}, args...)...)
}

// Sh runs a shell script as root inside the distro; args are $1, $2, ...
func (w *WSL) Sh(ctx context.Context, script string, args ...string) ([]byte, error) {
	return w.Exec(ctx, append([]string{"/bin/sh", "-c", script, "sh"}, args...)...)
}

// WaitForSystemd waits until systemd in the distro has finished booting.
func (w *WSL) WaitForSystemd(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	// Exits non-zero for "degraded", which is fine for us.
	out, _ := w.Exec(ctx, "/usr/bin/systemctl", "is-system-running", "--wait")
	state := strings.TrimSpace(string(out))
	if ctx.Err() != nil {
		return state, errors.New("systemd in the WSL distro did not finish starting")
	}
	return state, nil
}

// exportScript stops the node and its game servers in the distro for good (the native
// node takes over its identity, so both must never run) and writes the node's
// configuration and data to the archive $1 (a Windows path).
const exportScript = `set -e
dest="$(wslpath -u "$1")"
systemctl disable --now vamanager2-node > /dev/null 2>&1 || true
if command -v docker > /dev/null 2>&1; then
  ids="$(docker ps -q 2> /dev/null || true)"
  if [ -n "$ids" ]; then docker stop -t 30 $ids > /dev/null; fi
fi
set --
for d in etc/vamanager2 var/lib/vamanager2; do
  if [ -d "/$d" ]; then set -- "$@" "$d"; fi
done
if [ "$#" -eq 0 ]; then echo empty; exit 0; fi
tar -C / -cf "$dest.tmp" "$@"
mv -f "$dest.tmp" "$dest"
echo exported`

// ErrNothingToExport means the distro has no node data (the node was never set up).
var ErrNothingToExport = errors.New("the WSL distro has no node data")

// Export stops the node in the distro and writes its data to archive (a Windows path).
func (w *WSL) Export(ctx context.Context, archive string) error {
	if _, err := w.WaitForSystemd(ctx); err != nil {
		return err
	}
	out, err := w.Sh(ctx, exportScript, archive)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(out)) == "empty" {
		_ = w.Terminate(ctx)
		return ErrNothingToExport
	}
	if !strings.Contains(string(out), "exported") {
		return errors.New("the export did not finish: " + strings.TrimSpace(string(out)))
	}
	_ = w.Terminate(ctx)
	return nil
}
