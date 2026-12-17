package nodeupdate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var testKey = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))

func testRelease(t *testing.T, version string, installer []byte) Signed {
	t.Helper()
	sum := sha256.Sum256(installer)
	s, err := Sign(Release{
		Product: Product, Platform: "windows-amd64", Version: version, Created: time.Unix(0, 0).UTC(),
		Files: map[string]File{"selfhosted": {Name: "Setup-" + version + ".exe", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(installer))}},
	}, testKey)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSignVerify(t *testing.T) {
	pub := testKey.Public().(ed25519.PublicKey)
	s := testRelease(t, "2.1.1", []byte("MZ setup"))
	r, err := Verify(s, pub)
	if err != nil || r.Version != "2.1.1" {
		t.Fatalf("verify: %v %v", r, err)
	}

	other, _, _ := ed25519.GenerateKey(nil)
	if _, err := Verify(s, other); !errors.Is(err, ErrSignature) {
		t.Fatalf("other key: %v", err)
	}
	if _, err := Verify(s, nil); !errors.Is(err, ErrNoKey) {
		t.Fatalf("no key: %v", err)
	}
	// Swap in another payload under the same signature.
	evil := testRelease(t, "9.9.9", []byte("evil"))
	if _, err := Verify(Signed{Payload: evil.Payload, Signature: s.Signature}, pub); !errors.Is(err, ErrSignature) {
		t.Fatalf("tampered: %v", err)
	}
	// A signed manifest still has to be well formed.
	if _, err := Sign(Release{Product: Product, Version: "2.1.1", Files: map[string]File{"cloud": {Name: `..\evil.exe`, SHA256: strings.Repeat("a", 64), Size: 1}}}, testKey); err == nil {
		t.Fatal("signed a path in a file name")
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"2.1.1", "2.1.0", true},
		{"2.1.0", "2.1.0", false},
		{"2.1.0", "2.1.1", false},
		{"2.10.0", "2.9.9", true},
		{"3.0.0", "2.99.99", true},
		{"2.1.0", "2.1.0-rc.1", true},
		{"2.1.0-rc.1", "2.1.0", false},
		{"2.1.0-rc.2", "2.1.0-rc.1", true},
		{"2.1.0", "develop", true},
		{"develop", "2.1.0", false},
		{"v2.1.1", "2.1.0", true},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestFor(t *testing.T) {
	r, _ := Verify(testRelease(t, "2.1.1", []byte("x")), testKey.Public().(ed25519.PublicKey))
	if _, err := r.For("windows-amd64", "selfhosted", "2.1.0"); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][3]string{
		"platform": {"linux-amd64", "selfhosted", "2.1.0"},
		"edition":  {"windows-amd64", "cloud", "2.1.0"},
		"same":     {"windows-amd64", "selfhosted", "2.1.1"},
		"older":    {"windows-amd64", "selfhosted", "2.2.0"},
	} {
		if _, err := r.For(args[0], args[1], args[2]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func newUpdater(t *testing.T, served []byte) (*Updater, *[]string) {
	t.Helper()
	var mu sync.Mutex
	warned := &[]string{}
	return &Updater{
		Dir: t.TempDir(), Key: testKey.Public().(ed25519.PublicKey),
		Platform: "windows-amd64", Edition: "selfhosted", Current: "2.1.0",
		Fetch: func(_ context.Context, version, name string) (io.ReadCloser, error) {
			if version != "2.1.1" || name != "Setup-2.1.1.exe" {
				return nil, errors.New("wrong file asked for")
			}
			return io.NopCloser(bytes.NewReader(served)), nil
		},
		Warn: func(m string) { mu.Lock(); *warned = append(*warned, m); mu.Unlock() },
	}, warned
}

func waitState(t *testing.T, u *Updater, want string) Status {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := u.Status()
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %s (%s), want %s", st.State, st.Error, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUpdaterHandsOver(t *testing.T) {
	installer := []byte("MZ the new node")
	u, warned := newUpdater(t, installer)
	s := testRelease(t, "2.1.1", installer)
	if _, err := u.Start(s, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Start(s, 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("second start: %v", err)
	}
	st := waitState(t, u, StateInstalling)
	if st.Downloaded != int64(len(installer)) {
		t.Fatalf("downloaded %d", st.Downloaded)
	}
	if len(*warned) != 1 || !strings.Contains((*warned)[0], "restarts in 1 second for") {
		t.Fatalf("warnings: %q", *warned)
	}

	// The service's side.
	req, ok, err := TakeRequest(u.Dir)
	if err != nil || !ok {
		t.Fatalf("request: %v %v", ok, err)
	}
	p, rel, err := Check(u.Dir, req, u.Key, "windows-amd64", "selfhosted", "2.1.0")
	if err != nil || rel.Version != "2.1.1" || filepath.Base(p) != "Setup-2.1.1.exe" {
		t.Fatalf("check: %v %v %v", p, rel, err)
	}
	if _, ok, _ := TakeRequest(u.Dir); ok {
		t.Fatal("the request is still there")
	}
	// The installer was swapped after the node checked it.
	if err := os.WriteFile(p, []byte("MZ evil node...."), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Check(u.Dir, req, u.Key, "windows-amd64", "selfhosted", "2.1.0"); err == nil {
		t.Fatal("accepted a swapped installer")
	}

	// The service reports a failure; the node shows it.
	if err := os.WriteFile(filepath.Join(u.Dir, ResultFile), []byte(`{"version":"2.1.1","error":"refused: no"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := u.Status(); st.State != StateFailed || st.Error != "refused: no" {
		t.Fatalf("status %+v", st)
	}
}

func TestUpdaterRejectsBadDownloads(t *testing.T) {
	installer := []byte("MZ the new node")
	for name, served := range map[string][]byte{
		"changed":   []byte("MZ the evil one"),
		"too long":  append(append([]byte{}, installer...), 'x'),
		"too short": installer[:4],
	} {
		u, _ := newUpdater(t, served)
		if _, err := u.Start(testRelease(t, "2.1.1", installer), 0); err != nil {
			t.Fatal(err)
		}
		st := waitState(t, u, StateFailed)
		t.Logf("%s: %s", name, st.Error)
		if _, err := os.Stat(filepath.Join(u.Dir, RequestFile)); err == nil {
			t.Errorf("%s: handed over", name)
		}
		entries, _ := os.ReadDir(u.Dir)
		if len(entries) != 0 {
			t.Errorf("%s: left %d files", name, len(entries))
		}
	}
}

func TestUpdaterRefusesBeforeStarting(t *testing.T) {
	u, _ := newUpdater(t, nil)
	if _, err := u.Start(testRelease(t, "2.1.0", []byte("x")), 0); err == nil {
		t.Fatal("accepted the running version")
	}
	other := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{8}, ed25519.SeedSize))
	s, _ := Sign(Release{Product: Product, Platform: "windows-amd64", Version: "2.1.1",
		Files: map[string]File{"selfhosted": {Name: "a.exe", SHA256: strings.Repeat("a", 64), Size: 1}}}, other)
	if _, err := u.Start(s, 0); !errors.Is(err, ErrSignature) {
		t.Fatalf("other key: %v", err)
	}
	if u.Status().State != StateIdle {
		t.Fatalf("state %s", u.Status().State)
	}
}
