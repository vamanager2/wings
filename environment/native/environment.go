// Package native runs game servers as plain processes, without Docker. It is
// the environment of the native Windows node: every server runs under its own
// local account inside a Job Object that enforces its memory and CPU limits
// (see host_windows.go).
package native

import (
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
	"github.com/apex/log"

	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/events"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/system"
)

// DefaultJavaVersion is used when an egg's image does not name a Java version.
const DefaultJavaVersion = 21

// consoleHistory is how many lines of console output Readlog can return.
const consoleHistory = 1000

// ErrNotRunning is returned when a command is sent to a server that is not
// running.
var ErrNotRunning = errors.Sentinel("the server process is not running")

// Runtimes provides the language runtimes servers need.
type Runtimes interface {
	// Java returns the path of the java executable for a feature version,
	// downloading the runtime first if needed. progress receives messages
	// for the console.
	Java(ctx context.Context, version int, progress func(string)) (string, error)
}

// Metadata is the part of a server's configuration the environment needs.
type Metadata struct {
	// Image is the egg's Docker image. A native node does not use the image,
	// but the Java version in its name ("yolks:java_21").
	Image string
	Stop  remote.ProcessStopConfiguration
}

// Options configure a native environment.
type Options struct {
	ID       string
	Dir      string // the server's files
	Home     string // home and temporary files, outside the server's files
	Host     Host
	Runtimes Runtimes
	// MinJava returns the lowest Java version the installed server runs on
	// (0 if unknown). The server gets at least that, even if the egg's image
	// names an older Java.
	MinJava func() int
	// Started reports whether a console line says that the server has started. It is
	// used for a server that was started outside the node; nil means unknown.
	Started func(line []byte) bool
	// Command runs a console command on a server that was started outside the node, over
	// RCON. Its error is shown on the console.
	Command func(ctx context.Context, command string) (string, error)
	// Windows selects Windows conventions (win_args.txt, .exe). It defaults
	// to the platform the node runs on.
	Windows *bool
}

var _ environment.ProcessEnvironment = (*Environment)(nil)

// Environment runs one server as a native process.
type Environment struct {
	id       string
	dir      string
	home     string
	host     Host
	runtimes Runtimes
	minJava  func() int
	windows  bool

	startedLine   func([]byte) bool
	remoteCommand func(context.Context, string) (string, error)

	// startMu is held while a process is started or taken over.
	startMu sync.Mutex

	lockMu     sync.Mutex
	lockSeen   time.Time // session.lock's time when it was last tested
	lockTested time.Time

	mu            sync.RWMutex
	configuration *environment.Configuration
	meta          *Metadata
	proc          Process
	done          chan struct{}
	startedAt     time.Time
	exitCode      int
	oomKilled     bool
	external      bool // proc was not started by the node
	endLauncher   bool // the external process was stopped from here

	logCallbackMx sync.Mutex
	logCallback   func([]byte)

	history *lineRing
	emitter *events.Bus
	st      *system.AtomicString
}

// New returns the native environment for a server.
func New(o Options, m *Metadata, c *environment.Configuration) *Environment {
	win := runtime.GOOS == "windows"
	if o.Windows != nil {
		win = *o.Windows
	}
	return &Environment{
		id:            o.ID,
		dir:           o.Dir,
		home:          o.Home,
		host:          o.Host,
		runtimes:      o.Runtimes,
		minJava:       o.MinJava,
		startedLine:   o.Started,
		remoteCommand: o.Command,
		windows:       win,
		configuration: c,
		meta:          m,
		history:       newLineRing(consoleHistory),
		emitter:       events.NewBus(),
		st:            system.NewAtomicString(environment.ProcessOfflineState),
		logCallback:   func([]byte) {},
	}
}

func (e *Environment) log() *log.Entry {
	return log.WithField("environment", e.Type()).WithField("server", e.id)
}

func (e *Environment) Type() string { return "native" }

func (e *Environment) Config() *environment.Configuration {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.configuration
}

func (e *Environment) Events() *events.Bus { return e.emitter }

// SetImage updates the egg image, which selects the Java version.
func (e *Environment) SetImage(image string) {
	e.mu.Lock()
	e.meta.Image = image
	e.mu.Unlock()
}

// SetStopConfiguration updates how the server is stopped.
func (e *Environment) SetStopConfiguration(c remote.ProcessStopConfiguration) {
	e.mu.Lock()
	e.meta.Stop = c
	e.mu.Unlock()
}

func (e *Environment) State() string { return e.st.Load() }

