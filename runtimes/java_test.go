package runtimes

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// adoptium serves the assets API and the downloads. jreVersions lists the
// versions that have a JRE; others only have a JDK.
func adoptium(t *testing.T, archive []byte, checksum string, jreVersions map[string]bool, downloads *atomic.Int32) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v3/assets/latest/"):
			version := strings.Split(r.URL.Path, "/")[4]
			q := r.URL.Query()
			if q.Get("os") != "windows" || q.Get("architecture") != "x64" || q.Get("vendor") != "eclipse" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			if q.Get("image_type") == "jre" && !jreVersions[version] {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_ = json.NewEncoder(w).Encode([]any{map[string]any{
				"release_name": "jdk-" + version + ".0.1+1",
				"binary": map[string]any{"package": map[string]any{
					"name":     "OpenJDK" + version + "U-" + q.Get("image_type") + "_x64_windows_hotspot.zip",
					"link":     srv.URL + "/download/" + version + "/" + q.Get("image_type"),
					"checksum": checksum,
					"size":     len(archive),
				}},
			}})
		case strings.HasPrefix(r.URL.Path, "/download/"):
			downloads.Add(1)
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestJavaDownloadsVerifiesAndCaches(t *testing.T) {
	archive := makeZip(t, map[string]string{
		"jdk-21.0.1+1-jre/bin/java.exe":     "MZ fake java",
		"jdk-21.0.1+1-jre/lib/modules":      "modules",
		"jdk-21.0.1+1-jre/../../escape.txt": "nope",
	})
	var downloads atomic.Int32
	srv := adoptium(t, archive, sum(archive), map[string]bool{"21": true}, &downloads)
	dir := t.TempDir()
	j := &Java{Dir: dir, API: srv.URL, OS: "windows", Arch: "x64"}

	var messages []string
	exe, err := j.Java(context.Background(), 21, func(m string) { messages = append(messages, m) })
	if err != nil {
		t.Fatal(err)
	}
	if exe != filepath.Join(dir, "java-21", "bin", "java.exe") {
		t.Fatalf("exe = %s", exe)
	}
	if b, _ := os.ReadFile(exe); string(b) != "MZ fake java" {
		t.Fatalf("java.exe = %q", b)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.txt")); err == nil {
		t.Fatal("an archive entry escaped the runtime directory")
	}
	if len(messages) != 2 || !strings.Contains(messages[0], "Downloading Java 21") {
		t.Fatalf("messages = %q", messages)
	}

	// Cached: no second download.
	if _, err := j.Java(context.Background(), 21, nil); err != nil {
		t.Fatal(err)
	}
	if n := downloads.Load(); n != 1 {
		t.Fatalf("%d downloads", n)
	}
}

func TestJavaFallsBackToJDK(t *testing.T) {
	archive := makeZip(t, map[string]string{"jdk-16.0.2+7/bin/java.exe": "jdk"})
	var downloads atomic.Int32
	srv := adoptium(t, archive, sum(archive), nil, &downloads)
	j := &Java{Dir: t.TempDir(), API: srv.URL, OS: "windows", Arch: "x64"}
	if _, err := j.Java(context.Background(), 16, nil); err != nil {
		t.Fatal(err)
	}
}

func TestJavaRejectsBadChecksum(t *testing.T) {
	archive := makeZip(t, map[string]string{"jdk/bin/java.exe": "evil"})
	var downloads atomic.Int32
	srv := adoptium(t, archive, strings.Repeat("0", 64), map[string]bool{"17": true}, &downloads)
	dir := t.TempDir()
	j := &Java{Dir: dir, API: srv.URL, OS: "windows", Arch: "x64"}
	_, err := j.Java(context.Background(), 17, nil)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("got %v", err)
	}
	if j.Installed(17) != "" {
		t.Fatal("a runtime with a bad checksum was installed")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("left behind %v", entries)
	}
}

func TestJavaRejectsBadVersions(t *testing.T) {
	j := &Java{Dir: t.TempDir(), API: "http://127.0.0.1:1"}
	for _, v := range []int{0, 7, 100} {
		if _, err := j.Java(context.Background(), v, nil); err == nil {
			t.Errorf("version %d accepted", v)
		}
	}
}
