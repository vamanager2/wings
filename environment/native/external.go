package native

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"emperror.dev/errors"

	"github.com/pterodactyl/wings/environment"
)

// A server's files on a native node are an ordinary folder, so people also start the
// server from a terminal in that folder (a start.bat, say). The node takes such a
// process over: it shows its state, its console (from logs/latest.log) and its
// resource use, and sends commands over RCON, because the process's own input belongs
// to its terminal. The node did not start the process, so it does not limit it, does
// not stop it when the node stops, and does not start it again when it ends.

const (
	// externalLog is where a Minecraft server writes its console output.
	externalLog = "logs/latest.log"
	// maxLogLine is where a log line without an end is cut.
	maxLogLine = 64 << 10
	// startupGrace is how long an external server can count as starting. The line that
	// says it has started may be in an older log: Minecraft starts a new one each day.
	startupGrace = 10 * time.Minute
	// lockSettle is how long session.lock is left alone after a server wrote it:
	// Minecraft writes it just before it locks it, and must win that lock.
	lockSettle = 3 * time.Second
	// lockRecheck is how often session.lock is tested when it has not changed.
	lockRecheck = time.Minute
	// commandTimeout limits one command sent over RCON.
	commandTimeout = 5 * time.Second
)

// externalInterval is how often an external process's log is read.
var externalInterval = 500 * time.Millisecond

// ErrExternalConsole is returned for a command to a server that was started outside
// the node and cannot be reached over RCON.
var ErrExternalConsole = errors.Sentinel("the server was started outside VAManager and does not accept commands from it")

// ExternalProcess is a server process the node did not start.
type ExternalProcess interface {
	Process
	Started() time.Time
	// EndLauncher closes the script that started the process, if a script did: many
	// start scripts start the server again whenever it stops.
	EndLauncher()
}

func isJava(name string) bool {
	switch strings.TrimSuffix(strings.ToLower(name), ".exe") {
	case "java", "javaw":
		return true
	}
	return false
}

// External reports whether the running server was started outside the node.
func (e *Environment) External() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.proc != nil && e.external
}

// WasExternal reports whether the last server process, running or not, was started
// outside the node.
func (e *Environment) WasExternal() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.external
}

// Watch looks for a server started outside the node until ctx ends.
func (e *Environment) Watch(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if e.State() == environment.ProcessOfflineState && e.lockChanged() {
				e.adoptExternal()
			}
		}
	}
}

// lockChanged reports whether it is time to test the world's session.lock again.
// Testing takes the lock for an instant, which could make a server that is just
// starting believe its world is in use, so it is only done once a server has had time
// to take the lock, and otherwise rarely.
func (e *Environment) lockChanged() bool {
	p := worldLock(e.dir)
	if p == "" {
		return false
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return false
	}
	now, mod := time.Now(), fi.ModTime()
	if age := now.Sub(mod); age >= 0 && age < lockSettle {
		return false
	}
	e.lockMu.Lock()
	defer e.lockMu.Unlock()
	if mod.Equal(e.lockSeen) && now.Sub(e.lockTested) < lockRecheck {
		return false
	}
	e.lockSeen, e.lockTested = mod, now
	return true
}

