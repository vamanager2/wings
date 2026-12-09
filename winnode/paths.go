// Package winnode runs a VAManager 2.0 node on Windows: the unmodified Linux node in a
// WSL2 distro, kept alive and watched by a Windows service.
//
// Everything here except the *_windows.go files is plain Go that drives wsl.exe and
// netsh.exe through a Commander, so it is tested on any OS with a fake.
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
	ServiceDescription = "Runs the VAManager 2.0 node (game servers) in the VAManager2 WSL distro."
	DistroName         = "VAManager2"
	// ServiceAccount is the hidden local account the service runs as: WSL refuses to run
	// under LocalSystem (https://github.com/microsoft/WSL/issues/11280).
	ServiceAccount = "vamanager2svc"
	// StatusAddr is the local status page (and the tray app's data source).
	StatusAddr = "127.0.0.1:8098"
	// SetupPort is the node's Setup Mode page inside the distro.
	SetupPort = "8099"

	RootfsFile = "vamanager2-rootfs.tar.gz"
	LinuxDir   = "linux" // node binary, fetch-agents and unit, synced into the distro
)

// Paths are the service's files under %ProgramData%\VAManager2.
type Paths struct{ Data string }

func (p Paths) Config() string       { return filepath.Join(p.Data, "config.json") }
func (p Paths) Status() string       { return filepath.Join(p.Data, "status.json") }
func (p Paths) Pairing() string      { return filepath.Join(p.Data, "pairing.txt") }
func (p Paths) Network() string      { return filepath.Join(p.Data, "network.json") }
func (p Paths) ControlToken() string { return filepath.Join(p.Data, "control.token") }
func (p Paths) Distro() string       { return filepath.Join(p.Data, "distro") }
func (p Paths) Logs() string         { return filepath.Join(p.Data, "logs") }
func (p Paths) ServiceLog() string   { return filepath.Join(p.Logs(), "service.log") }

// Config is written by `vamanager2-node-svc install` (the installer).
type Config struct {
	Edition    string `json:"edition"`             // cloud | selfhosted
	PanelURL   string `json:"panel_url,omitempty"` // self-hosted: the Panel to pair with
	InstallDir string `json:"install_dir"`         // where the rootfs and linux\ files are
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

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
