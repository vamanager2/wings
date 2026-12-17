package winnode

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pterodactyl/wings/internal/nodeupdate"
)

// Updates is the service's side of updates from the Panel (see internal/nodeupdate):
// the node leaves a checked installer in the update folder, and the service, which is
// not in the node's job object, checks it again and runs it.
type Updates struct {
	Key      ed25519.PublicKey // nil turns updates off
	Version  string            // this service's version
	Platform string            // windows-amd64
	// Install starts the installer without waiting for it: the installer stops this
	// service, replaces it and starts the new one.
	Install func(installer string, args []string) error
	// AfterUpdate runs when the service starts after an update (it starts the tray icon
	// again, which the installer closed).
	AfterUpdate func()
	// GiveUp is how long an installer may take to stop the service before the update is
	// reported as failed.
	GiveUp time.Duration
}

// UpdateInfo is the last update, for the status page.
type UpdateInfo struct {
	Version string    `json:"version"`
	From    string    `json:"from,omitempty"`
	OK      bool      `json:"ok"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

type pendingUpdate struct {
	Version string    `json:"version"`
	From    string    `json:"from"`
	Started time.Time `json:"started"`
}

func (p Paths) Updates() string       { return filepath.Join(p.Data, "updates") }
func (p Paths) UpdatePending() string { return filepath.Join(p.Data, "update-pending.json") }
func (p Paths) LastUpdate() string    { return filepath.Join(p.Data, "last-update.json") }
func (p Paths) UpdateLog() string     { return filepath.Join(p.Logs(), "update-setup.log") }

func (s *Service) updatesOn() bool { return s.Updates != nil && len(s.Updates.Key) > 0 }

// finishUpdate runs when the service starts: it reports how an update it started went,
// and clears the update folder.
func (s *Service) finishUpdate() {
	if b, err := os.ReadFile(s.Paths.LastUpdate()); err == nil {
		var last UpdateInfo
		if json.Unmarshal(b, &last) == nil {
			s.update(func(st *State) { st.LastUpdate = &last })
		}
	}
	if !s.updatesOn() {
		return
	}
	defer s.clearUpdates()
	b, err := os.ReadFile(s.Paths.UpdatePending())
	if err != nil {
		return
	}
	_ = os.Remove(s.Paths.UpdatePending())
	var p pendingUpdate
	if json.Unmarshal(b, &p) != nil {
		return
	}
	info := UpdateInfo{Version: p.Version, From: p.From, At: time.Now().UTC()}
	if s.Updates.Version == p.Version {
		info.OK, info.Message = true, "Updated from "+p.From+" to "+p.Version
	} else {
		info.Message = "The update to " + p.Version + " did not install; the node still runs " + s.Updates.Version +
			". What went wrong is in " + s.Paths.UpdateLog() + "."
	}
	s.Logf("%s", info.Message)
	s.recordUpdate(info)
	if info.OK && s.Updates.AfterUpdate != nil {
		go s.Updates.AfterUpdate()
	}
}

// clearUpdates removes installers and downloads from earlier updates.
func (s *Service) clearUpdates() {
	entries, _ := os.ReadDir(s.Paths.Updates())
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".exe") || strings.HasSuffix(n, ".part") || n == nodeupdate.ResultFile {
			_ = os.Remove(filepath.Join(s.Paths.Updates(), n))
		}
	}
}

func (s *Service) recordUpdate(info UpdateInfo) {
	if b, err := json.MarshalIndent(info, "", "  "); err == nil {
		_ = writeFileAtomic(s.Paths.LastUpdate(), append(b, '\n'), 0o644)
	}
	s.update(func(st *State) { st.LastUpdate = &info })
}

// failUpdate reports a failed update to the status page and to the node, which shows
// it in the Panel.
func (s *Service) failUpdate(version, msg string) {
	s.Logf("update %s: %s", version, msg)
	s.recordUpdate(UpdateInfo{Version: version, From: s.Updates.Version, Message: msg, At: time.Now().UTC()})
	if b, err := json.Marshal(map[string]string{"version": version, "error": msg}); err == nil {
		_ = writeFileAtomic(filepath.Join(s.Paths.Updates(), nodeupdate.ResultFile), b, 0o644)
	}
}

// checkUpdate installs an update the node handed over, if there is one.
func (s *Service) checkUpdate() {
	if !s.updatesOn() {
		return
	}
	s.mu.Lock()
	installing := s.installing
	s.mu.Unlock()
	if !installing.IsZero() {
		// The installer stops this service when it starts installing; still being here
		// means it gave up early (not enough disk space, say).
		if giveUp := s.Updates.GiveUp; giveUp > 0 && time.Since(installing) > giveUp {
			s.mu.Lock()
			s.installing = time.Time{}
			s.mu.Unlock()
			b, _ := os.ReadFile(s.Paths.UpdatePending())
			_ = os.Remove(s.Paths.UpdatePending())
			var p pendingUpdate
			_ = json.Unmarshal(b, &p)
			s.failUpdate(p.Version, "The installer did not finish. What went wrong is in "+s.Paths.UpdateLog()+".")
		}
		return
	}

	dir := s.Paths.Updates()
	req, ok, err := nodeupdate.TakeRequest(dir)
	if err != nil {
		s.failUpdate("", err.Error())
		return
	}
	if !ok {
		return
	}
	path, rel, err := nodeupdate.Check(dir, req, s.Updates.Key, s.Updates.Platform, s.Config.Edition, s.Updates.Version)
	if err != nil {
		s.failUpdate("", "refused: "+err.Error())
		return
	}
	b, _ := json.Marshal(pendingUpdate{Version: rel.Version, From: s.Updates.Version, Started: time.Now().UTC()})
	if err := writeFileAtomic(s.Paths.UpdatePending(), b, 0o644); err != nil {
		s.failUpdate(rel.Version, err.Error())
		return
	}
	s.Logf("installing the update to %s", rel.Version)
	s.update(func(st *State) { st.Message = "Installing the update to " + rel.Version })
	s.mu.Lock()
	s.installing = time.Now()
	s.mu.Unlock()
	args := []string{"/VERYSILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/UPDATE=1", "/LOG=" + s.Paths.UpdateLog()}
	if err := s.Updates.Install(path, args); err != nil {
		s.mu.Lock()
		s.installing = time.Time{}
		s.mu.Unlock()
		_ = os.Remove(s.Paths.UpdatePending())
		s.failUpdate(rel.Version, "the installer could not be started: "+err.Error())
	}
}
