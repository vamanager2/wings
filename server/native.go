package server

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/apex/log"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/environment/native"
	"github.com/pterodactyl/wings/minecraft"
)

var (
	nativeHost     native.Host
	nativeRuntimes native.Runtimes
)

// UseNativeProcesses makes servers run as native processes on host, with the
// runtimes they need, instead of in Docker containers. It must be called
// before the manager loads the servers.
func UseNativeProcesses(host native.Host, runtimes native.Runtimes) {
	nativeHost = host
	nativeRuntimes = runtimes
}

// NativeProcesses reports whether servers run as native processes.
func NativeProcesses() bool { return nativeHost != nil }

// NativeRuntimes returns the runtimes of a native node, or nil.
func NativeRuntimes() native.Runtimes { return nativeRuntimes }

// NativeHomeDirectory is where a server's process keeps its home and
// temporary files on a native node, outside the server's files.
func NativeHomeDirectory(id string) string {
	return filepath.Join(config.Get().System.RootDirectory, "homes", id)
}

func newNativeEnvironment(s *Server, c *environment.Configuration) *native.Environment {
	id := s.ID()
	env := native.New(native.Options{
		ID:       s.ID(),
		Dir:      s.Filesystem().Path(),
		Home:     NativeHomeDirectory(s.ID()),
		Host:     nativeHost,
		Runtimes: nativeRuntimes,
		MinJava:  func() int { return readNativeJava(id) },
		Started:  s.isStartedLine,
		Command:  s.rconCommand,
	}, &native.Metadata{
		Image: s.Config().Container.Image,
		Stop:  s.ProcessConfiguration().Stop,
	}, c)
	go env.Watch(s.Context(), externalCheckInterval)
	return env
}

// externalCheckInterval is how often a native node looks for a server that was started
// outside it.
const externalCheckInterval = 5 * time.Second

// StartedOutside reports whether the server's last process, running or not, was started
// outside the node (from a terminal).
func (s *Server) StartedOutside() bool {
	e, ok := s.Environment.(interface{ WasExternal() bool })
	return ok && e.WasExternal()
}

// rconCommand runs a console command over RCON, for a server whose console belongs to
// the terminal it was started in.
func (s *Server) rconCommand(ctx context.Context, command string) (string, error) {
	f, _, err := s.Filesystem().File("server.properties")
	if err != nil {
		return "", errors.New("server.properties could not be read, so RCON could not be used")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return "", errors.New("server.properties could not be read, so RCON could not be used")
	}
	p := minecraft.ParseProperties(data)
	if !p.RconEnabled || p.RconPassword == "" || p.RconPort <= 0 {
		return "", errors.New("the server was started in a terminal, and VAManager can only reach it over RCON, which is off. " +
			"Set enable-rcon=true and a long rcon.password in server.properties and restart the server, or use its terminal")
	}
	hosts := []string{"127.0.0.1"}
	if h := minecraft.HostFor(s.Config().Allocations.DefaultMapping.Ip); h != hosts[0] {
		hosts = append(hosts, h) // server-ip binds RCON to one address
	}
	var out string
	for _, h := range hosts {
		out, err = minecraft.Rcon(ctx, net.JoinHostPort(h, strconv.Itoa(p.RconPort)), p.RconPassword, command)
		var dial *net.OpError
		if err == nil || !errors.As(err, &dial) || dial.Op != "dial" {
			break
		}
	}
	return out, errors.WrapIf(err, "RCON did not work")
}

// StopNativeServers stops every running server of a native node, which
// cannot outlive the node, giving each the timeout to stop by itself. A server
// that was started outside the node keeps running. The
// saved states still say which servers were running, so that they start
// again when the node does.
func (m *Manager) StopNativeServers(ctx context.Context, timeout time.Duration) {
	if !NativeProcesses() {
		return
	}
	states := m.States()
	var wg sync.WaitGroup
	for _, s := range m.All() {
		if s.Environment.State() == environment.ProcessOfflineState || s.StartedOutside() {
			continue
		}
		wg.Add(1)
		go func(s *Server) {
			defer wg.Done()
			s.Log().Info("stopping server because the node is shutting down")
			if err := s.Environment.WaitForStop(ctx, timeout, true); err != nil {
				s.Log().WithField("error", err).Warn("failed to stop server cleanly")
			}
		}(s)
	}
	wg.Wait()
	if err := writeStates(states); err != nil {
		log.WithField("error", err).Warn("failed to persist server states to disk")
	}
}
