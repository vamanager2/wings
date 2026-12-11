package winnode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Agent is a relay agent the node runs (see docs/RELAY.md), downloaded from its
// official release and checked against the digest pinned here. The agents are not
// shipped with the installer: the Pangolin CLI is partly under a commercial license
// that does not allow redistribution. installer/linux/fetch-agents.sh pins the same
// versions for Linux.
type Agent struct {
	Name   string // file name in the agents folder
	URL    string
	SHA256 string
}

const (
	playitRelease   = "https://github.com/playit-cloud/playit-agent/releases/download/v2.1.0/"
	pangolinRelease = "https://github.com/fosrl/cli/releases/download/0.24.1/"
)

// WindowsAgents are the agents of an x64 Windows node.
var WindowsAgents = []Agent{
	{"playitd.exe", playitRelease + "playitd-windows-x86_64-signed.exe", "0d41b44091894fa9f4648264bf6a5dd3e11d17ba2ebcb9ebf7f5f5e0d7613fd6"},
	{"playit.exe", playitRelease + "playit-windows-x86_64-signed.exe", "a39ce69272301b6a5b69b5e0d1bab0cf9348918864e8bd28f87352103908b47b"},
	{"pangolin.exe", pangolinRelease + "pangolin-cli_windows_amd64.exe", "34b0d4f7526e63f7d61621abeab7cb15ecc7c8eaf2f5a231775515ebf9cc3563"},
}

// AgentsDir is where the node looks for the agents: next to it.
func AgentsDir(installDir string) string { return filepath.Join(installDir, "agents") }

const maxAgentSize = 256 << 20

// FetchAgents installs the agents into dir; agents already there with the right digest
// are left alone. Every agent is tried; the error lists those that failed.
func FetchAgents(ctx context.Context, client *http.Client, dir string, agents []Agent, logf func(string, ...any)) error {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Minute}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var errs []error
	for _, a := range agents {
		path := filepath.Join(dir, a.Name)
		if sum, err := fileSHA256(path); err == nil && strings.EqualFold(sum, a.SHA256) {
			continue
		}
		logf("downloading the relay agent %s", a.Name)
		if err := fetchAgent(ctx, client, path, a); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Name, err))
		}
	}
	return errors.Join(errs...)
}

func fetchAgent(ctx context.Context, client *http.Client, path string, a Agent) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "VAManager2-Node/2.0")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", a.URL, resp.Status)
	}
	tmp := filepath.Join(filepath.Dir(path), "."+a.Name+".download")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxAgentSize+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxAgentSize {
		err = errors.New("the download is too large")
	}
	if err == nil {
		if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, a.SHA256) {
			err = fmt.Errorf("the download is damaged or was changed: its sha256 is %s, not %s", got, a.SHA256)
		}
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
