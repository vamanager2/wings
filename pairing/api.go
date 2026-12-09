package pairing

import (
	"github.com/pterodactyl/wings/tunnel"

	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Product is what a VAManager 2.0 Panel reports from /api/node/hello.
const Product = "vamanager2"

// HelloInfo is the Panel's answer to GET /api/node/hello.
type HelloInfo struct {
	Product string `json:"product"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Edition string `json:"edition"`
	Pairing bool   `json:"pairing"`
}

// ErrNotAPanel means the URL answered, but not as a VAManager 2.0 Panel.
var ErrNotAPanel = errors.New("that address is not a VAManager 2.0 Panel")

// API talks to the Panel's public node endpoints.
type API struct {
	PanelURL string
	HTTP     *http.Client
}

func (a *API) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 45 * time.Second}
}

func (a *API) url(path string) string {
	return strings.TrimRight(a.PanelURL, "/") + path
}

// ValidatePanelURL checks the form of a Panel URL typed by a person.
func ValidatePanelURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("enter the Panel address, for example https://panel.example.com")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

// ErrPairingClosed means the Panel answered but does not accept new nodes.
var ErrPairingClosed = errors.New("this Panel does not accept new nodes right now")

// Hello verifies that PanelURL is a reachable VAManager 2.0 Panel.
func (a *API) Hello(ctx context.Context) (HelloInfo, error) {
	var h HelloInfo
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url("/api/node/hello"), nil)
	if err != nil {
		return h, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.client().Do(req)
	if err != nil {
		return h, fmt.Errorf("could not reach the Panel: %w", err)
	}
	defer resp.Body.Close()
	if block := tunnel.CloudflareBlock(resp); block != nil {
		return h, block
	}
	if resp.StatusCode != http.StatusOK {
		return h, ErrNotAPanel
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&h); err != nil || h.Product != Product {
		return h, ErrNotAPanel
	}
	if !h.Pairing {
		return h, ErrPairingClosed
	}
	return h, nil
}

// SystemInfo is sent with a pairing request so the Panel can fill in the node record.
type SystemInfo struct {
	Hostname   string `json:"hostname"`
	OS         string `json:"os"` // linux | windows-wsl2
	Arch       string `json:"arch"`
	Version    string `json:"version"`
	Edition    string `json:"edition"`
	CPUThreads int    `json:"cpu_threads"`
	MemoryMB   int64  `json:"memory_mb"`
	DiskMB     int64  `json:"disk_mb"`
}

// DetectSystem fills SystemInfo for this machine. dataDir is where server files live.
func DetectSystem(version, edition, dataDir string) SystemInfo {
	host, _ := os.Hostname()
	info := SystemInfo{Hostname: host, OS: "linux", Arch: runtime.GOARCH, Version: version, Edition: edition, CPUThreads: runtime.NumCPU()}
	if isWSL() {
		info.OS = "windows-wsl2"
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				f := strings.Fields(line)
				if len(f) >= 2 {
					kb, _ := strconv.ParseInt(f[1], 10, 64)
					info.MemoryMB = kb / 1024
				}
			}
		}
	}
	for _, dir := range []string{dataDir, "/"} {
		var st syscall.Statfs_t
		if dir != "" && syscall.Statfs(dir, &st) == nil {
			info.DiskMB = int64(st.Blocks) * int64(st.Bsize) / (1 << 20)
			break
		}
	}
	return info
}

func isWSL() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft")
}

// Code is a pairing code issued by the Panel.
type Code struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	PollToken string    `json:"poll_token"`
}

// SignedMessage is the byte string signed for pairing requests (proof the node owns the key).
func SignedMessage(kind, subject string, ts int64) []byte {
	return []byte("vamanager2-" + kind + "-v1\n" + subject + "\n" + strconv.FormatInt(ts, 10))
}

// RequestCode asks the Panel for a new pairing code for this node key.
func (a *API) RequestCode(ctx context.Context, key ed25519.PrivateKey, sys SystemInfo) (Code, error) {
	ts := time.Now().Unix()
	pub := PublicKeyString(key)
	body := map[string]any{
		"public_key": pub,
		"timestamp":  ts,
		"signature":  base64.StdEncoding.EncodeToString(ed25519.Sign(key, SignedMessage("pair", pub, ts))),
		"system":     sys,
	}
	var c Code
	err := a.postJSON(ctx, "/api/node/pairing", "", body, &c)
	if err == nil && (c.ID == "" || c.Code == "" || c.PollToken == "") {
		err = errors.New("panel returned an incomplete pairing code")
	}
	return c, err
}

// PollResult is the state of a pairing code.
type PollResult struct {
	Status        string `json:"status"` // pending | claimed | expired
	NodeUUID      string `json:"node_uuid"`
	Configuration string `json:"configuration"` // config.yml contents, once claimed
}

// Poll waits (long-poll, up to wait) for the code to be claimed.
func (a *API) Poll(ctx context.Context, c Code, wait time.Duration) (PollResult, error) {
	var r PollResult
	u := a.url("/api/node/pairing/"+url.PathEscape(c.ID)) + "?wait=" + strconv.Itoa(int(wait.Seconds()))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return r, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.PollToken)
	resp, err := a.client().Do(req)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	if block := tunnel.CloudflareBlock(resp); block != nil {
		return r, block
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return PollResult{Status: "expired"}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return r, fmt.Errorf("panel returned %d while waiting for the code to be claimed", resp.StatusCode)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r)
	return r, err
}

// Unpair tells the Panel this node is resetting itself (best effort).
func (a *API) Unpair(ctx context.Context, key ed25519.PrivateKey, nodeUUID string) error {
	ts := time.Now().Unix()
	return a.postJSON(ctx, "/api/node/unpair", "", map[string]any{
		"node_uuid": nodeUUID,
		"timestamp": ts,
		"signature": base64.StdEncoding.EncodeToString(ed25519.Sign(key, SignedMessage("unpair", nodeUUID, ts))),
	}, nil)
}

func (a *API) postJSON(ctx context.Context, path, bearer string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url(path), bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := a.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if block := tunnel.CloudflareBlock(resp); block != nil {
		return block
	}
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("panel returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
	}
	return nil
}
