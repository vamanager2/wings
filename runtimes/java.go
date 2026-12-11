// Package runtimes downloads and keeps the language runtimes that servers on a
// native node need. Docker nodes get them from the egg's image instead.
package runtimes

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// DefaultAdoptiumAPI is the Eclipse Adoptium API, which lists the Eclipse
// Temurin builds of OpenJDK.
const DefaultAdoptiumAPI = "https://api.adoptium.net"

// maxDownload bounds a runtime download (a JDK is about 200 MB).
const maxDownload = 512 << 20

// Java provides Eclipse Temurin Java runtimes, one per feature version,
// downloaded on first use into Dir/java-<version>.
type Java struct {
	Dir string
	// API is the Adoptium API base URL; DefaultAdoptiumAPI if empty.
	API string
	// OS and Arch name the build to download in Adoptium's terms ("windows",
	// "x64"). They default to the platform the node runs on.
	OS, Arch string
	Client   *http.Client

	mu    sync.Mutex
	locks map[int]*sync.Mutex
}

func (j *Java) os() string {
	if j.OS != "" {
		return j.OS
	}
	switch runtime.GOOS {
	case "darwin":
		return "mac"
	default:
		return runtime.GOOS
	}
}

func (j *Java) arch() string {
	if j.Arch != "" {
		return j.Arch
	}
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "aarch64"
	default:
		return runtime.GOARCH
	}
}

func (j *Java) client() *http.Client {
	if j.Client != nil {
		return j.Client
	}
	return &http.Client{Timeout: 30 * time.Minute}
}

func (j *Java) lock(version int) *sync.Mutex {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.locks == nil {
		j.locks = map[int]*sync.Mutex{}
	}
	if j.locks[version] == nil {
		j.locks[version] = &sync.Mutex{}
	}
	return j.locks[version]
}

func (j *Java) javaExe(dir string) string {
	name := "java"
	if j.os() == "windows" {
		name = "java.exe"
	}
	return filepath.Join(dir, "bin", name)
}

// installedMarker records which release is installed in a runtime directory.
const installedMarker = ".vam2-release"

// Installed returns the java executable of an installed runtime, or "".
func (j *Java) Installed(version int) string {
	dir := filepath.Join(j.Dir, fmt.Sprintf("java-%d", version))
	if _, err := os.Stat(filepath.Join(dir, installedMarker)); err != nil {
		return ""
	}
	exe := j.javaExe(dir)
	if _, err := os.Stat(exe); err != nil {
		return ""
	}
	return exe
}

// Java returns the java executable for a feature version, downloading the
// runtime first if it is not installed yet.
func (j *Java) Java(ctx context.Context, version int, progress func(string)) (string, error) {
	if version < 8 || version > 99 {
		return "", fmt.Errorf("java %d is not a Java version", version)
	}
	if exe := j.Installed(version); exe != "" {
		return exe, nil
	}
	l := j.lock(version)
	l.Lock()
	defer l.Unlock()
	if exe := j.Installed(version); exe != "" {
		return exe, nil
	}
	if progress == nil {
		progress = func(string) {}
	}

	asset, err := j.findAsset(ctx, version)
	if err != nil {
		return "", err
	}
	progress(fmt.Sprintf("Downloading Java %d (%s, %d MB). This only happens once.", version, asset.Release, asset.Size>>20))

	if err := os.MkdirAll(j.Dir, 0o755); err != nil {
		return "", err
	}
	archive, err := os.CreateTemp(j.Dir, "download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	if err := j.download(ctx, asset, archive); err != nil {
		return "", err
	}

	dir := filepath.Join(j.Dir, fmt.Sprintf("java-%d", version))
	staging := dir + ".new"
	_ = os.RemoveAll(staging)
	if strings.HasSuffix(asset.Name, ".zip") {
		err = extractZip(archive, staging)
	} else {
		err = extractTarGz(archive, staging)
	}
	if err != nil {
		_ = os.RemoveAll(staging)
		return "", fmt.Errorf("unpacking Java %d: %w", version, err)
	}
	if _, err := os.Stat(j.javaExe(staging)); err != nil {
		_ = os.RemoveAll(staging)
		return "", fmt.Errorf("the Java %d download has no %s", version, filepath.Base(j.javaExe(staging)))
	}
	if err := os.WriteFile(filepath.Join(staging, installedMarker), []byte(asset.Release+"\n"), 0o644); err != nil {
		return "", err
	}
	_ = os.RemoveAll(dir)
	if err := os.Rename(staging, dir); err != nil {
		return "", err
	}
	progress(fmt.Sprintf("Java %d is ready.", version))
	return j.javaExe(dir), nil
}

