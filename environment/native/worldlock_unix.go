//go:build unix

package native

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// findLockHolder returns the process holding a lock on the file (Java's
// FileChannel.tryLock is an fcntl lock here), or nil if it is not locked.
func findLockHolder(path string) (*LockHolder, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	lk := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	if err := unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lk); err != nil {
		return nil, err
	}
	if lk.Type == unix.F_UNLCK {
		return nil, nil
	}
	h := &LockHolder{PID: int(lk.Pid)}
	if b, err := os.ReadFile("/proc/" + strconv.Itoa(h.PID) + "/comm"); err == nil {
		h.Name = strings.TrimSpace(string(b))
	}
	return h, nil
}
