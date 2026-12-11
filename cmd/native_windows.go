package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/apex/log"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment/native"
	"github.com/pterodactyl/wings/relay"
	"github.com/pterodactyl/wings/runtimes"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/system"
	"github.com/pterodactyl/wings/winnode"
)

// lockdownVersion is written to the base directory once its permissions are
// set, so that they are not re-applied to every file on each start.
// Version 2 lets the servers' accounts list the directories above their own.
const lockdownVersion = "2"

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
		// The directories above each server's files, home and Java runtime.
		for _, d := range []string{base, cfg.System.RootDirectory, filepath.Join(cfg.System.RootDirectory, "homes"), cfg.System.Data} {
			if err := native.AllowUsersList(d); err != nil {
				log.WithField("error", err).WithField("directory", d).Fatal("failed to let servers find their files")
			}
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

// stdinClosed is closed when the node's standard input ends, if the service
// started it with VAM2_STOP_ON_STDIN_EOF=1, and nil otherwise. The Windows
// service starts the node with a pipe and closes it to stop the node cleanly,
// as Windows has no SIGTERM for a child process. One reader serves both the
// pairing wait and the running node.
var stdinClosed = sync.OnceValue(func() chan struct{} {
	if os.Getenv("VAM2_STOP_ON_STDIN_EOF") != "1" {
		return nil
	}
	ch := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, bufio.NewReader(os.Stdin))
		close(ch)
	}()
	return ch
})

// notifyStopOnStdinClose makes the node shut down when its standard input is
// closed.
func notifyStopOnStdinClose(signals chan<- os.Signal) {
	if ch := stdinClosed(); ch != nil {
		go func() {
			<-ch
			signals <- os.Interrupt
		}()
	}
}

// stopOnStdinClose returns a context that is also cancelled when the node's
// standard input is closed, for the wait for pairing (Setup Mode).
func stopOnStdinClose(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if ch := stdinClosed(); ch != nil {
		go func() {
			select {
			case <-ch:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	return ctx, cancel
}

// syncNativeFirewall keeps Windows Firewall rules in line with the game ports
// of the node's servers while players connect directly. With a relay the
// ports stay closed: the relay agent connects out. The rules are tracked in
// the same file the WSL-based node used, so its rules are taken over.
func syncNativeFirewall(ctx context.Context, manager *server.Manager) {
	paths, err := winnode.DefaultPaths()
	if err != nil {
		log.WithField("error", err).Warn("firewall rules are not managed")
		return
	}
	n := &winnode.NetSync{Cmd: winnode.ExecCommander{}, Netsh: winnode.NetshExe(), State: paths.Network()}
	last := "-"
	apply := func() {
		var ports []winnode.Port
		if relayManager == nil || relayManager.Status().Provider == relay.ProviderDirect {
			ports = gamePorts(manager)
		}
		key := fmt.Sprint(ports)
		if key == last {
			return
		}
		if err := n.Apply(ctx, ports, winnode.NetMirrored, ""); err != nil {
			log.WithField("error", err).Warn("failed to update the Windows Firewall rules for game ports")
			return
		}
		last = key
		log.WithField("ports", key).Debug("updated the Windows Firewall rules for game ports")
	}
	apply()
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			apply()
		}
	}
}

// gamePorts lists the TCP and UDP ports of every server's allocations.
func gamePorts(manager *server.Manager) []winnode.Port {
	set := map[winnode.Port]bool{}
	for _, s := range manager.All() {
		for _, ports := range s.Config().Allocations.Mappings {
			for _, p := range ports {
				if p > 0 && p < 65536 {
					set[winnode.Port{Number: p, Proto: "tcp"}] = true
					set[winnode.Port{Number: p, Proto: "udp"}] = true
				}
			}
		}
	}
	out := make([]winnode.Port, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Number != out[j].Number {
			return out[i].Number < out[j].Number
		}
		return out[i].Proto < out[j].Proto
	})
	return out
}
