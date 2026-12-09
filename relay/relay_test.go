package relay

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeSecret = "0123456789abcdef0123456789abcdef"

// fakeBins writes stand-ins for playit, playitd and pangolin into a temp dir. The
// agents record how they were started into out/ and then run until killed.
func fakeBins(t *testing.T) (bin, out string) {
	t.Helper()
	bin, out = t.TempDir(), t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("playit", `
case "$1 $2" in
  "claim generate") echo "abc123def0" ;;
  "claim url") echo "https://playit.gg/claim/$3" ;;
  "claim exchange")
    echo "Waiting for claim code \"$3\" to be approved"
    [ -f "`+out+`/reject" ] && exit 1
    echo "`+fakeSecret+`" ;;
  *) exit 2 ;;
esac
`)
	write("playitd", `
echo "$@" > "`+out+`/playitd.args"
cat "$2" > "`+out+`/playitd.secret"
echo "playitd running"
trap 'exit 0' TERM
while true; do sleep 0.05; done
`)
	write("pangolin", `
env | grep -E '^(SITE_|PANGOLIN_)' | sort > "`+out+`/pangolin.env"
echo "$@" > "`+out+`/pangolin.args"
trap 'exit 0' TERM
while true; do sleep 0.05; done
`)
	return bin, out
}

