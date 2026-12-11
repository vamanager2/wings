package cmd

import (
	"bufio"
	"io"
	"os"
	"path/filepath"

	"github.com/apex/log"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment/native"
	"github.com/pterodactyl/wings/runtimes"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/system"
)

// lockdownVersion is written to the base directory once its permissions are
// set, so that they are not re-applied to every file on each start.
const lockdownVersion = "1"

// setupNativeNode prepares a native Windows node, where every server runs as
// a process under its own hidden local account. The node's directory is
// readable only by SYSTEM and Administrators; each server's account is then
// given its own files and home, and everyone may read the Java runtimes.
func setupNativeNode() {
	cfg := config.Get()
	base := config.BaseDirectory()
	runtimesDir := filepath.Join(cfg.System.RootDirectory, "runtimes")

	marker := filepath.Join(base, ".vam2-lockdown")
	if b, err := os.ReadFile(marker); err != nil || string(b) != lockdownVersion {
		log.WithField("directory", base).Info("restricting the node's directory to SYSTEM and Administrators")
		if err := native.LockDown(base); err != nil {
			log.WithField("error", err).Fatal("failed to restrict access to the node's directory")
		}
		if err := native.AllowUsersRead(runtimesDir); err != nil {
			log.WithField("error", err).Fatal("failed to allow servers to read the Java runtimes")
		}
		if err := os.WriteFile(marker, []byte(lockdownVersion), 0o600); err != nil {
			log.WithField("error", err).Warn("failed to record the node directory's permissions")
		}
	}
	for _, d := range []string{cfg.System.Data, filepath.Join(cfg.System.RootDirectory, "homes"), runtimesDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			log.WithField("error", err).WithField("directory", d).Fatal("failed to create directory")
		}
	}

	host := native.NewWindowsHost(func(format string, args ...any) {
		log.WithField("subsystem", "native").Infof(format, args...)
	})
	server.UseNativeProcesses(host, &runtimes.Java{Dir: runtimesDir})
	system.DockerEnabled = false
	log.Info("servers run as native Windows processes, without Docker")
}

// notifyStopOnStdinClose makes the node shut down when its standard input is
// closed. The Windows service starts the node with a pipe and closes it to
// stop the node cleanly, as Windows has no SIGTERM for a child process.
func notifyStopOnStdinClose(signals chan<- os.Signal) {
	if os.Getenv("VAM2_STOP_ON_STDIN_EOF") != "1" {
		return
	}
	go func() {
		_, _ = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		signals <- os.Interrupt
	}()
}
