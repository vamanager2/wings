// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: Copyright (c) 2026 VAManager 2.0 contributors

//go:build windows

package ufs

import (
	"errors"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// UnixFS is the Windows implementation of the sandboxed server filesystem. The
// name is kept so that callers are identical on every platform.
//
// Every operation runs through an [os.Root] opened on the base path. os.Root
// resolves each path component relative to an open directory handle and
// refuses any component, symlink or junction that would lead outside the
// base path, which gives the same guarantee openat2(RESOLVE_BENEATH) gives
// on Linux.
//
// The Unix implementation hands callers directory file descriptors (dirfd).
// Here a dirfd is a handle into a table of open directories: an os.Root plus
// the directory's path relative to the base path.
type UnixFS struct {
	basePath string
}

// NewUnixFS creates a new sandboxed filesystem rooted at basePath. The second
// argument (openat2 support) has no meaning on Windows and is ignored.
func NewUnixFS(basePath string, _ bool) (*UnixFS, error) {
	return &UnixFS{basePath: filepath.Clean(basePath)}, nil
}

// BasePath returns the base path of the sandbox.
func (fs *UnixFS) BasePath() string {
	return fs.basePath
}

// Close is a no-op; every operation opens and closes its own handles.
func (fs *UnixFS) Close() error {
	return nil
}

// dirHandle is what a dirfd refers to on Windows.
type dirHandle struct {
	root *os.Root
	// base is the real, fully resolved path of the sandbox root.
	base string
	// rel is the directory, relative to the base path, slash-separated; "."
	// is the base path itself.
	rel string
}

// join returns the path of name inside the directory, relative to the base
// path.
func (h *dirHandle) join(name string) (string, error) {
	var p string
	switch {
	case name == "" || name == ".":
		p = h.rel
	case h.rel == ".":
		p = name
	default:
		p = h.rel + "/" + name
	}
	return cleanRelative(p)
}

var (
	handleMu   sync.RWMutex
	handles    = map[int]*dirHandle{}
	nextHandle = 3
)

func registerHandle(h *dirHandle) int {
	handleMu.Lock()
	defer handleMu.Unlock()
	nextHandle++
	handles[nextHandle] = h
	return nextHandle
}

func releaseHandle(fd int) {
	handleMu.Lock()
	delete(handles, fd)
	handleMu.Unlock()
}

func lookupHandle(fd int) (*dirHandle, error) {
	handleMu.RLock()
	h, ok := handles[fd]
	handleMu.RUnlock()
	if !ok {
		return nil, ErrClosed
	}
	return h, nil
}

// at resolves (dirfd, name) to an open root and a path relative to it.
func at(dirfd int, name string) (*os.Root, string, error) {
	h, p, err := atHandle(dirfd, name)
	if err != nil {
		return nil, "", err
	}
	return h.root, p, nil
}

// atHandle is like at but returns the directory handle.
func atHandle(dirfd int, name string) (*dirHandle, string, error) {
	h, err := lookupHandle(dirfd)
	if err != nil {
		return nil, "", &PathError{Op: "at", Path: name, Err: err}
	}
	p, err := h.join(name)
	if err != nil {
		return nil, "", err
	}
	return h, p, nil
}

// cleanRelative cleans a slash-separated path relative to the base path and
// rejects anything that leaves it or that Windows would reinterpret.
func cleanRelative(p string) (string, error) {
	p = strings.ReplaceAll(p, `\`, "/")
	// A leading slash means the root of the sandbox, as on Linux. A path that
	// climbs above the root is refused, not clamped.
	r := pathpkg.Clean(strings.TrimLeft(p, "/"))
	if r == "." {
		return ".", nil
	}
	if r == ".." || strings.HasPrefix(r, "../") {
		return "", &PathError{Op: "safePath", Path: p, Err: ErrBadPathResolution}
	}
	for _, part := range strings.Split(r, "/") {
		if !safeComponent(part) {
			return "", &PathError{Op: "safePath", Path: p, Err: ErrBadPathResolution}
		}
	}
	return r, nil
}

// reservedNames are DOS device names. Windows maps them to devices in any
// directory and with any extension.
var reservedNames = []string{
	"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
	"COM0", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
	"COM¹", "COM²", "COM³",
	"LPT0", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
	"LPT¹", "LPT²", "LPT³",
}

// safeComponent reports whether a single path element can be used as-is.
// It rejects alternate data streams and drive letters (':'), names Windows
// silently rewrites (trailing dots or spaces, so ".. " cannot become ".."),
// characters Windows does not allow, and DOS device names.
func safeComponent(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, " ") {
		return false
	}
	if strings.ContainsAny(s, `:*?"<>|`) {
		return false
	}
	for _, c := range s {
		if c < 0x20 {
			return false
		}
	}
	base := s
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimRight(base, " ")
	return !slices.ContainsFunc(reservedNames, func(n string) bool { return strings.EqualFold(n, base) })
}

// unsafePath strips the base path from path if it is absolute and inside the
// base path, then cleans it. The result is slash-separated and relative to
// the base path ("." for the base path itself).
func (fs *UnixFS) unsafePath(path string) (string, error) {
	p := filepath.ToSlash(path)
	base := filepath.ToSlash(fs.basePath)
	switch {
	case len(p) >= len(base) && strings.EqualFold(p[:len(base)], base) &&
		(len(p) == len(base) || p[len(base)] == '/'):
		p = p[len(base):]
	case filepath.VolumeName(path) != "":
		// An absolute Windows path (C:\..., \\server\share) outside the base.
		return "", &PathError{Op: "safePath", Path: path, Err: ErrBadPathResolution}
	}
	r, err := cleanRelative(p)
	if err != nil {
		return "", &PathError{Op: "safePath", Path: path, Err: ErrBadPathResolution}
	}
	return r, nil
}

// openRoot opens the sandbox root and returns it with its real path.
func (fs *UnixFS) openRoot() (*os.Root, string, error) {
	base, err := finalPathOfDir(fs.basePath)
	if err != nil {
		return nil, "", convertErrorType(err)
	}
	r, err := os.OpenRoot(fs.basePath)
	if err != nil {
		return nil, "", convertErrorType(err)
	}
	return r, base, nil
}

// SafePath opens the parent directory of path inside the sandbox and returns
// a handle to it, the final path element, and a function that releases the
// handle. The caller must always call the returned function.
func (fs *UnixFS) SafePath(path string) (int, string, func(), error) {
	return fs.safePath(path)
}

func (fs *UnixFS) safePath(path string) (dirfd int, file string, closeFd func(), err error) {
	closeFd = func() {}

	name, err := fs.unsafePath(path)
	if err != nil {
		return 0, "", closeFd, err
	}
	root, base, err := fs.openRoot()
	if err != nil {
		return 0, "", closeFd, err
	}

	dir, file := pathpkg.Split(name)
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "."
	}
	if dir != "." {
		if err := checkDir(root, base, dir); err != nil {
			_ = root.Close()
			return 0, "", closeFd, err
		}
	}

	dirfd = registerHandle(&dirHandle{root: root, base: base, rel: dir})
	closeFd = func() {
		releaseHandle(dirfd)
		_ = root.Close()
	}
	return dirfd, file, closeFd, nil
}

