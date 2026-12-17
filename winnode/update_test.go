package winnode

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pterodactyl/wings/internal/nodeupdate"
)

type installCall struct {
	exe  string
	args []string
}

func withUpdates(t *testing.T, s *Service) (*[]installCall, ed25519.PrivateKey) {
	t.Helper()
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{3}, ed25519.SeedSize))
	calls := &[]installCall{}
	s.Updates = &Updates{
		Key: key.Public().(ed25519.PublicKey), Version: "2.1.0", Platform: "windows-amd64",
		Install: func(exe string, args []string) error {
			*calls = append(*calls, installCall{exe, args})
			return nil
		},
	}
	s.defaults()
	if err := os.MkdirAll(s.Paths.Updates(), 0o700); err != nil {
		t.Fatal(err)
	}
	return calls, key
}

// handOver does what the node does: leaves an installer and the request.
func handOver(t *testing.T, s *Service, key ed25519.PrivateKey, version, edition string, installer []byte) {
	t.Helper()
	sum := sha256.Sum256(installer)
	name := "Setup-" + version + ".exe"
	signed, err := nodeupdate.Sign(nodeupdate.Release{
		Product: nodeupdate.Product, Platform: "windows-amd64", Version: version,
		Files: map[string]nodeupdate.File{edition: {Name: name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(installer))}},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Paths.Updates(), name), installer, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := nodeupdate.WriteRequest(s.Paths.Updates(), nodeupdate.Request{Release: signed, File: name}); err != nil {
		t.Fatal(err)
	}
}

func TestServiceInstallsUpdate(t *testing.T) {
	s, _, _ := newTestService(t)
	calls, key := withUpdates(t, s)

	s.checkUpdate() // nothing handed over
	if len(*calls) != 0 {
		t.Fatal("installed without a request")
	}
	handOver(t, s, key, "2.1.1", "selfhosted", []byte("MZ new"))
	s.checkUpdate()
	if len(*calls) != 1 {
		t.Fatalf("installer runs: %d", len(*calls))
	}
	c := (*calls)[0]
	if filepath.Base(c.exe) != "Setup-2.1.1.exe" || !strings.Contains(strings.Join(c.args, " "), "/VERYSILENT") ||
		!strings.Contains(strings.Join(c.args, " "), "/UPDATE=1") {
		t.Fatalf("installer call %+v", c)
	}
	if !fileExists(s.Paths.UpdatePending()) {
		t.Fatal("no pending update recorded")
	}
	s.checkUpdate()
	if len(*calls) != 1 {
		t.Fatal("installed twice")
	}

	// The installer replaced the service: the new one reports and cleans up.
	s2, _, _ := newTestService(t)
	s2.Paths = s.Paths
	_, _ = withUpdates(t, s2)
	s2.Updates.Version = "2.1.1"
	restarted := make(chan struct{})
	s2.Updates.AfterUpdate = func() { close(restarted) }
	s2.finishUpdate()
	last := s2.State().LastUpdate
	if last == nil || !last.OK || last.From != "2.1.0" || last.Version != "2.1.1" {
		t.Fatalf("last update %+v", last)
	}
	select {
	case <-restarted:
	case <-time.After(time.Second):
		t.Fatal("the tray was not started again")
	}
	if fileExists(s.Paths.UpdatePending()) || fileExists(filepath.Join(s.Paths.Updates(), "Setup-2.1.1.exe")) {
		t.Fatal("the update was not cleaned up")
	}
}

func TestServiceReportsInstallerThatDidNotInstall(t *testing.T) {
	s, _, _ := newTestService(t)
	calls, key := withUpdates(t, s)
	handOver(t, s, key, "2.1.1", "selfhosted", []byte("MZ new"))
	s.checkUpdate()
	if len(*calls) != 1 {
		t.Fatal("not installed")
	}
	// Same version after the restart: the installer failed.
	s.finishUpdate()
	if last := s.State().LastUpdate; last == nil || last.OK || !strings.Contains(last.Message, "did not install") {
		t.Fatalf("last update %+v", last)
	}
}

func TestServiceGivesUpOnStuckInstaller(t *testing.T) {
	s, _, _ := newTestService(t)
	calls, key := withUpdates(t, s)
	s.Updates.GiveUp = time.Millisecond
	handOver(t, s, key, "2.1.1", "selfhosted", []byte("MZ new"))
	s.checkUpdate()
	time.Sleep(5 * time.Millisecond)
	s.checkUpdate()
	if len(*calls) != 1 {
		t.Fatalf("installer runs: %d", len(*calls))
	}
	if last := s.State().LastUpdate; last == nil || last.OK || last.Version != "2.1.1" {
		t.Fatalf("last update %+v", last)
	}
	if !fileExists(filepath.Join(s.Paths.Updates(), nodeupdate.ResultFile)) {
		t.Fatal("the node was not told")
	}
}

func TestServiceRefusesBadUpdates(t *testing.T) {
	cases := map[string]func(t *testing.T, s *Service, key ed25519.PrivateKey){
		"other edition": func(t *testing.T, s *Service, key ed25519.PrivateKey) {
			handOver(t, s, key, "2.1.1", "cloud", []byte("MZ new"))
		},
		"not newer": func(t *testing.T, s *Service, key ed25519.PrivateKey) {
			handOver(t, s, key, "2.1.0", "selfhosted", []byte("MZ new"))
		},
		"other key": func(t *testing.T, s *Service, _ ed25519.PrivateKey) {
			handOver(t, s, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32)), "2.1.1", "selfhosted", []byte("MZ new"))
		},
		"swapped installer": func(t *testing.T, s *Service, key ed25519.PrivateKey) {
			handOver(t, s, key, "2.1.1", "selfhosted", []byte("MZ new"))
			_ = os.WriteFile(filepath.Join(s.Paths.Updates(), "Setup-2.1.1.exe"), []byte("MZ bad"), 0o600)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			s, _, _ := newTestService(t)
			calls, key := withUpdates(t, s)
			setup(t, s, key)
			s.checkUpdate()
			if len(*calls) != 0 {
				t.Fatal("installed")
			}
			if last := s.State().LastUpdate; last == nil || last.OK || !strings.HasPrefix(last.Message, "refused:") {
				t.Fatalf("last update %+v", last)
			}
			if !fileExists(filepath.Join(s.Paths.Updates(), nodeupdate.ResultFile)) {
				t.Fatal("the node was not told")
			}
		})
	}
}

func TestNodeSpecPassesUpdateDir(t *testing.T) {
	n := &Node{Exe: "node.exe", Config: "config.yml"}
	if strings.Contains(strings.Join(n.Spec(nil).Env, " "), "VAM2_UPDATE_DIR") {
		t.Fatal("updates on without an update folder")
	}
	n.UpdateDir = `C:\ProgramData\VAManager2\updates`
	if !strings.Contains(strings.Join(n.Spec(nil).Env, " "), `VAM2_UPDATE_DIR=C:\ProgramData\VAManager2\updates`) {
		t.Fatal("no update folder passed")
	}
}
