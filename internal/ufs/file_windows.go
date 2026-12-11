// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: Copyright (c) 2026 VAManager 2.0 contributors

//go:build windows

package ufs

import "os"

// Open flags. Windows has no equivalent for O_DIRECTORY, O_NOFOLLOW or
// O_LARGEFILE; they are zero so that code written for Unix keeps compiling
// and simply does not request them. Containment does not depend on them on
// Windows: every operation goes through an [os.Root].
const (
	O_RDONLY    = os.O_RDONLY
	O_WRONLY    = os.O_WRONLY
	O_RDWR      = os.O_RDWR
	O_APPEND    = os.O_APPEND
	O_CREATE    = os.O_CREATE
	O_EXCL      = os.O_EXCL
	O_SYNC      = os.O_SYNC
	O_TRUNC     = os.O_TRUNC
	O_DIRECTORY = 0
	O_NOFOLLOW  = 0
	O_CLOEXEC   = 0
	O_LARGEFILE = 0
)

// The *at flags only have meaning inside this package on Windows.
const (
	AT_SYMLINK_NOFOLLOW = 0x100
	AT_REMOVEDIR        = 0x200
	AT_EMPTY_PATH       = 0x1000
)
