// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: Copyright (c) 2024 Matthew Penner

//go:build unix

package ufs

import "golang.org/x/sys/unix"

func (fs *Quota) removeAll(path string) error {
	return removeAll(fs, path)
}

func (fs *Quota) unlinkat(dirfd int, name string, flags int) error {
	if flags == 0 {
		s, err := fs.Lstatat(dirfd, name)
		if err == nil {
			fs.Add(-freedBy(s))
		}
	}
	return fs.UnixFS.unlinkat(dirfd, name, flags)
}

// freedBy returns the number of bytes removing the name described by s frees.
// Only regular files count towards the usage. A file with other names (hard
// links) keeps its data and is only counted once, so removing one of several
// names frees nothing.
func freedBy(s FileInfo) int64 {
	if !s.Mode().IsRegular() {
		return 0
	}
	if st, ok := s.Sys().(*unix.Stat_t); ok && st.Nlink > 1 {
		return 0
	}
	return s.Size()
}