func (e *Environment) SetState(state string) {
	switch state {
	case environment.ProcessOfflineState, environment.ProcessStartingState,
		environment.ProcessRunningState, environment.ProcessStoppingState:
	default:
		panic(errors.New(fmt.Sprintf("invalid server state received: %s", state)))
	}
	if e.State() != state {
		e.st.Store(state)
		e.Events().Publish(environment.StateChangeEvent, state)
	}
}

func (e *Environment) SetLogCallback(f func([]byte)) {
	e.logCallbackMx.Lock()
	e.logCallback = f
	e.logCallbackMx.Unlock()
}

// Exists is always true: there is nothing to create before a native server
// can start.
func (e *Environment) Exists() (bool, error) { return true, nil }

func (e *Environment) running() (Process, chan struct{}) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.proc, e.done
}

// IsRunning also finds a server that was started outside the node.
func (e *Environment) IsRunning(context.Context) (bool, error) {
	if p, _ := e.running(); p != nil {
		return true, nil
	}
	return e.State() == environment.ProcessOfflineState && e.lockChanged() && e.adoptExternal(), nil
}

// IsAttached reports whether the console of a running process is connected.
// For a native process that is the same as running.
func (e *Environment) IsAttached() bool {
	p, _ := e.running()
	return p != nil
}

func (e *Environment) ExitState() (uint32, bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return uint32(e.exitCode), e.oomKilled, nil //nolint:gosec // exit codes are reported as unsigned
}

// Create makes sure the server's directories exist.
func (e *Environment) Create() error {
	for _, d := range []string{e.dir, e.home} {
		if d == "" {
			continue
		}
		if err := os.MkdirAll(d, 0o750); err != nil {
			return errors.Wrap(err, "environment/native: failed to create server directory")
		}
	}
	return nil
}

func (e *Environment) OnBeforeStart(context.Context) error { return e.Create() }

// Attach does nothing: the console of a native process is connected when it
// starts or is taken over.
func (e *Environment) Attach(context.Context) error { return nil }

func (e *Environment) message(msg string) {
	e.Events().Publish(environment.RuntimeMessageEvent, msg)
}

// command builds the program and arguments for the current configuration.
func (e *Environment) command(ctx context.Context) (string, []string, error) {
	cfg := e.Config()
	vars := map[string]string{}
	var startup string
	for _, kv := range cfg.EnvironmentVariables() {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
		if k == "STARTUP" {
			startup = v
		}
	}
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(e.dir, filepath.FromSlash(name)))
		return err == nil
	}
	spec, err := ParseStartup(startup, vars, exists, e.windows)
	if err != nil {
		return "", nil, err
	}

	e.mu.RLock()
	image := e.meta.Image
	e.mu.RUnlock()
	version := JavaVersionForImage(image, DefaultJavaVersion)
	if e.minJava != nil {
		if min := e.minJava(); min > version {
			version = min
		}
	}
	isJava := false
	path, err := ResolveProgram(spec.Program, e.dir, e.windows, func() (string, error) {
		isJava = true
		if e.runtimes == nil {
			return "", errors.New("no Java runtimes are available on this node")
		}
		return e.runtimes.Java(ctx, version, e.message)
	})
	if err != nil {
		return "", nil, err
	}
	args := spec.Args
	if isJava {
		args = withJavaMemory(args, cfg.Limits().MemoryLimit)
	}
	return path, args, nil
}

// withJavaMemory tells the JVM how much memory the server has. In a container
// the JVM sees the container's limit and -XX:MaxRAMPercentage applies to it;
// a native JVM would see all of the machine's memory instead and grow past
// the server's limit. -XX:MaxRAM makes it see the server's memory, so the
// egg's flags keep their meaning. Nothing is added when the startup command
// sets the heap itself or the server has no memory limit.
func withJavaMemory(args []string, memoryMB int64) []string {
	if memoryMB <= 0 {
		return args
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-Xmx") || strings.HasPrefix(a, "-XX:MaxRAM=") || strings.HasPrefix(a, "-XX:MaxHeapSize=") {
			return args
		}
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, fmt.Sprintf("-XX:MaxRAM=%dm", memoryMB))
	return append(out, args...)
}