// errPathEscapes is the text of the error os.Root returns when a path or a
// link inside it leads outside the root. The error value is not exported.
const errPathEscapes = "path escapes from parent"

// rootError converts an error from an os.Root operation into the error the
// Unix implementation returns: a *PathError with the path relative to the
// sandbox, and ErrBadPathResolution for anything that tried to leave it.
func rootError(err error, op, path string) error {
	return ensurePathError(rootCause(err), op, path)
}

// rootCause returns the underlying error of an os.Root operation, with an
// escape attempt reported as ErrBadPathResolution.
func rootCause(err error) error {
	inner := unwrapPathError(err)
	if inner != nil && inner.Error() == errPathEscapes {
		return ErrBadPathResolution
	}
	return inner
}

// checkDir makes sure dir exists, is a directory and really is inside the
// sandbox. A link that leads outside is reported as not a directory, which is
// what Linux reports for the same case (openat with O_DIRECTORY|O_NOFOLLOW).
func checkDir(r *os.Root, base, dir string) error {
	f, err := r.Open(dir)
	if err != nil {
		err = rootError(err, "openat", dir)
		if errors.Is(err, ErrBadPathResolution) {
			return &PathError{Op: "openat", Path: dir, Err: ErrNotDirectory}
		}
		return err
	}
	defer f.Close()
	if err := verifyOpened(f, base, dir); err != nil {
		return &PathError{Op: "openat", Path: dir, Err: ErrNotDirectory}
	}
	st, err := f.Stat()
	if err != nil {
		return rootError(err, "openat", dir)
	}
	if !st.IsDir() {
		return &PathError{Op: "openat", Path: dir, Err: ErrNotDirectory}
	}
	return nil
}

