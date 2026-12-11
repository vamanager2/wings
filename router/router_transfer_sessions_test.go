package router

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/server/transfer"
)

type transferSessionReply struct {
	ID        string `json:"id"`
	ChunkSize int64  `json:"chunk_size"`
	Received  int64  `json:"received"`
	Error     string `json:"error"`
}

func (h *transferHarness) do(method, path, auth string, body []byte) (int, transferSessionReply) {
	h.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if strings.HasSuffix(path, "/complete") {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	var out transferSessionReply
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (h *transferHarness) startTransferSession() transferSessionReply {
	h.t.Helper()
	// Files are given to the node's user, which a test can only do as itself.
	cfg := config.Get()
	cfg.System.User.Uid, cfg.System.User.Gid = os.Getuid(), os.Getgid()
	config.Set(cfg)
	h.t.Cleanup(func() {
		transferSessions.Lock()
		var open []*transferSession
		for _, sess := range transferSessions.m {
			open = append(open, sess)
		}
		transferSessions.Unlock()
		for _, sess := range open {
			sess.trnsfr.Cancel()
			<-sess.done
		}
	})
	status, s := h.do(http.MethodPost, "/api/transfers/session", "Bearer "+signTransferTestToken(h.t, transferTestUUID), nil)
	require.Equal(h.t, http.StatusCreated, status, s.Error)
	require.Len(h.t, s.ID, 43)
	require.Equal(h.t, MaxTransferChunk, s.ChunkSize)
	// The received server would be created in Docker.
	srv, ok := h.mgr.Get(transferTestUUID)
	require.True(h.t, ok)
	srv.Environment = transferTestEnvironment{}
	return s
}

func (h *transferHarness) chunk(id string, offset int64, data []byte) (int, transferSessionReply) {
	return h.do(http.MethodPut, "/api/transfers/session/"+id+"?offset="+strconv.FormatInt(offset, 10), "", data)
}

func (h *transferHarness) complete(id string, size int, checksum string) (int, transferSessionReply) {
	body, _ := json.Marshal(map[string]any{"size": size, "checksum": checksum})
	return h.do(http.MethodPost, "/api/transfers/session/"+id+"/complete", "", body)
}

// waitForOutcome waits for the node to report the transfer to the Panel.
func (h *transferHarness) waitForOutcome() []bool {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.panel.mu.Lock()
		got := append([]bool(nil), h.panel.statuses...)
		h.panel.mu.Unlock()
		if len(got) > 0 {
			time.Sleep(50 * time.Millisecond) // a second report would be a bug
			h.panel.mu.Lock()
			defer h.panel.mu.Unlock()
			return append([]bool(nil), h.panel.statuses...)
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatal("the Panel was never told how the transfer went")
	return nil
}

func stagingIsEmpty(t *testing.T) {
	t.Helper()
	entries, _ := os.ReadDir(transferStagingDir())
	assert.Empty(t, entries, "a received archive was left behind")
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// A server sent in chunks is unpacked once complete, and the Panel told it arrived.
func TestChunkedTransferReceivesServer(t *testing.T) {
	h := newTransferHarness(t, &transferTestPanel{})
	archive := buildTransferTestArchive(t, map[string]string{
		"server.properties": "motd=hello",
		"world/level.dat":   strings.Repeat("x", 10_000),
	})
	s := h.startTransferSession()

	half := len(archive) / 2
	status, r := h.chunk(s.ID, 0, archive[:half])
	require.Equal(t, http.StatusOK, status, r.Error)
	require.Equal(t, int64(half), r.Received)

	// A retry of a chunk that arrived tells the source it did.
	status, r = h.chunk(s.ID, 0, archive[:half])
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, int64(half), r.Received)

	status, r = h.chunk(s.ID, int64(half), archive[half:])
	require.Equal(t, http.StatusOK, status, r.Error)
	require.Equal(t, int64(len(archive)), r.Received)

	status, r = h.complete(s.ID, len(archive), checksum(archive))
	require.Equal(t, http.StatusAccepted, status, r.Error)
	require.Equal(t, []bool{true}, h.waitForOutcome())

	got, err := os.ReadFile(filepath.Join(config.Get().System.Data, transferTestUUID, "world", "level.dat"))
	require.NoError(t, err)
	assert.Len(t, got, 10_000)
	srv, ok := h.mgr.Get(transferTestUUID)
	require.True(t, ok)
	assert.False(t, srv.IsTransferring())
	assert.Nil(t, transfer.Incoming().Get(transferTestUUID))
	stagingIsEmpty(t)

	status, _ = h.chunk(s.ID, int64(len(archive)), []byte("more"))
	assert.Equal(t, http.StatusNotFound, status)
}

// An archive that does not match the checksum is discarded with the server.
func TestChunkedTransferChecksumMismatch(t *testing.T) {
	h := newTransferHarness(t, &transferTestPanel{})
	archive := buildTransferTestArchive(t, map[string]string{"a.txt": "data"})
	s := h.startTransferSession()

	status, _ := h.chunk(s.ID, 0, archive)
	require.Equal(t, http.StatusOK, status)
	status, r := h.complete(s.ID, len(archive), strings.Repeat("0", 64))
	require.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, r.Error, "checksums don't match")

	require.Equal(t, []bool{false}, h.waitForOutcome())
	_, registered := h.mgr.Get(transferTestUUID)
	assert.False(t, registered)
	stagingIsEmpty(t)
}

// Chunks must arrive in order and within the size limit.
func TestChunkedTransferRejectsBadChunks(t *testing.T) {
	h := newTransferHarness(t, &transferTestPanel{})
	s := h.startTransferSession()

	status, r := h.chunk(s.ID, 5, []byte("late"))
	assert.Equal(t, http.StatusConflict, status)
	assert.Equal(t, int64(0), r.Received)

	status, _ = h.chunk(s.ID, 0, make([]byte, MaxTransferChunk+1))
	assert.Equal(t, http.StatusRequestEntityTooLarge, status)

	// Neither left anything behind: the transfer carries on from the start.
	status, r = h.chunk(s.ID, 0, []byte("ok"))
	assert.Equal(t, http.StatusOK, status, r.Error)
	assert.Equal(t, int64(2), r.Received)

	status, _ = h.do(http.MethodPut, "/api/transfers/session/"+strings.Repeat("a", 43)+"?offset=0", "", []byte("x"))
	assert.Equal(t, http.StatusNotFound, status)
}

// Only the Panel's transfer JWT starts a session, and only one per server.
func TestChunkedTransferSessionNeedsToken(t *testing.T) {
	h := newTransferHarness(t, &transferTestPanel{})

	status, _ := h.do(http.MethodPost, "/api/transfers/session", "", nil)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = h.do(http.MethodPost, "/api/transfers/session", "Bearer test-token", nil)
	assert.NotEqual(t, http.StatusCreated, status)
	_, registered := h.mgr.Get(transferTestUUID)
	assert.False(t, registered)

	h.startTransferSession()
	status, _ = h.do(http.MethodPost, "/api/transfers/session", "Bearer "+signTransferTestToken(t, transferTestUUID), nil)
	assert.Equal(t, http.StatusConflict, status)
}

// A transfer the source abandons, the Panel cancels or nobody finishes is cleaned up
// and reported as failed.
func TestChunkedTransferEndsWhenAbandoned(t *testing.T) {
	for name, stop := range map[string]func(h *transferHarness, id string){
		"source aborts": func(h *transferHarness, id string) {
			status, _ := h.do(http.MethodPost, "/api/transfers/session/"+id+"/abort", "", nil)
			require.Equal(h.t, http.StatusNoContent, status)
		},
		"panel cancels": func(h *transferHarness, id string) {
			status, _ := h.do(http.MethodDelete, "/api/transfers/"+transferTestUUID, "Bearer test-token", nil)
			require.Equal(h.t, http.StatusAccepted, status)
		},
		"goes quiet": func(h *transferHarness, id string) {
			sweepTransferSessions(time.Now().Add(transferSessionIdle - time.Minute))
			status, r := h.chunk(id, 7, []byte("!"))
			require.Equal(h.t, http.StatusOK, status, "a transfer was abandoned before it went quiet: %s", r.Error)
			sweepTransferSessions(time.Now().Add(transferSessionIdle + time.Minute))
		},
	} {
		t.Run(name, func(t *testing.T) {
			panel := &transferTestPanel{}
			h := newTransferHarness(t, panel)
			s := h.startTransferSession()
			status, _ := h.chunk(s.ID, 0, []byte("partial"))
			require.Equal(t, http.StatusOK, status)

			stop(h, s.ID)

			require.Equal(t, []bool{false}, h.waitForOutcome())
			_, registered := h.mgr.Get(transferTestUUID)
			assert.False(t, registered)
			assert.Nil(t, transfer.Incoming().Get(transferTestUUID))
			stagingIsEmpty(t)
			status, _ = h.chunk(s.ID, 7, []byte("more"))
			assert.Equal(t, http.StatusNotFound, status)
		})
	}
}