func newTestManager(t *testing.T, dir string, key ed25519.PrivateKey, bin string) *Manager {
	t.Helper()
	m, err := NewManager(Options{
		Dir: dir, RunDir: filepath.Join(dir, "run"), Identity: key,
		PlayitCLI: filepath.Join(bin, "playit"), Playitd: filepath.Join(bin, "playitd"),
		Pangolin: filepath.Join(bin, "pangolin"), Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func testKey(t *testing.T) ed25519.PrivateKey {
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readFile(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

func TestDefaultsToDirect(t *testing.T) {
	bin, _ := fakeBins(t)
	m := newTestManager(t, t.TempDir(), testKey(t), bin)
	m.Start(context.Background())
	defer m.Stop()
	if st := m.Status(); st.Provider != ProviderDirect || st.State != StateOK || st.Agent != nil {
		t.Fatalf("status = %+v", st)
	}
}

func TestPlayitLinkStoresSecretEncryptedAndStartsAgent(t *testing.T) {
	bin, out := fakeBins(t)
	dir, key := t.TempDir(), testKey(t)
	m := newTestManager(t, dir, key, bin)
	m.Start(context.Background())
	defer m.Stop()

	if err := m.Configure(ProviderPlayit, nil); err != nil {
		t.Fatal(err)
	}
	if st := m.Status(); st.State != StateNotLinked {
		t.Fatalf("before linking: %+v", st)
	}

	u, err := m.LinkPlayit()
	if err != nil {
		t.Fatal(err)
	}
	if u != "https://playit.gg/claim/abc123def0" {
		t.Fatalf("claim url = %q", u)
	}
	waitFor(t, "the agent to start", func() bool { return readFile(filepath.Join(out, "playitd.secret")) == fakeSecret })

	st := m.Status()
	if !st.Playit.Linked || st.Playit.Claim != ClaimLinked {
		t.Fatalf("after linking: %+v", st.Playit)
	}
	if !strings.Contains(readFile(filepath.Join(out, "playitd.args")), "--secret-path") {
		t.Fatal("playitd must read the secret from a file, not the command line")
	}
	if raw := readFile(filepath.Join(dir, "relay.json")); strings.Contains(raw, fakeSecret) || !strings.Contains(raw, `"provider": "playit"`) {
		t.Fatalf("relay.json must hold the secret encrypted:\n%s", raw)
	}
	if fi, err := os.Stat(filepath.Join(dir, "relay.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("relay.json mode: %v %v", fi.Mode(), err)
	}

	m.Stop()
	if _, err := os.Stat(filepath.Join(dir, "run", "playit.secret")); !os.IsNotExist(err) {
		t.Fatal("the decrypted secret must be removed when the agent stops")
	}
}

func TestAgentComesBackAfterRestart(t *testing.T) {
	bin, out := fakeBins(t)
	dir, key := t.TempDir(), testKey(t)
	m := newTestManager(t, dir, key, bin)
	m.Start(context.Background())
	if err := m.Configure(ProviderPangolin, &PangolinCredentials{Endpoint: "https://pangolin.example.com", SiteID: "site-1", Secret: "s3cret-value"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "pangolin", func() bool { return readFile(filepath.Join(out, "pangolin.env")) != "" })
	m.Stop()
	_ = os.Remove(filepath.Join(out, "pangolin.env"))

	// Same identity, fresh process: like the node service starting after a reboot.
	m2 := newTestManager(t, dir, key, bin)
	m2.Start(context.Background())
	defer m2.Stop()
	waitFor(t, "pangolin after restart", func() bool { return readFile(filepath.Join(out, "pangolin.env")) != "" })

	env := readFile(filepath.Join(out, "pangolin.env"))
	for _, want := range []string{"PANGOLIN_ENDPOINT=https://pangolin.example.com", "SITE_ID=site-1", "SITE_SECRET=s3cret-value"} {
		if !strings.Contains(env, want) {
			t.Fatalf("pangolin env missing %q:\n%s", want, env)
		}
	}
	if args := readFile(filepath.Join(out, "pangolin.args")); args != "up site" || strings.Contains(args, "s3cret") {
		t.Fatalf("pangolin args = %q", args)
	}
}

func TestSecretsNeedTheSameIdentity(t *testing.T) {
	bin, _ := fakeBins(t)
	dir := t.TempDir()
	m := newTestManager(t, dir, testKey(t), bin)
	if err := m.Configure(ProviderPangolin, &PangolinCredentials{Endpoint: "https://p.example.com", SiteID: "x", Secret: "y"}); err != nil {
		t.Fatal(err)
	}
	m.Stop()
	other := newTestManager(t, dir, testKey(t), bin)
	if _, ok := other.processLocked(); ok {
		t.Fatal("a different identity key must not decrypt the stored secret")
	}
}

func TestRejectedClaim(t *testing.T) {
	bin, out := fakeBins(t)
	_ = os.WriteFile(filepath.Join(out, "reject"), nil, 0o644)
	m := newTestManager(t, t.TempDir(), testKey(t), bin)
	m.Start(context.Background())
	defer m.Stop()
	if _, err := m.LinkPlayit(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the claim to fail", func() bool { return m.claimState() == ClaimFailed })
}

func (m *Manager) claimState() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claim == nil {
		return ""
	}
	return m.claim.state
}

func TestConfigureValidates(t *testing.T) {
	bin, _ := fakeBins(t)
	m := newTestManager(t, t.TempDir(), testKey(t), bin)
	if err := m.Configure("ngrok", nil); err != ErrUnknownProvider {
		t.Fatalf("err = %v", err)
	}
	if err := m.Configure(ProviderPangolin, &PangolinCredentials{Endpoint: "ftp://x", SiteID: "a", Secret: "b"}); err == nil {
		t.Fatal("expected an endpoint error")
	}
}

func TestMissingAgentIsReported(t *testing.T) {
	bin, _ := fakeBins(t)
	m := newTestManager(t, t.TempDir(), testKey(t), bin)
	m.opts.Pangolin = filepath.Join(bin, "does-not-exist")
	_ = m.Configure(ProviderPangolin, &PangolinCredentials{Endpoint: "https://p.example.com", SiteID: "a", Secret: "b"})
	if st := m.Status(); st.State != StateMissingAgent {
		t.Fatalf("status = %+v", st)
	}
}

func TestSupervisorRestartsCrashingProcess(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "crash")
	_ = os.WriteFile(script, []byte("#!/bin/sh\necho run >> "+filepath.Join(dir, "runs")+"\nexit 1\n"), 0o755)
	var mu sync.Mutex
	var logs []string
	s := NewSupervisor(Process{Name: "crash", Path: script}, func(f string, a ...any) {
		mu.Lock()
		logs = append(logs, f)
		mu.Unlock()
	})
	s.MinBackoff, s.MaxBackoff = 10*time.Millisecond, 20*time.Millisecond
	s.Start(context.Background())
	waitFor(t, "three restarts", func() bool { return s.State().Restarts >= 3 })
	s.Stop()
	if n := strings.Count(readFile(filepath.Join(dir, "runs")), "run"); n < 3 {
		t.Fatalf("ran %d times", n)
	}
	if st := s.State(); st.Running || st.LastError == "" {
		t.Fatalf("state = %+v", st)
	}
}
