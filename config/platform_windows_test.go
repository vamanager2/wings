//go:build windows

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadReplacesLinuxPaths(t *testing.T) {
	t.Setenv("ProgramData", `C:\ProgramData`)
	path := filepath.Join(t.TempDir(), "config.yml")
	yml := "uuid: n1\nsystem:\n  root_directory: /var/lib/vamanager2\n  data: /var/lib/vamanager2/volumes\n" +
		"  backup_directory: D:\\Backups\n  passwd:\n    enable: true\nrelay:\n  playit_cli: /usr/local/bin/playit\n"
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for got, want := range map[string]string{
		c.System.RootDirectory:   `C:\ProgramData\VAManager2\data`,
		c.System.Data:            `C:\ProgramData\VAManager2\volumes`,
		c.System.LogDirectory:    `C:\ProgramData\VAManager2\logs`,
		c.System.BackupDirectory: `D:\Backups`,
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if filepath.Base(c.Relay.PlayitCLI) != "playit.exe" || c.System.Passwd.Enable {
		t.Errorf("relay %q, passwd %v", c.Relay.PlayitCLI, c.System.Passwd.Enable)
	}
}
