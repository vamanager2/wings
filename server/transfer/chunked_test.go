package transfer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/internal/progress"
	"github.com/pterodactyl/wings/server/filesystem"
)

var testSessionID = strings.Repeat("s", 43)

// fakeDestination answers like a node that takes transfers in chunks.
type fakeDestination struct {
	mu        sync.Mutex
	data      bytes.Buffer
	puts      int
	completed bool
	aborted   bool
	// put, when set, may answer a chunk itself after it was stored, or instead of it.
	put func(n int, w http.ResponseWriter, stored func() bool) bool
}

func (d *fakeDestination) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/transfers/session":
		if r.Header.Get("Authorization") != "Bearer jwt" {
			reply(http.StatusUnauthorized, map[string]string{"error": "no"})
			return
		}
		reply(http.StatusCreated, map[string]any{"id": testSessionID, "chunk_size": 1 << 20, "received": 0})
	case r.Method == http.MethodPut && r.URL.Path == "/api/transfers/session/"+testSessionID:
		d.puts++
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		body, _ := io.ReadAll(r.Body)
		stored := func() bool {
			if offset != d.data.Len() {
				return false
			}
			d.data.Write(body)
			return true
		}
		if d.put != nil && d.put(d.puts, w, stored) {
			return
		}
		if !stored() {
			reply(http.StatusConflict, map[string]any{"error": "out of order", "received": d.data.Len()})
			return
		}
		reply(http.StatusOK, map[string]any{"received": d.data.Len()})
	case r.Method == http.MethodPost && r.URL.Path == "/api/transfers/session/"+testSessionID+"/complete":
		var in struct {
			Size     int    `json:"size"`
			Checksum string `json:"checksum"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		sum := sha256.Sum256(d.data.Bytes())
		if in.Size != d.data.Len() || in.Checksum != hex.EncodeToString(sum[:]) {
			reply(http.StatusBadRequest, map[string]string{"error": "checksums don't match"})
			return
		}
		d.completed = true
		reply(http.StatusAccepted, map[string]any{"received": in.Size})
	case r.Method == http.MethodPost && r.URL.Path == "/api/transfers/session/"+testSessionID+"/abort":
		d.aborted = true
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// newChunkedTest returns a transfer of a server holding 3 MiB that does not compress,
// so that it takes several chunks.
func newChunkedTest(t *testing.T) (*Transfer, *Archive, []byte) {
	t.Helper()
	retryDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() {
		retryDelay = func(a int) time.Duration { return min(time.Duration(1<<a)*time.Second, 30*time.Second) }
	})

	root := t.TempDir()
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "test-token"
	config.Set(cfg)
	content := make([]byte, 3<<20)
	rand.New(rand.NewSource(1)).Read(content)
	require.NoError(t, os.WriteFile(filepath.Join(root, "world.dat"), content, 0o644))
	var fs *filesystem.Filesystem
	fs, err = filesystem.New(root, 0, nil)
	require.NoError(t, err)
	a := &Archive{archive: &filesystem.Archive{Filesystem: fs, Progress: progress.NewProgress(uint64(len(content)))}}
	return New(context.Background(), nil), a, content
}

func unpackFile(t *testing.T, archive []byte, name string) []byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		require.NoError(t, err, "%s is not in the archive", name)
		if strings.TrimPrefix(h.Name, "./") == name {
			b, err := io.ReadAll(tr)
			require.NoError(t, err)
			return b
		}
	}
}

// The archive arrives whole even when an answer is lost and a chunk has to be retried.
func TestPushChunkedSendsArchive(t *testing.T) {
	tr, a, content := newChunkedTest(t)
	d := &fakeDestination{put: func(n int, w http.ResponseWriter, stored func() bool) bool {
		switch n {
		case 2: // stored, but the answer never reaches the source
			stored()
			w.WriteHeader(http.StatusBadGateway)
			return true
		case 3: // the proxy fails before the chunk gets through
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	}}
	srv := httptest.NewServer(d)
	defer srv.Close()

	_, err := tr.pushChunked(context.Background(), srv.URL+"/api/transfers", "Bearer jwt", a)
	require.NoError(t, err)
	assert.True(t, d.completed)
	assert.False(t, d.aborted)
	assert.GreaterOrEqual(t, d.puts, 5, "three or more chunks and two retries")
	assert.Equal(t, content, unpackFile(t, d.data.Bytes(), "world.dat"))
}

// A destination that predates chunked transfers gets the archive the old way.
func TestPushChunkedOldDestination(t *testing.T) {
	tr, a, _ := newChunkedTest(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	_, err := tr.pushChunked(context.Background(), srv.URL+"/api/transfers", "Bearer jwt", a)
	require.ErrorIs(t, err, errNoSessions)
}

// A destination that refuses the transfer fails it, and is not tried the old way.
func TestPushChunkedRefused(t *testing.T) {
	tr, a, _ := newChunkedTest(t)
	srv := httptest.NewServer(&fakeDestination{})
	defer srv.Close()

	_, err := tr.pushChunked(context.Background(), srv.URL+"/api/transfers", "Bearer expired", a)
	require.Error(t, err)
	assert.False(t, errors.Is(err, errNoSessions))
	assert.Contains(t, err.Error(), "401")
}

// A transfer that cannot get through is given up after a few tries, and the
// destination told to discard it.
func TestPushChunkedGivesUp(t *testing.T) {
	for name, put := range map[string]func(int, http.ResponseWriter, func() bool) bool{
		"keeps failing": func(_ int, w http.ResponseWriter, _ func() bool) bool {
			w.WriteHeader(http.StatusBadGateway)
			return true
		},
		"stopped by the destination": func(_ int, w http.ResponseWriter, _ func() bool) bool {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"The transfer is no longer receiving data."}`)
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr, a, _ := newChunkedTest(t)
			d := &fakeDestination{put: put}
			srv := httptest.NewServer(d)
			defer srv.Close()

			_, err := tr.pushChunked(context.Background(), srv.URL+"/api/transfers", "Bearer jwt", a)
			require.Error(t, err)
			assert.True(t, d.aborted)
			assert.False(t, d.completed)
			if name == "keeps failing" {
				assert.Equal(t, chunkAttempts, d.puts)
			} else {
				assert.Equal(t, 1, d.puts)
			}
		})
	}
}
