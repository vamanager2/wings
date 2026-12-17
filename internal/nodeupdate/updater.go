package nodeupdate

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// RequestFile is what the node leaves in the update folder for the service.
const RequestFile = "request.json"

// Request asks the service to install a release whose installer is in the update folder.
type Request struct {
	Release Signed `json:"release"`
	File    string `json:"file"` // the installer's name in the update folder
}

// WriteRequest leaves a request for the service; it appears whole or not at all.
func WriteRequest(dir string, r Request) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, RequestFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, RequestFile))
}

// TakeRequest reads and removes the service's request; ok is false when there is none.
// It is removed first so that an installer that fails is not run again and again.
func TakeRequest(dir string) (r Request, ok bool, err error) {
	p := filepath.Join(dir, RequestFile)
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	if err := os.Remove(p); err != nil {
		return r, false, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, false, fmt.Errorf("the update request is malformed: %w", err)
	}
	return r, true, nil
}

// Check is what the service runs before it installs anything: the release must be
// signed, newer, for this platform and edition, and the installer must be the file the
// release names. It returns the installer's path.
func Check(dir string, req Request, key ed25519.PublicKey, platform, edition, current string) (string, *Release, error) {
	rel, err := Verify(req.Release, key)
	if err != nil {
		return "", nil, err
	}
	f, err := rel.For(platform, edition, current)
	if err != nil {
		return "", nil, err
	}
	if req.File != f.Name {
		return "", nil, fmt.Errorf("the update request names %q, the release %q", req.File, f.Name)
	}
	p := filepath.Join(dir, f.Name)
	sum, size, err := HashFile(p)
	if err != nil {
		return "", nil, err
	}
	if size != f.Size || sum != f.SHA256 {
		return "", nil, fmt.Errorf("%s is not the installer the release names (size or SHA-256 differs)", f.Name)
	}
	return p, rel, nil
}

// HashFile returns a file's SHA-256 (hex) and size.
func HashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// Update states, as the Panel sees them.
const (
	StateIdle        = "idle"
	StateDownloading = "downloading"
	StateWaiting     = "waiting"    // players were warned; the servers stop soon
	StateInstalling  = "installing" // handed to the service
	StateFailed      = "failed"
)

// Status is the node's update progress.
type Status struct {
	State      string    `json:"state"`
	Version    string    `json:"version,omitempty"`
	Error      string    `json:"error,omitempty"`
	Downloaded int64     `json:"downloaded,omitempty"`
	Size       int64     `json:"size,omitempty"`
	InstallAt  time.Time `json:"install_at,omitzero"`
}

// MaxWarning is the longest the players can be warned ahead.
const MaxWarning = 10 * time.Minute

// Updater is the node's side: it downloads and checks a release and hands it to the
// service.
type Updater struct {
	Dir      string // the update folder, which only SYSTEM and Administrators can write
	Key      ed25519.PublicKey
	Platform string
	Edition  string
	Current  string
	// Fetch opens a release file on the Panel.
	Fetch func(ctx context.Context, version, name string) (io.ReadCloser, error)
	// Warn tells the players on the running servers; it may be nil.
	Warn func(msg string)

	mu     sync.Mutex
	status Status
	busy   bool
}

// ErrBusy is returned while an update is under way.
var ErrBusy = errors.New("an update is already under way")

// ResultFile is where the service reports an update it could not install.
const ResultFile = "result.json"

// Status returns the update's progress.
func (u *Updater) Status() Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.status.State == StateInstalling {
		// The node keeps running only if the service did not install the update.
		var res struct{ Version, Error string }
		if b, err := os.ReadFile(filepath.Join(u.Dir, ResultFile)); err == nil &&
			json.Unmarshal(b, &res) == nil && res.Error != "" {
			u.status.State, u.status.Error = StateFailed, res.Error
		}
	}
	s := u.status
	if s.State == "" {
		s.State = StateIdle
	}
	return s
}

func (u *Updater) set(f func(*Status)) {
	u.mu.Lock()
	f(&u.status)
	u.mu.Unlock()
}

// Start checks a release and, if it is good, downloads and hands it over in the
// background. The players get warning first; the servers stop when the service installs.
func (u *Updater) Start(s Signed, warning time.Duration) (*Release, error) {
	rel, err := Verify(s, u.Key)
	if err != nil {
		return nil, err
	}
	f, err := rel.For(u.Platform, u.Edition, u.Current)
	if err != nil {
		return nil, err
	}
	warning = min(max(warning, 0), MaxWarning)

	u.mu.Lock()
	if u.busy {
		u.mu.Unlock()
		return nil, ErrBusy
	}
	u.busy = true
	u.status = Status{State: StateDownloading, Version: rel.Version, Size: f.Size}
	u.mu.Unlock()

	go func() {
		err := u.run(s, rel, f, warning)
		u.mu.Lock()
		if err != nil {
			u.status.State, u.status.Error = StateFailed, err.Error()
		}
		u.busy = false
		u.mu.Unlock()
	}()
	return rel, nil
}

func (u *Updater) run(s Signed, rel *Release, f File, warning time.Duration) error {
	if err := os.MkdirAll(u.Dir, 0o700); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(u.Dir, ResultFile))
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if err := u.download(ctx, rel.Version, f); err != nil {
		return fmt.Errorf("downloading %s: %w", f.Name, err)
	}

	if warning > 0 {
		at := time.Now().Add(warning)
		u.set(func(st *Status) { st.State, st.InstallAt = StateWaiting, at })
		u.warn(fmt.Sprintf("This server restarts in %s for a VAManager node update. It is back a minute or two later.", human(warning)))
		if warning > 20*time.Second {
			time.Sleep(warning - 10*time.Second)
			u.warn("Restarting for a VAManager node update in 10 seconds.")
			time.Sleep(10 * time.Second)
		} else {
			time.Sleep(warning)
		}
	}

	u.set(func(st *Status) { st.State = StateInstalling })
	return WriteRequest(u.Dir, Request{Release: s, File: f.Name})
}

func (u *Updater) warn(msg string) {
	if u.Warn != nil {
		u.Warn(msg)
	}
}

func (u *Updater) download(ctx context.Context, version string, f File) error {
	body, err := u.Fetch(ctx, version, f.Name)
	if err != nil {
		return err
	}
	defer body.Close()

	part := filepath.Join(u.Dir, f.Name+".part")
	out, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(part) // gone once renamed; removes what a failure left

	h := sha256.New()
	w := &progressWriter{w: io.MultiWriter(out, h), add: func(n int64) {
		u.set(func(st *Status) { st.Downloaded += n })
	}}
	// One byte more than expected shows a file that is too long without reading all of it.
	n, err := io.Copy(w, io.LimitReader(body, f.Size+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n != f.Size {
		return fmt.Errorf("got %d bytes, the release names %d", n, f.Size)
	}
	if hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return errors.New("the download does not match the release's SHA-256")
	}
	return os.Rename(part, filepath.Join(u.Dir, f.Name))
}

type progressWriter struct {
	w   io.Writer
	add func(int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.add(int64(n))
	return n, err
}

func human(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		if d == time.Minute {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", d/time.Minute)
	}
	if d < 2*time.Second {
		return "1 second"
	}
	return fmt.Sprintf("%d seconds", d/time.Second)
}
