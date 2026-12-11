// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: Copyright (c) 2026 VAManager 2.0 contributors

//go:build windows

package ufs

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// os.Root refuses paths and directory links that leave the root, but it is
// not relied on alone: every file and directory that is opened is checked
// again by asking Windows where the open handle really is. This is the same
// second check the Unix implementation does after openat.

// finalPathOf returns the real, fully resolved path of an open file.
func finalPathOf(f *os.File) (string, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	if int(n) > len(buf) {
		buf = make([]uint16, n)
		if n, err = windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0); err != nil {
			return "", err
		}
	}
	return windows.UTF16ToString(buf[:n]), nil
}

// finalPathOfDir returns the real, fully resolved path of a directory.
func finalPathOfDir(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return finalPathOf(f)
}

// isInside reports whether p is base or below it. Windows paths are compared
// without regard to case.
func isInside(p, base string) bool {
	p = strings.TrimRight(p, `\`)
	base = strings.TrimRight(base, `\`)
	if strings.EqualFold(p, base) {
		return true
	}
	return len(p) > len(base) && strings.EqualFold(p[:len(base)], base) && p[len(base)] == '\\'
}

// verifyOpened returns ErrBadPathResolution if the open file f is not inside
// the sandbox whose real path is base.
func verifyOpened(f *os.File, base, rel string) error {
	p, err := finalPathOf(f)
	if err != nil {
		return ensurePathError(err, "verify", rel)
	}
	if !isInside(p, base) {
		return &PathError{Op: "verify", Path: rel, Err: ErrBadPathResolution}
	}
	return nil
}

// isLink reports whether the entry is a symbolic link or another reparse
// point (such as a junction), which Go reports as irregular.
func isLink(info FileInfo) bool {
	return info.Mode()&(ModeSymlink|ModeIrregular) != 0
}

// checkLink makes sure that, if rel is a link, it leads to something that
// exists inside the sandbox. A dangling link is refused as well, so nothing
// can be created outside the sandbox through it.
func checkLink(r *os.Root, base, rel string) error {
	info, err := r.Lstat(rel)
	if err != nil || !isLink(info) {
		return nil
	}
	f, err := r.Open(rel)
	if err != nil {
		return &PathError{Op: "resolve", Path: rel, Err: ErrBadPathResolution}
	}
	defer f.Close()
	return verifyOpened(f, base, rel)
}
