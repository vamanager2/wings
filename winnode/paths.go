// Package winnode runs a VAManager 2.0 node on Windows: a Windows service starts the
// native node (vamanager2-node.exe), keeps it running, and serves the local status
// page the tray app and the installer read. Game servers run as plain Windows
// processes (environment/native): no WSL, no Docker, so it works on Windows Home.
//
// Earlier 2.0 builds ran the Linux node in a WSL2 distro; migrate.go moves such a node
// and its servers over to the native layout.
//
// Everything here except the *_windows.go files is plain Go that drives programs
// through a Commander and a Launcher, so it is tested on any OS with fakes.
package winnode

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

const (
	ServiceName        = "VAManager2Node"
	ServiceDisplayName = "VAManager 2.0 Node"
	ServiceDescription = "Runs the VAManager 2.0 node: the game servers your VAManager 2.0 Panel manages on this computer."
	// NodeExe is the node, installed next to the service program.
	NodeExe = "vamanager2-node.exe"
	// StatusAddr is the local status page (and the tray app's data source).
	StatusAddr = "127.0.0.1:8098"
	// SetupPort is the node's Setup Mode page (self-hosted, no Panel chosen yet).
	SetupPort = "8099"

	// DistroName and ServiceAccount are what the WSL-based node used: the distro and the
	// hidden account the service ran as (WSL refuses LocalSystem). Only the migration
	// from that node still needs them.
	DistroName     = "VAManager2"
	ServiceAccount = "vamanager2svc"
)

// Paths are the files under %ProgramData%\VAManager2. The service and the node share
// the folder: the node keeps config.yml, identity.key, panel-url and status.json there.
type Paths struct{ Data string }

func (p Paths) Config() string       { return filepath.Join(p.Data, "config.json") }
func (p Paths) Status() string       { return filepath.Join(p.Data, "service-status.json") }
func (p Paths) Pairing() string      { return filepath.Join(p.Data, "pairing.txt") }
func (p Paths) Network() string      { return filepath.Join(p.Data, "network.json") }
func (p Paths) ControlToken() string { return filepath.Join(p.Data, "control.token") }
func (p Paths) Logs() string         { return filepath.Join(p.Data, "logs") }
func (p Paths) ServiceLog() string   { return filepath.Join(p.Logs(), "service.log") }

// NodeConfig is the node's configuration from the Panel (it exists once paired).
func (p Paths) NodeConfig() string { return filepath.Join(p.Data, "config.yml") }

// PanelURL is where a self-hosted node reads the Panel to pair with.
func (p Paths) PanelURL() string { return filepath.Join(p.Data, "panel-url") }

// NodeLog is the node's own log; NodeConsole is what it printed (crashes end up here).
func (p Paths) NodeLog() string     { return filepath.Join(p.Logs(), "vamanager2-node.log") }
func (p Paths) NodeConsole() string { return filepath.Join(p.Logs(), "node-console.log") }

// Volumes holds the servers' files, one folder per server UUID.
func (p Paths) Volumes() string { return filepath.Join(p.Data, "volumes") }

// Distro is where the WSL-based node kept its distro; Migrate is the migration's
// working folder.
func (p Paths) Distro() string  { return filepath.Join(p.Data, "distro") }
func (p Paths) Migrate() string { return filepath.Join(p.Data, "migrate") }

// Tmp holds downloads the service runs, such as the Visual C++ installer. Like
// the rest of Data, only SYSTEM and Administrators may write to it.
func (p Paths) Tmp() string { return filepath.Join(p.Data, "tmp") }

// PendingProfile holds the SID of a user profile the service still has to delete
// (the WSL-based node's account, see CleanupProfiles).
func (p Paths) PendingProfile() string { return filepath.Join(p.Data, "pending-profile-delete") }

// Config is written by `vamanager2-node-svc install` (the installer).
type Config struct {
	Edition    string `json:"edition"`             // cloud | selfhosted
	PanelURL   string `json:"panel_url,omitempty"` // self-hosted: the Panel to pair with
	InstallDir string `json:"install_dir"`         // where vamanager2-node.exe is
}

func (p Paths) LoadConfig() (Config, error) {
	var c Config
	b, err := os.ReadFile(p.Config())
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if c.InstallDir == "" {
		return c, errors.New("config.json has no install_dir; run the installer again")
	}
	return c, nil
}

func (p Paths) SaveConfig(c Config) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p.Config(), append(b, '\n'), 0o644)
}

// writeFileAtomic replaces path with data. The data is flushed to disk before the rename:
// without that, a power cut can leave a zero-filled file (seen on NTFS).
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return replaceFile(path, data, mode, true)
}

// writeStatusFile is writeFileAtomic without the flush, for the files the service rewrites
// every few seconds: one lost to a power cut is simply written again.
func writeStatusFile(path string, data []byte, mode os.FileMode) error {
	return replaceFile(path, data, mode, false)
}

func replaceFile(path string, data []byte, mode os.FileMode, flush bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && flush {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