// adoptExternal takes over a server that already runs from this server's folder, and
// reports whether there is one.
func (e *Environment) adoptExternal() bool {
	e.startMu.Lock()
	defer e.startMu.Unlock()
	if p, _ := e.running(); p != nil {
		return true
	}
	lock := worldLock(e.dir)
	if lock == "" || !insideDir(e.dir, lock) {
		return false
	}
	holder, err := findLockHolder(lock)
	if err != nil || holder == nil || holder.PID <= 0 || !isJava(holder.Name) {
		return false
	}
	proc, err := openExternal(holder.PID, holder.Started)
	if err != nil {
		e.log().WithField("error", err).WithField("holder", holder.String()).
			Warn("a server runs outside VAManager, but it could not be taken over")
		return false
	}
	e.log().WithField("holder", holder.String()).Info("found the server running outside VAManager")

	e.history.Reset()
	e.SetState(environment.ProcessStartingState)
	e.run(proc, proc.Started(), true)
	e.message("The server was started outside VAManager: " + holder.String() + ". This is its log.")
	tail := &logTail{dir: e.dir, since: proc.Started()}
	first := tail.read()
	started := time.Since(proc.Started()) > startupGrace || !tail.found
	for _, l := range first {
		started = started || (e.startedLine != nil && e.startedLine(l))
	}
	// Only the end of a long log is worth showing.
	if n := len(first) - consoleHistory; n > 0 {
		first = first[n:]
	}
	for _, l := range first {
		e.output(l)
	}
	if started {
		e.setRunning(proc)
	}
	_, done := e.running()
	if done != nil {
		go e.follow(proc, done, tail)
	}
	return true
}

// setRunning marks a starting process as running, unless it ended meanwhile.
func (e *Environment) setRunning(proc Process) {
	if p, _ := e.running(); p == proc && e.State() == environment.ProcessStartingState {
		e.SetState(environment.ProcessRunningState)
	}
}

// follow passes on new log lines until the process ends.
func (e *Environment) follow(proc ExternalProcess, done chan struct{}, tail *logTail) {
	t := time.NewTicker(externalInterval)
	defer t.Stop()
	for {
		ended := false
		select {
		case <-done:
			ended = true
		case <-t.C:
		}
		for _, l := range tail.read() {
			e.output(l)
		}
		if ended {
			return
		}
		if time.Since(proc.Started()) > startupGrace {
			e.setRunning(proc)
		}
	}
}

// sendExternal runs a console command over RCON and shows its answer.
func (e *Environment) sendExternal(command string) error {
	if e.remoteCommand == nil {
		return ErrExternalConsole
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	reply, err := e.remoteCommand(ctx, command)
	e.mu.RLock()
	stop := e.meta.Stop.Value
	e.mu.RUnlock()
	if command == stop && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)) {
		return nil // it stopped before it answered
	}
	if err != nil {
		e.message("The command was not sent: " + err.Error())
		return errors.WrapIf(err, "environment/native: could not send the command")
	}
	for _, l := range strings.Split(strings.TrimSpace(reply), "\n") {
		if l = strings.TrimRight(l, "\r"); l != "" {
			e.output([]byte(l))
		}
	}
	return nil
}

// insideDir reports whether p, with every link followed, is inside dir. The server's
// owner controls the files: a link must not lead to another server's world.
func insideDir(dir, p string) bool {
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(d, r)
	return err == nil && filepath.IsLocal(rel)
}

// logTail reads the lines added to a server's log. The file is opened for each read
// and closed again, so that the server can replace it.
type logTail struct {
	dir     string
	since   time.Time // when the process started: an older log is not its log
	found   bool
	file    os.FileInfo
	offset  int64
	partial []byte
}

func (t *logTail) read() [][]byte {
	// OpenInRoot does not follow links out of the server's files.
	f, err := os.OpenInRoot(t.dir, filepath.FromSlash(externalLog))
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	if !t.found && fi.ModTime().Before(t.since.Add(-2*time.Second)) {
		return nil
	}
	if t.found && (!os.SameFile(t.file, fi) || fi.Size() < t.offset) {
		t.offset, t.partial = 0, nil
	}
	t.found, t.file = true, fi
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return nil
	}
	var lines [][]byte
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		b, err := r.ReadSlice('\n')
		t.offset += int64(len(b))
		// The rest of an overlong line is dropped.
		t.partial = append(t.partial, b[:min(len(b), maxLogLine-len(t.partial))]...)
		if err == nil {
			lines = append(lines, bytes.TrimRight(t.partial, "\r\n"))
			t.partial = nil
			continue
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return lines
		}
	}
}