func (e *Environment) Start(ctx context.Context) error {
	if p, _ := e.running(); p != nil {
		e.SetState(environment.ProcessRunningState)
		return nil
	}
	if e.adoptExternal() {
		return nil
	}
	e.startMu.Lock()
	defer e.startMu.Unlock()

	e.SetState(environment.ProcessStartingState)
	ok := false
	defer func() {
		if !ok {
			e.SetState(environment.ProcessStoppingState)
			e.SetState(environment.ProcessOfflineState)
		}
	}()

	if err := e.OnBeforeStart(ctx); err != nil {
		return err
	}
	if err := e.checkWorldFree(); err != nil {
		e.message(err.Error())
		return errors.WrapIf(err, "environment/native: cannot start the server")
	}
	path, args, err := e.command(ctx)
	if err != nil {
		e.message(err.Error())
		return errors.WrapIf(err, "environment/native: cannot start the server")
	}

	cfg := e.Config()
	limits := cfg.Limits()
	var memory int64
	if limits.MemoryLimit > 0 {
		memory = limits.BoundedMemoryLimit()
	}
	proc, err := e.host.Start(ProcessSpec{
		ServerID:    e.id,
		Path:        path,
		Args:        args,
		Dir:         e.dir,
		Home:        e.home,
		Env:         serverEnv(cfg.EnvironmentVariables()),
		MemoryLimit: memory,
		CPULimit:    limits.CpuLimit,
	})
	if err != nil {
		e.message("The server process could not be started: " + err.Error())
		return errors.WrapIf(err, "environment/native: failed to start the server process")
	}

	e.history.Reset()
	ok = true
	e.run(proc, time.Now(), false)
	go e.readOutput(proc.Output())
	return nil
}

// run keeps track of a process until it ends.
func (e *Environment) run(proc Process, startedAt time.Time, external bool) {
	done := make(chan struct{})
	e.mu.Lock()
	e.proc = proc
	e.done = done
	e.startedAt = startedAt
	e.exitCode, e.oomKilled = 0, false
	e.external, e.endLauncher = external, false
	e.mu.Unlock()

	pollCtx, stopPolling := context.WithCancel(context.Background())
	go e.pollResources(pollCtx, proc)
	go func() {
		code, oom, werr := proc.Wait()
		stopPolling()
		if werr != nil {
			e.log().WithField("error", werr).Warn("error while waiting for the server process")
		}
		e.mu.Lock()
		e.proc = nil
		e.exitCode, e.oomKilled = code, oom
		endLauncher := e.endLauncher
		e.mu.Unlock()
		if x, ok := proc.(ExternalProcess); ok && endLauncher {
			x.EndLauncher()
		}
		close(done)
		e.SetState(environment.ProcessOfflineState)
	}()
}

// serverEnv drops variables that only mean something inside a container.
func serverEnv(vars []string) []string {
	out := make([]string, 0, len(vars))
	for _, kv := range vars {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "TZ", "STARTUP":
			continue
		}
		out = append(out, kv)
	}
	return out
}

// output passes one line on to the console.
func (e *Environment) output(line []byte) {
	e.history.Add(string(line))
	e.logCallbackMx.Lock()
	cb := e.logCallback
	e.logCallbackMx.Unlock()
	cb(line)
}

func (e *Environment) readOutput(r io.Reader) {
	err := system.ScanReader(r, e.output)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
		e.log().WithField("error", err).Debug("console output ended with an error")
	}
}

func (e *Environment) pollResources(ctx context.Context, proc Process) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var lastCPU time.Duration
	last := time.Now()
	if u, err := proc.Usage(); err == nil {
		lastCPU = u.CPUTime // a process that was taken over has used some already
	}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			u, err := proc.Usage()
			if err != nil {
				continue
			}
			var cpu float64
			if elapsed := now.Sub(last); elapsed > 0 && u.CPUTime >= lastCPU {
				cpu = float64(u.CPUTime-lastCPU) / float64(elapsed) * 100
			}
			lastCPU, last = u.CPUTime, now
			uptime, _ := e.Uptime(ctx)
			var limit uint64
			if l := e.Config().Limits(); l.MemoryLimit > 0 {
				limit = uint64(l.BoundedMemoryLimit()) //nolint:gosec // positive
			}
			e.Events().Publish(environment.ResourceEvent, environment.Stats{
				Memory:      u.Memory,
				MemoryLimit: limit,
				CpuAbsolute: cpu,
				Uptime:      uptime,
			})
		}
	}
}

