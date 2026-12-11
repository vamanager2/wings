package server

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/apex/log"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/environment/native"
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
	return native.New(native.Options{
		ID:       s.ID(),
		Dir:      s.Filesystem().Path(),
		Home:     NativeHomeDirectory(s.ID()),
		Host:     nativeHost,
		Runtimes: nativeRuntimes,
		MinJava:  func() int { return readNativeJava(id) },
	}, &native.Metadata{
		Image: s.Config().Container.Image,
		Stop:  s.ProcessConfiguration().Stop,
	}, c)
}

// StopNativeServers stops every running server of a native node, which
// cannot outlive the node, giving each the timeout to stop by itself. The
// saved states still say which servers were running, so that they start
// again when the node does.
func (m *Manager) StopNativeServers(ctx context.Context, timeout time.Duration) {
	if !NativeProcesses() {
		return
	}
	states := m.States()
	var wg sync.WaitGroup
	for _, s := range m.All() {
		if s.Environment.State() == environment.ProcessOfflineState {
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
