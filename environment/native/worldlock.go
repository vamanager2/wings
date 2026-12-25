package native

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LockHolder is a process that has a server's world open.
type LockHolder struct {
	PID  int
	Name string // the program, such as java.exe; empty if unknown
	// Started is when the process started; zero if unknown.
	Started time.Time
}

func (h LockHolder) String() string {
	switch {
	case h.PID > 0 && h.Name != "":
		return fmt.Sprintf("%s (PID %d)", h.Name, h.PID)
	case h.PID > 0:
		return fmt.Sprintf("PID %d", h.PID)
	case h.Name != "":
		return h.Name
	}
	return "another program"
}

// worldLock returns the session.lock of the server's world, or "" when the
// server has none (it is not a Minecraft server, or it never ran).
//
// A Minecraft server holds a lock on this file for as long as it runs. On a
// native node the server's files are an ordinary folder, so a copy started by
// hand from that folder (a start.bat, say) can hold the world while the node
// thinks the server is offline; starting it from the panel then fails deep in
// Minecraft with "another process has locked a portion of the file".
func worldLock(dir string) string {
	level := "world"
	if b, err := os.ReadFile(filepath.Join(dir, "server.properties")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "level-name"); ok {
				v = strings.TrimSpace(v)
				if v, ok = strings.CutPrefix(v, "="); ok {
					if v = strings.TrimSpace(v); v != "" {
						level = v
					}
				}
				break
			}
		}
	}
	p := filepath.Join(dir, filepath.FromSlash(level), "session.lock")
	// level-name is the server owner's text: stay inside the server's files.
	if rel, err := filepath.Rel(dir, p); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return p
}

// checkWorldFree returns an error for the console when another process has the
// server's world open. A failure to check does not stop the server starting.
func (e *Environment) checkWorldFree() error {
	p := worldLock(e.dir)
	if p == "" {
		return nil
	}
	holder, err := findLockHolder(p)
	if err != nil {
		e.log().WithField("error", err).Debug("could not check whether the world is in use")
		return nil
	}
	if holder == nil {
		return nil
	}
	rel, _ := filepath.Rel(e.dir, p)
	return fmt.Errorf("the server is already running outside VAManager: %s has %s open. "+
		"Stop that copy first (type stop in its window, or close it), then start the server here",
		holder, filepath.ToSlash(rel))
}
