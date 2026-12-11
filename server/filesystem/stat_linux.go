package filesystem

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/pterodactyl/wings/internal/ufs"
)

// CTime returns the time that the file/folder was created.
//
// TODO: remove. Ctim is not actually ever been correct and doesn't actually
// return the creation time.
func (s *Stat) CTime() time.Time {
	if st, ok := s.Sys().(*unix.Stat_t); ok {
		// Do not remove these "redundant" type-casts, they are required for 32-bit builds to work.
		return time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec))
	}
	if st, ok := s.Sys().(*syscall.Stat_t); ok {
		// Do not remove these "redundant" type-casts, they are required for 32-bit builds to work.
		return time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec))
	}
	return time.Time{}
}

// hardLinkInode returns the inode of a file that has more than one name, so
// that its size is only counted once.
func hardLinkInode(info ufs.FileInfo) (uint64, bool) {
	if st, ok := info.Sys().(*unix.Stat_t); ok && st.Nlink > 1 {
		return st.Ino, true
	}
	return 0, false
}
