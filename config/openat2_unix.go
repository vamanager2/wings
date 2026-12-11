//go:build !windows

package config

import (
	"github.com/apex/log"
	"golang.org/x/sys/unix"
)

// probeOpenat2 reports whether the kernel supports the openat2 syscall.
func probeOpenat2() bool {
	fd, err := unix.Openat2(unix.AT_FDCWD, "/", &unix.OpenHow{})
	if err != nil {
		log.WithError(err).Warn("error occurred while checking for openat2 support, falling back to openat")
		return false
	}
	_ = unix.Close(fd)
	return true
}