type javaAsset struct {
	Release  string
	Name     string
	Link     string
	Checksum string
	Size     int64
}

// findAsset asks Adoptium for the latest build of a version: a JRE if there is
// one, otherwise a JDK (Java 16 only exists as a JDK).
func (j *Java) findAsset(ctx context.Context, version int) (javaAsset, error) {
	api := j.API
	if api == "" {
		api = DefaultAdoptiumAPI
	}
	for _, imageType := range []string{"jre", "jdk"} {
		q := url.Values{
			"architecture": {j.arch()},
			"image_type":   {imageType},
			"os":           {j.os()},
			"vendor":       {"eclipse"},
		}
		u := fmt.Sprintf("%s/v3/assets/latest/%d/hotspot?%s", strings.TrimSuffix(api, "/"), version, q.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return javaAsset{}, err
		}
		req.Header.Set("User-Agent", "VAManager2-Node")
		resp, err := j.client().Do(req)
		if err != nil {
			return javaAsset{}, fmt.Errorf("looking up Java %d: %w", version, err)
		}
		var list []struct {
			ReleaseName string `json:"release_name"`
			Binary      struct {
				Package struct {
					Name     string `json:"name"`
					Link     string `json:"link"`
					Checksum string `json:"checksum"`
					Size     int64  `json:"size"`
				} `json:"package"`
			} `json:"binary"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&list)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
			return javaAsset{}, fmt.Errorf("looking up Java %d: the Adoptium API answered %s", version, resp.Status)
		}
		if err != nil || len(list) == 0 {
			continue
		}
		p := list[0].Binary.Package
		if p.Link == "" || len(p.Checksum) != 64 {
			continue
		}
		return javaAsset{Release: list[0].ReleaseName, Name: p.Name, Link: p.Link, Checksum: strings.ToLower(p.Checksum), Size: p.Size}, nil
	}
	return javaAsset{}, fmt.Errorf("there is no Java %d build for %s/%s", version, j.os(), j.arch())
}

// download writes the asset to w and checks its SHA-256 checksum.
func (j *Java) download(ctx context.Context, a javaAsset, w *os.File) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Link, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "VAManager2-Node")
	resp, err := j.client().Do(req)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", a.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s: %s", a.Name, resp.Status)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, maxDownload+1))
	if err != nil {
		return fmt.Errorf("downloading %s: %w", a.Name, err)
	}
	if n > maxDownload {
		return fmt.Errorf("downloading %s: the file is too large", a.Name)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != a.Checksum {
		return fmt.Errorf("downloading %s: the checksum does not match (got %s, want %s)", a.Name, got, a.Checksum)
	}
	_, err = w.Seek(0, io.SeekStart)
	return err
}

// stripTop removes the archive's top-level directory ("jdk-21.0.5+11-jre/")
// and checks that the rest stays inside the destination.
func stripTop(name string) (string, bool) {
	name = strings.ReplaceAll(name, `\`, "/")
	_, rest, ok := strings.Cut(strings.TrimPrefix(name, "./"), "/")
	if !ok || rest == "" {
		return "", false
	}
	rest = strings.TrimSuffix(rest, "/")
	if !filepath.IsLocal(filepath.FromSlash(rest)) {
		return "", false
	}
	return filepath.FromSlash(rest), true
}

func extractZip(f *os.File, dest string) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(f, st.Size())
	if err != nil {
		return err
	}
	for _, e := range zr.File {
		rel, ok := stripTop(e.Name)
		if !ok {
			continue
		}
		p := filepath.Join(dest, rel)
		if e.FileInfo().IsDir() {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
			continue
		}
		if !e.Mode().IsRegular() {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		r, err := e.Open()
		if err != nil {
			return err
		}
		err = writeFile(p, r, e.Mode().Perm()|0o600)
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func extractTarGz(f *os.File, dest string) error {
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		rel, ok := stripTop(h.Name)
		if !ok {
			continue
		}
		p := filepath.Join(dest, rel)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := writeFile(p, tr, os.FileMode(h.Mode).Perm()|0o600); err != nil { //nolint:gosec // tar modes fit
				return err
			}
		}
	}
}

func writeFile(p string, r io.Reader, mode os.FileMode) error {
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(r, maxDownload)); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
