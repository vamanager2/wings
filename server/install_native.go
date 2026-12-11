package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"emperror.dev/errors"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment/native"
	"github.com/pterodactyl/wings/installers"
	"github.com/pterodactyl/wings/system"
)

// nativeInstall installs a server on a native node with the Go installer the
// egg names, since an egg's install script needs Docker.
func (s *Server) nativeInstall() error {
	name := s.Config().Egg.NativeInstaller
	var logMu sync.Mutex
	var logBuf bytes.Buffer
	out := func(line string) {
		logMu.Lock()
		logBuf.WriteString(line + "\n")
		logMu.Unlock()
		s.Sink(system.InstallSink).Push([]byte(line))
	}
	defer func() {
		logMu.Lock()
		defer logMu.Unlock()
		s.writeNativeInstallLog(name, logBuf.Bytes())
	}()

	if name == "" {
		err := errors.New("this egg cannot be installed on a Windows node: it has no native installer. Use a Minecraft egg made for Windows nodes, or upload the server files yourself and turn off the egg's install script")
		out(err.Error())
		return err
	}
	install, ok := installers.Get(name)
	if !ok {
		err := fmt.Errorf("this node does not know the %q installer; update the node", name)
		out(err.Error())
		return err
	}
	if err := s.Environment.Create(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(s.Context(), time.Hour)
	defer cancel()
	vars := map[string]string{}
	for k, v := range s.Config().EnvVars {
		vars[k] = fmt.Sprint(v)
	}
	out(fmt.Sprintf("Installing with the %s installer", name))
	res, err := install(ctx, &installers.Context{
		Files:   serverFiles{s},
		Vars:    vars,
		Log:     out,
		Run:     func(ctx context.Context, spec installers.RunSpec) error { return s.runNativeInstaller(ctx, spec, out) },
		TempDir: config.Get().System.TmpDirectory,
		Windows: runtime.GOOS == "windows",
	})
	if err != nil {
		out("Installation failed: " + err.Error())
		return err
	}
	if err := writeNativeJava(s.ID(), res.Java); err != nil {
		s.Log().WithField("error", err).Warn("failed to record the Java version the server needs")
	}
	if res.Java > 0 && nativeRuntimes != nil {
		// Fetch Java now, so the first start does not wait for it.
		if _, err := nativeRuntimes.Java(ctx, res.Java, out); err != nil {
			out("Could not download Java yet: " + err.Error())
		}
	}
	out("Installation finished")
	return nil
}

func (s *Server) writeNativeInstallLog(installer string, output []byte) {
	p := filepath.Join(config.Get().System.LogDirectory, "install", s.ID()+".log")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	header := fmt.Sprintf("VAManager 2.0 Server Installation Log\n\n|\n| Details\n| ------------------------------\n  Server UUID:      %s\n  Native Installer: %s\n\n|\n| Installer Output\n| ------------------------------\n", s.ID(), installer)
	_ = os.WriteFile(p, append([]byte(header), output...), 0o600)
}

// runNativeInstaller runs a Java program for an installer (the Forge
// installer) in the server's directory, as the server's process would run:
// under its account, in its job, with at least the installer memory limit.
func (s *Server) runNativeInstaller(ctx context.Context, spec installers.RunSpec, out func(string)) error {
	if nativeHost == nil || nativeRuntimes == nil {
		return errors.New("this node cannot run programs")
	}
	java, err := nativeRuntimes.Java(ctx, spec.Java, out)
	if err != nil {
		return err
	}
	memory := max(s.Config().Build.MemoryLimit, config.Get().Docker.InstallerLimits.Memory)
	p, err := nativeHost.Start(native.ProcessSpec{
		ServerID:    s.ID(),
		Path:        java,
		Args:        spec.Args,
		Dir:         s.Filesystem().Path(),
		Home:        NativeHomeDirectory(s.ID()),
		MemoryLimit: memory * 1024 * 1024,
	})
	if err != nil {
		return err
	}
	_ = p.Stdin().Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = system.ScanReader(p.Output(), func(b []byte) { out(string(b)) })
	}()
	stop := context.AfterFunc(ctx, func() { _ = p.Kill() })
	defer stop()
	code, oom, err := p.Wait()
	<-done
	switch {
	case err != nil:
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	case oom:
		return fmt.Errorf("it ran out of memory (%d MB); give the server more memory", memory)
	case code != 0:
		return fmt.Errorf("it exited with code %d", code)
	}
	return nil
}

// serverFiles gives installers the server's files through its sandboxed
// filesystem.
type serverFiles struct{ s *Server }

func (f serverFiles) Write(name string, r io.Reader) error {
	return f.s.Filesystem().Writefile(name, r)
}

func (f serverFiles) Read(name string, limit int64) ([]byte, error) {
	file, _, err := f.s.Filesystem().File(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	b, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is too large", name)
	}
	return b, nil
}

func (f serverFiles) Exists(name string) bool {
	_, err := f.s.Filesystem().Stat(name)
	return err == nil
}

func (f serverFiles) Remove(name string) error { return f.s.Filesystem().Delete(name) }

func (f serverFiles) Rename(from, to string) error { return f.s.Filesystem().Rename(from, to) }

// The lowest Java version a server needs is kept with the node's data, where
// the server's own process cannot change it.
func nativeJavaPath(id string) string {
	return filepath.Join(config.Get().System.RootDirectory, "native", id+".java")
}

func writeNativeJava(id string, version int) error {
	p := nativeJavaPath(id)
	if version <= 0 {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(fmt.Sprint(version)), 0o600)
}

func readNativeJava(id string) int {
	b, err := os.ReadFile(nativeJavaPath(id))
	if err != nil {
		return 0
	}
	var v int
	if _, err := fmt.Sscan(strings.TrimSpace(string(b)), &v); err != nil || v < 8 || v > 99 {
		return 0
	}
	return v
}