// Stop asks the server to stop the way its egg says: by sending the stop
// command, or otherwise by ending the process. Windows has no signals to send
// a process, so every signal ends it. A server that was started outside the node is
// only asked to stop: if it cannot be asked, nothing happens to it.
func (e *Environment) Stop(ctx context.Context) error {
	e.mu.RLock()
	stop := e.meta.Stop
	e.mu.RUnlock()

	proc, _ := e.running()
	if proc == nil {
		e.SetState(environment.ProcessOfflineState)
		return nil
	}
	if e.External() {
		if stop.Type != remote.ProcessStopCommand || stop.Value == "" {
			stop.Value = "stop" // only Minecraft servers are taken over
		}
		if err := e.sendExternal(stop.Value); err != nil {
			return err
		}
		e.closeLauncherAfter()
		return nil
	}
	if e.State() != environment.ProcessOfflineState {
		e.SetState(environment.ProcessStoppingState)
	}
	if stop.Type == remote.ProcessStopCommand && stop.Value != "" {
		return e.SendCommand(stop.Value)
	}
	return e.kill()
}

// closeLauncherAfter marks an external server as stopped from here: the script that
// started it must not start it again.
func (e *Environment) closeLauncherAfter() {
	e.mu.Lock()
	e.endLauncher = e.external
	running := e.proc != nil
	e.mu.Unlock()
	if running {
		e.SetState(environment.ProcessStoppingState)
	}
}

func (e *Environment) kill() error {
	proc, _ := e.running()
	if proc == nil {
		return nil
	}
	return errors.WrapIf(proc.Kill(), "environment/native: failed to end the server process")
}

func (e *Environment) WaitForStop(ctx context.Context, duration time.Duration, terminate bool) error {
	_, done := e.running()
	if done == nil {
		e.SetState(environment.ProcessOfflineState)
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, duration)
	defer cancel()

	if err := e.Stop(tctx); err != nil {
		if !terminate || e.External() {
			return err
		}
		e.log().WithField("error", err).Warn("failed to stop the server, ending the process")
		return e.Terminate(ctx, "SIGKILL")
	}
	select {
	case <-done:
		return nil
	case <-tctx.Done():
		if !terminate {
			return tctx.Err()
		}
		e.log().WithField("duration", duration).Warn("server did not stop in time, ending the process")
		return e.Terminate(ctx, "SIGKILL")
	}
}

// Terminate ends the process and everything it started.
func (e *Environment) Terminate(ctx context.Context, _ string) error {
	_, done := e.running()
	if done == nil {
		e.SetState(environment.ProcessOfflineState)
		return nil
	}
	e.closeLauncherAfter()
	e.SetState(environment.ProcessStoppingState)
	if err := e.kill(); err != nil {
		return err
	}
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
		return errors.New("environment/native: the server process did not end")
	}
	e.SetState(environment.ProcessOfflineState)
	return nil
}

// Destroy ends the process and removes what the host created for the server
// (its account and home directory). The server's files are removed by the
// caller.
func (e *Environment) Destroy() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := e.Terminate(ctx, "SIGKILL"); err != nil {
		return err
	}
	return e.host.Remove(e.id, e.home)
}

// SendCommand writes a line to the server's console.
func (e *Environment) SendCommand(c string) error {
	if strings.ContainsFunc(c, func(r rune) bool {
		return (r < 0x20 && r != '\t') || r == 0x7f
	}) {
		return errors.New("environment/native: command contains control characters")
	}
	proc, _ := e.running()
	if proc == nil {
		return errors.Wrap(ErrNotRunning, "environment/native: cannot send command")
	}
	e.mu.RLock()
	stop := e.meta.Stop
	e.mu.RUnlock()
	if e.External() {
		return e.sendExternal(c)
	}
	if stop.Type == remote.ProcessStopCommand && c == stop.Value {
		e.SetState(environment.ProcessStoppingState)
	}
	nl := "\n"
	if e.windows {
		nl = "\r\n"
	}
	_, err := io.WriteString(proc.Stdin(), c+nl)
	return errors.Wrap(err, "environment/native: could not write to the server console")
}

// Readlog returns the last lines of console output.
func (e *Environment) Readlog(lines int) ([]string, error) {
	return e.history.Last(lines), nil
}

func (e *Environment) Uptime(context.Context) (int64, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.proc == nil {
		return 0, nil
	}
	return time.Since(e.startedAt).Milliseconds(), nil
}

// InSituUpdate applies changed limits to the running process.
func (e *Environment) InSituUpdate() error {
	proc, _ := e.running()
	if proc == nil {
		return nil
	}
	l := e.Config().Limits()
	var memory int64
	if l.MemoryLimit > 0 {
		memory = l.BoundedMemoryLimit()
	}
	return errors.WrapIf(proc.SetLimits(memory, l.CpuLimit), "environment/native: could not update limits")
}
