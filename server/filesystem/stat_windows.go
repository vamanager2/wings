package filesystem

import (
	"syscall"
	"time"

	"github.com/pterodactyl/wings/internal/ufs"
)

// CTime returns the time that the file/folder was created.
func (s *Stat) CTime() time.Time {
	if d, ok := s.Sys().(*syscall.Win32FileAttributeData); ok {
		return time.Unix(0, d.CreationTime.Nanoseconds())
	}
	return s.ModTime()
}

// hardLinkInode reports no hard links on Windows: the file information
// available from a directory walk does not include a link count, so every
// name is counted. Hard links are rare in server folders on Windows.
func hardLinkInode(ufs.FileInfo) (uint64, bool) {
	return 0, false
}
