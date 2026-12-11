//go:build !windows

package cmd

import "syscall"

// connectionLimits returns the number of connections the HTTP and SFTP servers
// may each have open at once. Every connection uses a file descriptor, so the
// limits are based on the open file limit for the process, leaving room for
// everything else Wings does. Raise the open file limit to allow more.
func connectionLimits() (int, int) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return 3072, 1024
	}
	limit := rl.Cur
	if limit > 1<<20 {
		limit = 1 << 20
	}
	available := int(limit) - 1024
	if available < int(limit)/2 {
		available = int(limit) / 2
	}
	return available * 3 / 4, available / 4
}