// unwrapPathError returns the error inside a PathError so that it can be
// re-wrapped with the path callers expect (relative to the base path).
func unwrapPathError(err error) error {
	var pErr *PathError
	if errors.As(err, &pErr) {
		return pErr.Err
	}
	return err
}

// do runs fn on the path of name relative to the sandbox root.
func (fs *UnixFS) do(op, name string, fn func(root *os.Root, rel string) error) error {
	return fs.doFollow(op, name, false, fn)
}

// doFollow is like do. With follow set, the operation follows a link in the
// final path element, so the link is first checked to stay inside the
// sandbox.
func (fs *UnixFS) doFollow(op, name string, follow bool, fn func(root *os.Root, rel string) error) error {
	dirfd, file, closeFd, err := fs.safePath(name)
	defer closeFd()
	if err != nil {
		return err
	}
	h, rel, err := atHandle(dirfd, file)
	if err != nil {
		return err
	}
	if follow {
		if err := checkLink(h.root, h.base, rel); err != nil {
			return err
		}
	}
	if err := fn(h.root, rel); err != nil {
		return rootError(err, op, rel)
	}
	return nil
}

func (fs *UnixFS) Chmod(name string, mode FileMode) error {
	return fs.doFollow("chmod", name, true, func(r *os.Root, rel string) error { return r.Chmod(rel, mode) })
}

func (fs *UnixFS) Chmodat(dirfd int, name string, mode FileMode) error {
	h, rel, err := atHandle(dirfd, name)
	if err != nil {
		return err
	}
	if err := checkLink(h.root, h.base, rel); err != nil {
		return err
	}
	r := h.root
	if err := r.Chmod(rel, mode); err != nil {
		return rootError(err, "chmodat", rel)
	}
	return nil
}

// Chown, Lchown, Chownat and Lchownat do nothing on Windows: files have no
// Unix owner, and access is controlled by the server folder's permissions.
func (fs *UnixFS) Chown(string, int, int) error         { return nil }
func (fs *UnixFS) Lchown(string, int, int) error        { return nil }
func (fs *UnixFS) Chownat(int, string, int, int) error  { return nil }
func (fs *UnixFS) Lchownat(int, string, int, int) error { return nil }

func (fs *UnixFS) Chtimes(name string, atime, mtime time.Time) error {
	return fs.doFollow("chtimes", name, true, func(r *os.Root, rel string) error { return r.Chtimes(rel, atime, mtime) })
}

func (fs *UnixFS) Chtimesat(dirfd int, name string, atime, mtime time.Time) error {
	h, rel, err := atHandle(dirfd, name)
	if err != nil {
		return err
	}
	if err := checkLink(h.root, h.base, rel); err != nil {
		return err
	}
	r := h.root
	if err := r.Chtimes(rel, atime, mtime); err != nil {
		return rootError(err, "chtimesat", rel)
	}
	return nil
}

func (fs *UnixFS) Create(name string) (File, error) {
	return fs.OpenFile(name, O_CREATE|O_WRONLY|O_TRUNC, 0o644)
}

func (fs *UnixFS) Mkdir(name string, mode FileMode) error {
	return fs.do("mkdir", name, func(r *os.Root, rel string) error { return r.Mkdir(rel, mode) })
}

func (fs *UnixFS) Mkdirat(dirfd int, name string, mode FileMode) error {
	r, rel, err := at(dirfd, name)
	if err != nil {
		return err
	}
	if err := r.Mkdir(rel, mode); err != nil {
		return rootError(err, "mkdirat", rel)
	}
	return nil
}

