// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: Copyright (c) 2026 VAManager 2.0 contributors

//go:build windows

package ufs

func (fs *Quota) removeAll(path string) error {
	return fs.removeAllWith(path, func(s FileInfo) { fs.Add(-freedBy(s)) })
}

// freedBy returns the number of bytes removing the entry described by s
// frees. Only regular files count towards the usage.
func freedBy(s FileInfo) int64 {
	if !s.Mode().IsRegular() {
		return 0
	}
	return s.Size()
}
