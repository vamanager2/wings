// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: Copyright (c) 2026 VAManager 2.0 contributors

//go:build windows

package ufs

import (
	iofs "io/fs"
	"path"
)

type WalkDiratFunc func(dirfd int, name, relative string, d DirEntry, err error) error

// WalkDirat walks the tree at name inside the directory dirfd, in lexical
// order, without following links. fn receives a handle to the parent
// directory of each entry; the handle is only valid during the call.
func (fs *UnixFS) WalkDirat(dirfd int, name string, fn WalkDiratFunc) error {
	info, err := fs.Lstatat(dirfd, name)
	if err != nil {
		err = fn(dirfd, name, ".", nil, err)
	} else {
		err = fs.walkDirAt(dirfd, name, ".", iofs.FileInfoToDirEntry(info), fn)
	}
	if err == SkipDir || err == SkipAll {
		return nil
	}
	return err
}

func (fs *UnixFS) walkDirAt(parentfd int, name, relative string, d DirEntry, fn WalkDiratFunc) error {
	if err := fn(parentfd, name, relative, d, nil); err != nil || !d.IsDir() {
		if err == SkipDir && d.IsDir() {
			err = nil
		}
		return err
	}

	parent, err := lookupHandle(parentfd)
	if err != nil {
		return fn(parentfd, name, relative, d, err)
	}
	dirRel, err := parent.join(name)
	if err != nil {
		return fn(parentfd, name, relative, d, err)
	}

	dirfd := registerHandle(&dirHandle{root: parent.root, base: parent.base, rel: dirRel})
	defer releaseHandle(dirfd)

	entries, err := readDirSorted(parent.root, parent.base, dirRel)
	if err != nil {
		if err = fn(dirfd, name, relative, d, err); err != nil {
			if err == SkipDir {
				err = nil
			}
			return err
		}
	}

	for _, d1 := range entries {
		rel := d1.Name()
		if relative != "." {
			rel = path.Join(relative, d1.Name())
		}
		if err := fs.walkDirAt(dirfd, d1.Name(), rel, d1, fn); err != nil {
			if err == SkipDir {
				break
			}
			return err
		}
	}
	return nil
}

// openableEntry is a DirEntry that can open its file, as the entries of the Unix
// ReadDirMap can: the file manager reads the start of each file to tell its type.
type openableEntry struct {
	DirEntry
	fs   *UnixFS
	path string
}

func (e openableEntry) Open() (File, error) { return e.fs.Open(e.path) }

// ReadDirMap reads the directory at dir and maps each entry with fn.
func ReadDirMap[T any](fs *UnixFS, dir string, fn func(DirEntry) (T, error)) ([]T, error) {
	entries, err := fs.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]T, len(entries))
	for i, e := range entries {
		v, err := fn(openableEntry{DirEntry: e, fs: fs, path: path.Join(dir, e.Name())})
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
