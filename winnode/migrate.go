package winnode

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Moving a node from WSL to the native layout:
//
//  1. The installer runs the service once as the WSL node's account in "migrate-wsl"
//     mode (WSL distros belong to one Windows user, and the native service runs as
//     LocalSystem). It stops the node in the distro for good and exports
//     /etc/vamanager2 and /var/lib/vamanager2 to migrate\wsl-export.tar.
//  2. The installer unpacks the archive into %ProgramData%\VAManager2 (ImportWSLExport)
//     and records migrate\done.json. The distro stays, as a backup, until the node is
//     uninstalled with its data.
//
// The native node then starts with the same identity and configuration, so the Panel
// sees the same node, now on Windows.

// MigrationResult is what the migrate-wsl run leaves for the installer.
type MigrationResult struct {
	OK    bool   `json:"ok"`
	Empty bool   `json:"empty,omitempty"` // the distro had no node data
	Error string `json:"error,omitempty"`
}

func (p Paths) MigrationArchive() string { return filepath.Join(p.Migrate(), "wsl-export.tar") }
func (p Paths) MigrationResult() string  { return filepath.Join(p.Migrate(), "export-result.json") }
func (p Paths) MigrationDone() string    { return filepath.Join(p.Migrate(), "done.json") }

// NeedsWSLMigration reports whether a WSL-based node is installed whose data has not
// been moved over, and the native node is not set up yet.
func (p Paths) NeedsWSLMigration() bool {
	return fileExists(filepath.Join(p.Distro(), "ext4.vhdx")) && !fileExists(p.NodeConfig()) && !fileExists(p.MigrationDone())
}

func (p Paths) WriteMigrationResult(r MigrationResult) error {
	b, _ := json.MarshalIndent(r, "", "  ")
	return writeFileAtomic(p.MigrationResult(), append(b, '\n'), 0o644)
}

