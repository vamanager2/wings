// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: Copyright (c) 2026 VAManager 2.0 contributors

//go:build windows

package ufs

import (
	"errors"
	"syscall"
)

// Windows error codes that have no portable io/fs equivalent.
const (
	errorDirectory     = syscall.Errno(267)  // ERROR_DIRECTORY: the directory name is invalid
	errorNotSameDevice = syscall.Errno(17)   // ERROR_NOT_SAME_DEVICE
	errorCantResolve   = syscall.Errno(1921) // ERROR_CANT_RESOLVE_FILENAME (link loop)
)

// errnoToPathError converts a Windows error code into a proper path error,
// using the same error values as the Unix implementation.
func errnoToPathError(err syscall.Errno, op, path string) error {
	var target error
	switch {
	case errors.Is(err, ErrExist):
		target = ErrExist
	case errors.Is(err, ErrNotExist):
		target = ErrNotExist
	case errors.Is(err, ErrPermission):
		target = ErrPermission
	case err == errorDirectory:
		target = ErrNotDirectory
	case err == errorNotSameDevice, err == errorCantResolve:
		target = ErrBadPathResolution
	default:
		target = err
	}
	return &PathError{Op: op, Path: path, Err: target}
}
