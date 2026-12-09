package pairing

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Paths groups the files pairing uses, all inside the node's config directory
// (/etc/vamanager2 by default).
type Paths struct {
	Dir string
	// ConfigFile overrides Dir/config.yml (the --config flag).
	ConfigFile string
}

// PathsFor returns the paths for a node whose configuration lives at configFile.
func PathsFor(configFile string) Paths {
	return Paths{Dir: filepath.Dir(configFile), ConfigFile: configFile}
}

func (p Paths) Config() string {
	if p.ConfigFile != "" {
		return p.ConfigFile
	}
	return filepath.Join(p.Dir, "config.yml")
}
func (p Paths) Identity() string { return filepath.Join(p.Dir, "identity.key") }
func (p Paths) PanelURL() string { return filepath.Join(p.Dir, "panel-url") }
func (p Paths) Status() string   { return filepath.Join(p.Dir, "status.json") }

// Paired reports whether a configuration from the Panel exists.
func (p Paths) Paired() bool {
	_, err := os.Stat(p.Config())
	return err == nil
}

// ReadPanelURL returns the stored Panel URL for self-hosted nodes ("" if none).
func (p Paths) ReadPanelURL() string {
	b, err := os.ReadFile(p.PanelURL())
	if err != nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(string(b)), "/")
}

func (p Paths) WritePanelURL(u string) error {
	return writeFileAtomic(p.PanelURL(), []byte(strings.TrimRight(u, "/")+"\n"), 0o644)
}

// Phase of the node, as shown by `vamanager2-node status`, the Windows status app and the
// Setup Mode page.
type Phase string

const (
	PhaseSetup      Phase = "setup"      // self-hosted, waiting for a Panel URL
	PhasePairing    Phase = "pairing"    // showing a pairing code
	PhaseConnecting Phase = "connecting" // paired, tunnel not up (yet)
	PhaseConnected  Phase = "connected"  // tunnel up
	PhaseRevoked    Phase = "revoked"    // the Panel revoked this node; pairing again
)

// Status is written to status.json whenever something changes.
type Status struct {
	Phase         Phase     `json:"phase"`
	Edition       string    `json:"edition"`
	PanelURL      string    `json:"panel_url,omitempty"`
	PairingCode   string    `json:"pairing_code,omitempty"`
	CodeExpiresAt time.Time `json:"code_expires_at,omitempty"`
	SetupCode     string    `json:"setup_code,omitempty"`
	SetupURL      string    `json:"setup_url,omitempty"`
	NodeUUID      string    `json:"node_uuid,omitempty"`
	Error         string    `json:"error,omitempty"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// WriteStatus stores the status (mode 0600: it can hold the setup code).
func (p Paths) WriteStatus(s Status) error {
	s.UpdatedAt = time.Now().UTC()
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p.Status(), append(b, '\n'), 0o600)
}

// ReadStatus returns the last written status.
func (p Paths) ReadStatus() (Status, error) {
	var s Status
	b, err := os.ReadFile(p.Status())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return s, err
	}
	err = json.Unmarshal(b, &s)
	return s, err
}

// Reset removes the pairing so the node pairs again on next start. The identity key is
// replaced too, so the old one (known to the Panel) is useless.
func (p Paths) Reset(keepPanelURL bool) error {
	files := []string{p.Config(), p.Identity(), p.Status()}
	if !keepPanelURL {
		files = append(files, p.PanelURL())
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
