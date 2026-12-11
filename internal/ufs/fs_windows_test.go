// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: Copyright (c) 2026 VAManager 2.0 contributors

//go:build windows

package ufs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// newTestFS returns a sandbox inside a temporary directory, next to a
// directory "outside" holding secret.txt that must never be reachable.
func newTestFS(t *testing.T) (*UnixFS, string, string) {
	t.Helper()
	tmp := t.TempDir()
	base := filepath.Join(tmp, "server")
	outside := filepath.Join(tmp, "outside")
	for _, d := range []string{base, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	fs, err := NewUnixFS(base, false)
	if err != nil {
		t.Fatal(err)
	}
	return fs, base, outside
}

func writeFile(t *testing.T, fs *UnixFS, name, data string) {
	t.Helper()
	f, err := fs.Touch(name, O_RDWR|O_TRUNC, 0o644)
	if err != nil {
		t.Fatalf("touch %s: %v", name, err)
	}
	if _, err := f.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, fs *UnixFS, name string) string {
	t.Helper()
	f, err := fs.Open(name)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWindowsReadWriteNested(t *testing.T) {
	fs, base, _ := newTestFS(t)

	writeFile(t, fs, "/world/region/r.0.0.mca", "chunk")
	if got := readFile(t, fs, "world/region/r.0.0.mca"); got != "chunk" {
		t.Fatalf("got %q", got)
	}
	// Backslashes and an absolute path inside the base path are accepted.
	if got := readFile(t, fs, filepath.Join(base, `world\region\r.0.0.mca`)); got != "chunk" {
		t.Fatalf("got %q", got)
	}
	b, err := os.ReadFile(filepath.Join(base, "world", "region", "r.0.0.mca"))
	if err != nil || string(b) != "chunk" {
		t.Fatalf("file not on disk where expected: %q %v", b, err)
	}
}

func TestWindowsTraversalIsRefused(t *testing.T) {
	fs, base, outside := newTestFS(t)

	// A path that climbs above the sandbox root is refused, as on Linux.
	for _, p := range []string{"../outside/secret.txt", "/some/../foo/../../test.txt", `..\outside\x`} {
		if _, err := fs.Touch(p, O_RDWR, 0o644); !errors.Is(err, ErrBadPathResolution) {
			t.Errorf("Touch(%q): got %v, want ErrBadPathResolution", p, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "secret.txt")); string(b) != "secret" {
		t.Fatal("file outside the sandbox was changed")
	}

	// ".." that stays inside is fine.
	writeFile(t, fs, "a/../b.txt", "b")
	if _, err := os.Stat(filepath.Join(base, "b.txt")); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsRejectsDangerousNames(t *testing.T) {
	fs, _, outside := newTestFS(t)

	bad := []string{
		filepath.Join(outside, "secret.txt"), // absolute path outside
		`C:\Windows\win.ini`,
		`\\server\share\file`,
		"file.txt:stream", // alternate data stream
		"world/NUL",       // device names
		"con.txt",
		"COM1",
		"lpt9.log",
		"dir. /x", // trailing dot/space are rewritten by Windows
		".. /x",
		"name.",
		"a*b",
		"a?b",
	}
	for _, p := range bad {
		if _, err := fs.Touch(p, O_RDWR, 0o644); !errors.Is(err, ErrBadPathResolution) {
			t.Errorf("Touch(%q): got %v, want ErrBadPathResolution", p, err)
		}
		if _, err := fs.Stat(p); !errors.Is(err, ErrBadPathResolution) {
			t.Errorf("Stat(%q): got %v, want ErrBadPathResolution", p, err)
		}
	}

	// Names that merely contain a reserved word are fine.
	writeFile(t, fs, "console.log", "ok")
	writeFile(t, fs, "nul-test/connect.txt", "ok")
}

func TestWindowsSymlinkCannotEscape(t *testing.T) {
	fs, base, outside := newTestFS(t)

	if err := os.Symlink(outside, filepath.Join(base, "link")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if _, err := fs.Open("link/secret.txt"); err == nil {
		t.Fatal("opened a file through a link that leads outside the sandbox")
	}
	if _, err := fs.Touch("link/new.txt", O_RDWR, 0o644); err == nil {
		t.Fatal("created a file through a link that leads outside the sandbox")
	}
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); err == nil {
		t.Fatal("file was created outside the sandbox")
	}

	// Removing the link removes the link only.
	if err := fs.RemoveAll("link"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Fatalf("target of the link was removed: %v", err)
	}
}

func TestWindowsRemoveRoot(t *testing.T) {
	fs, _, _ := newTestFS(t)
	for _, p := range []string{"", "/", ".", "..", "../.."} {
		if err := fs.RemoveAll(p); !errors.Is(err, ErrBadPathResolution) {
			t.Errorf("RemoveAll(%q): got %v", p, err)
		}
		if err := fs.Remove(p); !errors.Is(err, ErrBadPathResolution) {
			t.Errorf("Remove(%q): got %v", p, err)
		}
	}
}

func TestWindowsRename(t *testing.T) {
	fs, _, _ := newTestFS(t)
	writeFile(t, fs, "a.txt", "a")
	writeFile(t, fs, "b.txt", "b")

	if err := fs.Rename("a.txt", "b.txt"); !errors.Is(err, ErrExist) {
		t.Fatalf("rename over an existing file: got %v", err)
	}
	// Missing parent directories of the destination are created.
	if err := fs.Rename("a.txt", "deep/er/a2.txt"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, fs, "deep/er/a2.txt"); got != "a" {
		t.Fatalf("got %q", got)
	}
	if _, err := fs.Stat("a.txt"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("source still exists: %v", err)
	}
	if err := fs.Rename("b.txt", "../../escaped.txt"); !errors.Is(err, ErrBadPathResolution) {
		t.Fatalf("rename out of the sandbox: got %v", err)
	}
}

func TestWindowsMkdirAllReportsCreated(t *testing.T) {
	fs, _, _ := newTestFS(t)
	if _, err := fs.MkdirAll("a", 0o755); err != nil {
		t.Fatal(err)
	}
	created, err := fs.MkdirAll("/a/b/c", 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(created, []string{"a/b", "a/b/c"}) {
		t.Fatalf("created = %v", created)
	}
	writeFile(t, fs, "file", "x")
	if _, err := fs.MkdirAll("file/sub", 0o755); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("MkdirAll below a file: got %v", err)
	}
}

func TestWindowsWalkDirat(t *testing.T) {
	fs, _, _ := newTestFS(t)
	writeFile(t, fs, "root/b.txt", "bb")
	writeFile(t, fs, "root/a/1.txt", "1")
	writeFile(t, fs, "root/a/2.txt", "22")

	dirfd, name, closeFd, err := fs.SafePath("root")
	defer closeFd()
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	var size int64
	err = fs.WalkDirat(dirfd, name, func(dirfd int, name, rel string, d DirEntry, err error) error {
		if err != nil {
			return err
		}
		seen = append(seen, rel)
		if d.Type().IsRegular() {
			// The handle passed to the callback must be usable.
			info, err := fs.Lstatat(dirfd, name)
			if err != nil {
				return err
			}
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".", "a", "a/1.txt", "a/2.txt", "b.txt"}
	if !slices.Equal(seen, want) {
		t.Fatalf("walked %v, want %v", seen, want)
	}
	if size != 5 {
		t.Fatalf("size = %d", size)
	}

	// Handles are released once the walk and the SafePath caller are done.
	closeFd()
	handleMu.RLock()
	n := len(handles)
	handleMu.RUnlock()
	if n != 0 {
		t.Fatalf("%d directory handles leaked", n)
	}
}

func TestWindowsReadDirSorted(t *testing.T) {
	fs, _, _ := newTestFS(t)
	for _, n := range []string{"c", "a", "b"} {
		writeFile(t, fs, "d/"+n, n)
	}
	got, err := ReadDirMap(fs, "d", func(e DirEntry) (string, error) { return e.Name(), nil })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("got %v", got)
	}
	if _, err := fs.ReadDir("d/a"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("ReadDir on a file: got %v", err)
	}
}

func TestWindowsQuotaRemoveAll(t *testing.T) {
	ufs, _, _ := newTestFS(t)
	fs := NewQuota(ufs, 0)
	writeFile(t, ufs, "keep.txt", "12345")
	writeFile(t, ufs, "dir/a.txt", "123")
	writeFile(t, ufs, "dir/sub/b.txt", "1234567")
	if err := ufs.Chmod("dir/sub/b.txt", 0o444); err != nil {
		t.Fatal(err)
	}
	fs.SetUsage(15)

	if err := fs.RemoveAll("dir"); err != nil {
		t.Fatal(err)
	}
	if u := fs.Usage(); u != 5 {
		t.Fatalf("usage = %d, want 5", u)
	}
	if _, err := fs.Stat("dir"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("dir still exists: %v", err)
	}
	if err := fs.Remove("keep.txt"); err != nil {
		t.Fatal(err)
	}
	if u := fs.Usage(); u != 0 {
		t.Fatalf("usage = %d, want 0", u)
	}
}

func TestWindowsRemoveContents(t *testing.T) {
	fs, base, _ := newTestFS(t)
	writeFile(t, fs, "x/1", "1")
	writeFile(t, fs, "x/y/2", "2")
	if err := fs.RemoveContents("x"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(base, "x"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("x not emptied: %v %v", entries, err)
	}
}

func TestWindowsFileSymlinkCannotEscape(t *testing.T) {
	fs, base, outside := newTestFS(t)

	secret := filepath.Join(outside, "secret.txt")
	if err := os.Symlink(secret, filepath.Join(base, "file-link")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "missing.txt"), filepath.Join(base, "missing-link")); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"file-link", "missing-link"} {
		f, err := fs.Touch(name, O_RDWR|O_TRUNC, 0o644)
		if err == nil {
			_, _ = f.Write([]byte("pwned"))
			_ = f.Close()
			t.Errorf("Touch(%q) opened a file outside the sandbox", name)
		} else if !errors.Is(err, ErrBadPathResolution) {
			t.Errorf("Touch(%q): got %v, want ErrBadPathResolution", name, err)
		}
		if _, err := fs.Open(name); err == nil {
			t.Errorf("Open(%q) opened a file outside the sandbox", name)
		}
	}
	if b, _ := os.ReadFile(secret); string(b) != "secret" {
		t.Fatalf("file outside the sandbox was changed: %q", b)
	}
	if _, err := os.Lstat(filepath.Join(outside, "missing.txt")); err == nil {
		t.Fatal("file was created outside the sandbox")
	}
}

func TestWindowsDeleteThroughDirectoryLinkIsRefused(t *testing.T) {
	fs, base, outside := newTestFS(t)
	if err := os.Symlink(outside, filepath.Join(base, "dl")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if err := fs.Remove("dl/secret.txt"); !refused(err) {
		t.Errorf("Remove: got %v", err)
	}
	if err := fs.RemoveAll("dl/secret.txt"); !errors.Is(err, ErrBadPathResolution) {
		t.Errorf("RemoveAll: got %v", err)
	}
	if err := fs.RemoveContents("dl"); !refused(err) {
		t.Errorf("RemoveContents: got %v", err)
	}
	if err := fs.Rename("dl/secret.txt", "stolen.txt"); !refused(err) {
		t.Errorf("Rename: got %v", err)
	}
	if err := fs.Chmod("dl/secret.txt", 0o444); !refused(err) {
		t.Errorf("Chmod: got %v", err)
	}
	if _, err := fs.Lstat("dl/secret.txt"); !refused(err) {
		t.Errorf("Lstat: got %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Fatalf("file outside the sandbox is gone: %v", err)
	}
	// Removing the link itself is fine and leaves the target alone.
	if err := fs.RemoveAll("dl"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Fatalf("file outside the sandbox is gone: %v", err)
	}
}

// refused reports whether err is one of the errors used to refuse a path
// that leads out of the sandbox.
func refused(err error) bool {
	return errors.Is(err, ErrBadPathResolution) || errors.Is(err, ErrNotDirectory)
}