// MkdirAll creates a directory named path, along with any necessary parents,
// and returns the directories it created, shallowest first.
func (fs *UnixFS) MkdirAll(name string, mode FileMode) ([]string, error) {
	name, err := fs.unsafePath(name)
	if err != nil {
		return nil, err
	}
	return fs.mkdirAll(name, mode)
}

func (fs *UnixFS) Open(name string) (File, error) {
	return fs.OpenFile(name, O_RDONLY, 0)
}

func (fs *UnixFS) OpenFile(name string, flag int, mode FileMode) (File, error) {
	dirfd, file, closeFd, err := fs.safePath(name)
	defer closeFd()
	if err != nil {
		return nil, err
	}
	return fs.OpenFileat(dirfd, file, flag, mode)
}

// OpenFileat opens name inside the directory dirfd. The returned file stays
// valid after the directory handle is released.
func (fs *UnixFS) OpenFileat(dirfd int, name string, flag int, mode FileMode) (File, error) {
	h, rel, err := atHandle(dirfd, name)
	if err != nil {
		return nil, err
	}
	if err := checkLink(h.root, h.base, rel); err != nil {
		return nil, err
	}
	f, err := h.root.OpenFile(rel, flag, mode)
	if err != nil {
		return nil, rootError(err, "openat", rel)
	}
	if err := verifyOpened(f, h.base, rel); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (fs *UnixFS) ReadDir(path string) ([]DirEntry, error) {
	dirfd, file, closeFd, err := fs.safePath(path)
	defer closeFd()
	if err != nil {
		return nil, err
	}
	h, rel, err := atHandle(dirfd, file)
	if err != nil {
		return nil, err
	}
	return readDirSorted(h.root, h.base, rel)
}

// readDirSorted lists a directory in name order, without following links.
func readDirSorted(r *os.Root, base, rel string) ([]DirEntry, error) {
	f, err := r.Open(rel)
	if err != nil {
		return nil, rootError(err, "open", rel)
	}
	defer f.Close()
	if err := verifyOpened(f, base, rel); err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		return nil, rootError(err, "stat", rel)
	}
	if !st.IsDir() {
		return nil, &PathError{Op: "readdir", Path: rel, Err: ErrNotDirectory}
	}
	entries, err := f.ReadDir(-1)
	slices.SortFunc(entries, func(a, b DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	if err != nil {
		return entries, rootError(err, "readdir", rel)
	}
	return entries, nil
}

// RemoveStat removes the named file or empty directory and returns what it
// was.
func (fs *UnixFS) RemoveStat(name string) (FileInfo, error) {
	dirfd, file, closeFd, err := fs.safePath(name)
	defer closeFd()
	if err != nil {
		return nil, err
	}
	if file == "." {
		return nil, &PathError{Op: "remove", Path: name, Err: ErrBadPathResolution}
	}
	r, rel, err := at(dirfd, file)
	if err != nil {
		return nil, err
	}
	s, err := r.Lstat(rel)
	if err != nil {
		return nil, rootError(err, "lstat", rel)
	}
	if err := removeEntry(r, rel, s); err != nil {
		return s, rootError(err, "remove", rel)
	}
	return s, nil
}

func (fs *UnixFS) Remove(name string) error {
	_, err := fs.RemoveStat(name)
	return err
}

func (fs *UnixFS) RemoveAll(name string) error {
	name, err := fs.unsafePath(name)
	if err != nil {
		return err
	}
	if name == "." {
		return &PathError{Op: "removeall", Path: name, Err: ErrBadPathResolution}
	}
	return fs.removeAll(name)
}

func (fs *UnixFS) removeAll(name string) error {
	return fs.removeAllWith(name, nil)
}

// removeAllWith removes name and everything below it, calling removed for
// every entry removed. The parent directory is opened and checked through
// safePath first, like every other operation; os.Root alone is not relied on.
func (fs *UnixFS) removeAllWith(name string, removed func(FileInfo)) error {
	dirfd, file, closeFd, err := fs.safePath(name)
	defer closeFd()
	if err != nil {
		switch {
		case errors.Is(err, ErrNotExist):
			return nil
		case errors.Is(err, ErrNotDirectory):
			// As on Linux, removing through a parent that is not a usable
			// directory (such as a link out of the sandbox) is a bad path.
			return &PathError{Op: "removeall", Path: name, Err: ErrBadPathResolution}
		}
		return err
	}
	if file == "." {
		return &PathError{Op: "removeall", Path: name, Err: ErrBadPathResolution}
	}
	h, rel, err := atHandle(dirfd, file)
	if err != nil {
		return err
	}
	return removeAllIn(h.root, h.base, rel, removed)
}

// RemoveContents removes everything inside the named directory, but not the
// directory itself.
func (fs *UnixFS) RemoveContents(name string) error {
	dirfd, file, closeFd, err := fs.safePath(name)
	defer closeFd()
	if err != nil {
		return err
	}
	h, rel, err := atHandle(dirfd, file)
	if err != nil {
		return err
	}
	if rel != "." {
		if err := checkDir(h.root, h.base, rel); err != nil {
			return err
		}
	}
	entries, err := readDirSorted(h.root, h.base, rel)
	if err != nil {
		return err
	}
	var first error
	for _, e := range entries {
		child := e.Name()
		if rel != "." {
			child = rel + "/" + child
		}
		if err := removeAllIn(h.root, h.base, child, nil); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// removeEntry removes a single file, link or empty directory. A file with the
// read-only attribute is made writable first, as Windows refuses to delete it
// otherwise.
func removeEntry(r *os.Root, rel string, info FileInfo) error {
	err := r.Remove(rel)
	if err != nil && errors.Is(err, ErrPermission) && info != nil && info.Mode().Perm()&0o200 == 0 {
		if r.Chmod(rel, 0o666) == nil {
			err = r.Remove(rel)
		}
	}
	return err
}

// removeAllIn removes rel and everything below it. Links and junctions are
// removed, never followed. removed, if set, is called for every entry that
// was removed. It removes as much as it can and returns the first error.
func removeAllIn(r *os.Root, base, rel string, removed func(FileInfo)) error {
	info, err := r.Lstat(rel)
	if err != nil {
		if errors.Is(err, ErrNotExist) {
			return nil
		}
		return rootError(err, "removeall", rel)
	}

	var first error
	if info.IsDir() {
		entries, err := readDirSorted(r, base, rel)
		if err != nil {
			first = err
		}
		for _, e := range entries {
			if err := removeAllIn(r, base, rel+"/"+e.Name(), removed); err != nil && first == nil {
				first = err
			}
		}
	}
	if err := removeEntry(r, rel, info); err != nil {
		if !errors.Is(err, ErrNotExist) && first == nil {
			first = rootError(err, "removeall", rel)
		}
		return first
	}
	if removed != nil {
		removed(info)
	}
	return first
}

// Rename renames (moves) oldpath to newpath, creating missing parent
// directories of newpath. It fails if newpath already exists.
func (fs *UnixFS) Rename(oldpath, newpath string) error {
	if oldpath == newpath {
		return nil
	}

	olddirfd, oldname, closeFd, err := fs.safePath(oldpath)
	defer closeFd()
	if err != nil {
		return err
	}
	if oldname == "." {
		return &PathError{Op: "rename", Path: oldname, Err: ErrBadPathResolution}
	}
	if _, err := fs.Lstatat(olddirfd, oldname); err != nil {
		return err
	}

	newdirfd, newname, closeFd2, err, _ := fs.TouchPath(newpath)
	defer closeFd2()
	if err != nil {
		return err
	}
	if newname == "." {
		return &PathError{Op: "rename", Path: newname, Err: ErrBadPathResolution}
	}
	_, err = fs.Lstatat(newdirfd, newname)
	switch {
	case err == nil:
		return &PathError{Op: "rename", Path: newname, Err: ErrExist}
	case !errors.Is(err, ErrNotExist):
		return err
	}

	r, oldrel, err := at(olddirfd, oldname)
	if err != nil {
		return err
	}
	_, newrel, err := at(newdirfd, newname)
	if err != nil {
		return err
	}
	if err := r.Rename(oldrel, newrel); err != nil {
		return &LinkError{Op: "rename", Old: oldpath, New: newpath, Err: rootCause(err)}
	}
	return nil
}

// Stat returns information about the named file, following links that stay
// inside the sandbox.
func (fs *UnixFS) Stat(name string) (FileInfo, error) {
	var info FileInfo
	err := fs.doFollow("stat", name, true, func(r *os.Root, rel string) (err error) {
		info, err = r.Stat(rel)
		return err
	})
	return info, err
}

// Lstat returns information about the named file without following links.
func (fs *UnixFS) Lstat(name string) (FileInfo, error) {
	var info FileInfo
	err := fs.do("lstat", name, func(r *os.Root, rel string) (err error) {
		info, err = r.Lstat(rel)
		return err
	})
	return info, err
}

func (fs *UnixFS) Lstatat(dirfd int, name string) (FileInfo, error) {
	r, rel, err := at(dirfd, name)
	if err != nil {
		return nil, err
	}
	info, err := r.Lstat(rel)
	if err != nil {
		return nil, rootError(err, "lstatat", rel)
	}
	return info, nil
}

func (fs *UnixFS) Readlinkat(dirfd int, name string) (string, error) {
	r, rel, err := at(dirfd, name)
	if err != nil {
		return "", err
	}
	target, err := r.Readlink(rel)
	if err != nil {
		return "", rootError(err, "readlinkat", rel)
	}
	return target, nil
}

// Symlink creates newpath as a link to oldpath. Unlike on Unix, a link whose
// target is absolute or lies outside the sandbox is refused: on Windows the
// game server's own account must not be handed a path out of its folder.
// Operations through links are checked again when they are used.
func (fs *UnixFS) Symlink(oldpath, newpath string) error {
	dirfd, file, closeFd, err := fs.safePath(newpath)
	defer closeFd()
	if err != nil {
		return err
	}
	r, rel, err := at(dirfd, file)
	if err != nil {
		return err
	}
	target := filepath.ToSlash(oldpath)
	if filepath.IsAbs(oldpath) || filepath.VolumeName(oldpath) != "" || strings.HasPrefix(target, "/") {
		return &LinkError{Op: "symlink", Old: oldpath, New: newpath, Err: ErrBadPathResolution}
	}
	if _, err := cleanRelative(pathpkg.Join(pathpkg.Dir(rel), target)); err != nil {
		return &LinkError{Op: "symlink", Old: oldpath, New: newpath, Err: ErrBadPathResolution}
	}
	if err := r.Symlink(oldpath, rel); err != nil {
		return &LinkError{Op: "symlink", Old: oldpath, New: newpath, Err: rootCause(err)}
	}
	return nil
}

// Touch opens a file for reading and/or writing, creating it and any missing
// parent directories if needed. The file is only truncated if flag has
// O_TRUNC set.
func (fs *UnixFS) Touch(path string, flag int, mode FileMode) (File, error) {
	if flag&O_CREATE == 0 {
		flag |= O_CREATE
	}
	dirfd, name, closeFd, err, _ := fs.TouchPath(path)
	defer closeFd()
	if err != nil {
		return nil, err
	}
	return fs.OpenFileat(dirfd, name, flag, mode)
}

// TouchPath is like SafePath but creates missing parent directories. The
// boolean reports whether the parent directories already existed.
func (fs *UnixFS) TouchPath(path string) (int, string, func(), error, bool) {
	dirfd, name, closeFd, err := fs.safePath(path)
	switch {
	case err == nil:
		return dirfd, name, closeFd, nil, true
	case !errors.Is(err, ErrNotExist):
		return dirfd, name, closeFd, err, false
	}

	var pathErr *PathError
	if !errors.As(err, &pathErr) {
		return dirfd, name, closeFd, err, false
	}
	if _, err := fs.MkdirAll(pathErr.Path, 0o755); err != nil {
		return dirfd, name, closeFd, err, false
	}
	closeFd()

	dirfd, name, closeFd, err = fs.safePath(path)
	return dirfd, name, closeFd, err, false
}

// WalkDir walks the file tree rooted at root, calling fn for each file or
// directory in the tree, including root.
func (fs *UnixFS) WalkDir(root string, fn WalkDirFunc) error {
	return WalkDir(fs, root, fn)
}