func (p Paths) ReadMigrationResult() (MigrationResult, error) {
	var r MigrationResult
	b, err := os.ReadFile(p.MigrationResult())
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

// MigrationReport is migrate\done.json.
type MigrationReport struct {
	At       time.Time `json:"at"`
	Files    int       `json:"files"`
	Warnings []string  `json:"warnings,omitempty"`
}

// MarkMigrated records that there is nothing (more) to move over.
func (p Paths) MarkMigrated(r MigrationReport) error {
	r.At = time.Now().UTC()
	b, _ := json.MarshalIndent(r, "", "  ")
	return writeFileAtomic(p.MigrationDone(), append(b, '\n'), 0o644)
}

// migrateTarget maps a path in the export (relative to the distro's /) to where the
// native node keeps it, relative to the base directory. ok is false for what is not
// carried over.
func migrateTarget(name string) (string, bool) {
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if rest, ok := strings.CutPrefix(name, "etc/vamanager2/"); ok {
		// The node's status is rewritten on start; the rest (config.yml, identity.key,
		// panel-url, relay.json) is the node's configuration.
		if rest == "status.json" {
			return "", false
		}
		return rest, true
	}
	if rest, ok := strings.CutPrefix(name, "var/lib/vamanager2/"); ok {
		top, _, _ := strings.Cut(rest, "/")
		switch top {
		case "volumes", "backups", "archives":
			return rest, true
		}
		return "data/" + rest, true
	}
	return "", false
}

// windowsName reports whether every part of a slash-separated path is a valid Windows
// file name (Linux allows names Windows cannot store).
func windowsName(rel string) bool {
	for _, part := range strings.Split(rel, "/") {
		if part == "" || strings.ContainsAny(part, `<>:"\|?*`) || strings.TrimRight(part, ". ") != part {
			return false
		}
		for _, r := range part {
			if r < 32 {
				return false
			}
		}
		base := strings.ToUpper(strings.SplitN(part, ".", 2)[0])
		switch base {
		case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
			"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
			return false
		}
	}
	return true
}

// ImportWSLExport unpacks an export into the base directory p.Data. Links become copies
// of what they point to (server files are often linked, like Forge's unix_args.txt),
// names Windows cannot store are skipped with a warning.
func ImportWSLExport(archive string, p Paths, logf func(string, ...any)) (MigrationReport, error) {
	var rep MigrationReport
	warn := func(f string, a ...any) {
		msg := fmt.Sprintf(f, a...)
		logf("warning: %s", msg)
		if len(rep.Warnings) < 50 {
			rep.Warnings = append(rep.Warnings, msg)
		} else if len(rep.Warnings) == 50 {
			rep.Warnings = append(rep.Warnings, "(more warnings in the setup log)")
		}
	}
	f, err := os.Open(archive)
	if err != nil {
		return rep, err
	}
	defer f.Close()
	if err := os.MkdirAll(p.Data, 0o755); err != nil {
		return rep, err
	}
	root, err := os.OpenRoot(p.Data)
	if err != nil {
		return rep, err
	}
	defer root.Close()

	type link struct{ src, target string } // archive names
	var links []link
	files := map[string]bool{}          // archive names of regular files written
	archiveLinks := map[string]string{} // archive name -> archive name it points to

	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return rep, fmt.Errorf("reading the export: %w", err)
		}
		name := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		dst, ok := migrateTarget(name)
		if !ok {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(dst)) {
			warn("skipped %s: unsafe path", h.Name)
			continue
		}
		if !windowsName(dst) {
			warn("skipped /%s: Windows cannot store that file name", name)
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(filepath.FromSlash(dst), 0o755); err != nil {
				return rep, err
			}
		case tar.TypeReg:
			if err := writeRootFile(root, dst, tr, h.Mode); err != nil {
				return rep, fmt.Errorf("writing %s: %w", dst, err)
			}
			files[name] = true
			rep.Files++
		case tar.TypeSymlink:
			t := h.Linkname
			if !strings.HasPrefix(t, "/") {
				t = path.Join(path.Dir("/"+name), t)
			}
			t = strings.TrimPrefix(path.Clean(t), "/")
			links = append(links, link{name, t})
			archiveLinks[name] = t
		case tar.TypeLink:
			t := strings.TrimPrefix(path.Clean("/"+h.Linkname), "/")
			links = append(links, link{name, t})
			archiveLinks[name] = t
		default:
			// Devices, FIFOs and sockets have no place in server files.
		}
	}

	// Links become copies, when they point to a file in the same server (or the same
	// part of the node's data).
	resolve := func(t string) string {
		for i := 0; i < 8; i++ {
			next, ok := archiveLinks[t]
			if !ok {
				return t
			}
			t = next
		}
		return ""
	}
	sort.Slice(links, func(i, j int) bool { return links[i].src < links[j].src })
	for _, l := range links {
		dst, _ := migrateTarget(l.src)
		target := resolve(l.target)
		tdst, ok := migrateTarget(target)
		if target == "" || !ok || !files[target] || area(dst) != area(tdst) || !windowsName(dst) {
			warn("skipped the link /%s -> /%s: it does not point to a file of its own server", l.src, l.target)
			continue
		}
		if err := copyRootFile(root, tdst, dst); err != nil {
			return rep, fmt.Errorf("copying %s to %s: %w", tdst, dst, err)
		}
		rep.Files++
		// Forge and NeoForge link unix_args.txt into the server's folder; on Windows
		// the server starts with win_args.txt, which sits next to it.
		if path.Base(dst) == "unix_args.txt" {
			win := path.Join(path.Dir(tdst), "win_args.txt")
			out := path.Join(path.Dir(dst), "win_args.txt")
			if _, err := root.Stat(filepath.FromSlash(out)); errors.Is(err, fs.ErrNotExist) {
				if _, err := root.Stat(filepath.FromSlash(win)); err == nil {
					if err := copyRootFile(root, win, out); err != nil {
						return rep, err
					}
				}
			}
		}
	}

	// Bedrock servers installed on Linux run the Linux server, which Windows cannot run.
	if entries, err := os.ReadDir(p.Volumes()); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(p.Volumes(), e.Name())
			if fileExists(filepath.Join(dir, "bedrock_server")) && !fileExists(filepath.Join(dir, "bedrock_server.exe")) {
				warn("server %s is a Bedrock server installed for Linux: reinstall it from the Panel (its worlds and settings are kept)", e.Name())
			}
		}
	}
	return rep, nil
}

// area is the part of the node's data a path is in: one server's files
// ("volumes/<uuid>"), or the top folder.
func area(rel string) string {
	parts := strings.SplitN(rel, "/", 3)
	if len(parts) >= 2 && (parts[0] == "volumes" || parts[0] == "backups") {
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

func writeRootFile(root *os.Root, rel string, r io.Reader, mode int64) error {
	name := filepath.FromSlash(rel)
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	perm := os.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func copyRootFile(root *os.Root, from, to string) error {
	src, err := root.Open(filepath.FromSlash(from))
	if err != nil {
		return err
	}
	defer src.Close()
	return writeRootFile(root, to, src, 0o644)
}
