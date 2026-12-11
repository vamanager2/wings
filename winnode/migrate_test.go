package winnode

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeExport(t *testing.T, path string, entries []tar.Header, bodies map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	for _, h := range entries {
		h := h
		body := bodies[h.Name]
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(body))
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if body != "" {
			_, _ = tw.Write([]byte(body))
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}

const vol = "var/lib/vamanager2/volumes/0a1b2c3d-0000-4000-8000-000000000001/"

func TestImportWSLExport(t *testing.T) {
	p := Paths{Data: t.TempDir()}
	archive := filepath.Join(t.TempDir(), "export.tar")
	lib := vol + "libraries/net/neoforged/neoforge/21.1.80/"
	reg := func(name string) tar.Header { return tar.Header{Name: name, Typeflag: tar.TypeReg} }
	writeExport(t, archive, []tar.Header{
		{Name: "etc/vamanager2/", Typeflag: tar.TypeDir, Mode: 0o700},
		reg("etc/vamanager2/config.yml"),
		reg("etc/vamanager2/identity.key"),
		reg("etc/vamanager2/status.json"),
		reg("var/lib/vamanager2/states.json"),
		reg("var/lib/vamanager2/backups/b1.tar.gz"),
		{Name: vol, Typeflag: tar.TypeDir, Mode: 0o755},
		reg(vol + "server.properties"),
		reg(lib + "unix_args.txt"),
		reg(lib + "win_args.txt"),
		{Name: vol + "unix_args.txt", Typeflag: tar.TypeSymlink, Linkname: "libraries/net/neoforged/neoforge/21.1.80/unix_args.txt"},
		{Name: vol + "start.properties", Typeflag: tar.TypeLink, Linkname: vol + "server.properties"},
		{Name: vol + "escape", Typeflag: tar.TypeSymlink, Linkname: "/etc/shadow"},
		{Name: vol + "other-server", Typeflag: tar.TypeSymlink, Linkname: "/var/lib/vamanager2/volumes/x/secret.txt"},
		reg(vol + "bad:name.txt"),
		reg(vol + "bedrock_server"),
		{Name: vol + "dev", Typeflag: tar.TypeChar},
		reg("etc/passwd"),
		reg("var/lib/vamanager2/../../../evil"),
	}, map[string]string{
		"etc/vamanager2/config.yml":   "uuid: n1\n",
		"etc/vamanager2/identity.key": "KEY",
		vol + "server.properties":     "motd=hi\n",
		lib + "unix_args.txt":         "-cp a:b",
		lib + "win_args.txt":          "-cp a;b",
		"etc/passwd":                  "root",
	})

	var logged []string
	rep, err := ImportWSLExport(archive, p, func(f string, a ...any) { logged = append(logged, f) })
	if err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(p.Data, filepath.FromSlash(rel)))
		if err != nil {
			return "<missing>"
		}
		return string(b)
	}
	server := "volumes/0a1b2c3d-0000-4000-8000-000000000001/"
	for rel, want := range map[string]string{
		"config.yml":                 "uuid: n1\n",
		"identity.key":               "KEY",
		"status.json":                "<missing>",
		"data/states.json":           "",
		"backups/b1.tar.gz":          "",
		server + "server.properties": "motd=hi\n",
		server + "start.properties":  "motd=hi\n",
		server + "unix_args.txt":     "-cp a:b",
		server + "win_args.txt":      "-cp a;b",
		server + "escape":            "<missing>",
		server + "other-server":      "<missing>",
		server + "bad:name.txt":      "<missing>",
		server + "dev":               "<missing>",
		"passwd":                     "<missing>",
		"../evil":                    "<missing>",
	} {
		if got := read(rel); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	if fi, err := os.Lstat(filepath.Join(p.Data, filepath.FromSlash(server+"unix_args.txt"))); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Error("a link must become a copy")
	}
	joined := strings.Join(rep.Warnings, "\n")
	for _, want := range []string{"bad:name.txt", "-> /etc/shadow", "secret.txt", "Bedrock server installed for Linux"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no warning about %q:\n%s", want, joined)
		}
	}
	if rep.Files != 10 {
		t.Errorf("files = %d", rep.Files)
	}
}

func TestNeedsWSLMigration(t *testing.T) {
	p := Paths{Data: t.TempDir()}
	if p.NeedsWSLMigration() {
		t.Fatal("no distro, nothing to move")
	}
	_ = os.MkdirAll(p.Distro(), 0o755)
	_ = os.WriteFile(filepath.Join(p.Distro(), "ext4.vhdx"), nil, 0o644)
	if !p.NeedsWSLMigration() {
		t.Fatal("a WSL node must be moved")
	}
	if err := p.MarkMigrated(MigrationReport{Files: 3}); err != nil {
		t.Fatal(err)
	}
	if p.NeedsWSLMigration() {
		t.Fatal("moved already")
	}
	_ = os.Remove(p.MigrationDone())
	_ = os.WriteFile(p.NodeConfig(), nil, 0o600)
	if p.NeedsWSLMigration() {
		t.Fatal("a native node is set up already")
	}

	if err := p.WriteMigrationResult(MigrationResult{Error: "boom"}); err != nil {
		t.Fatal(err)
	}
	if r, err := p.ReadMigrationResult(); err != nil || r.OK || r.Error != "boom" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestWSLExport(t *testing.T) {
	f := newFake()
	w := &WSL{Cmd: f, Exe: "wsl.exe", Distro: DistroName}
	f.set("is-system-running", "running\n")
	f.set("/bin/sh -c set -e", "exported\n")
	if err := w.Export(context.Background(), `C:\ProgramData\VAManager2\migrate\wsl-export.tar`); err != nil {
		t.Fatal(err)
	}
	if f.called("-d VAManager2 -u root --exec /bin/sh -c") != 1 || f.called(`C:\ProgramData\VAManager2\migrate\wsl-export.tar`) != 1 ||
		f.called("systemctl disable --now vamanager2-node") != 1 || f.called("--terminate VAManager2") != 1 {
		t.Fatalf("calls: %v", f.calls)
	}
	f.set("/bin/sh -c set -e", "empty\n")
	if err := w.Export(context.Background(), "x.tar"); !errors.Is(err, ErrNothingToExport) {
		t.Fatalf("err = %v", err)
	}
	f.set("/bin/sh -c set -e", "")
	if err := w.Export(context.Background(), "x.tar"); err == nil {
		t.Fatal("an unfinished export must fail")
	}
}

func TestWindowsName(t *testing.T) {
	for name, ok := range map[string]bool{
		"volumes/x/world/level.dat": true, "a/CON": false, "a/con.txt": false, "a/b.": false,
		"a/b ": false, "a/b?c": false, "a/b\\c": false, "a/console.log": true, "a/\x01": false,
	} {
		if windowsName(name) != ok {
			t.Errorf("%q: want %v", name, ok)
		}
	}
}
