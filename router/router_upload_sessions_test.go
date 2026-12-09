package router

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

type sessionReply struct {
	ID        string `json:"id"`
	Size      int64  `json:"size"`
	Received  int64  `json:"received"`
	ChunkSize int64  `json:"chunk_size"`
	Complete  bool   `json:"complete"`
	Error     string `json:"error"`
}

func doJSON(t *testing.T, method, url string, body io.Reader, contentType string) (int, sessionReply) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	require.NoError(t, err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	var out sessionReply
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (u *uploadTest) startSession(t *testing.T, token, name string, size int64) (int, sessionReply) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"name": name, "directory": "/worlds", "size": size})
	return doJSON(t, http.MethodPost, u.url+"/upload/session?token="+token, bytes.NewReader(b), "application/json")
}

func (u *uploadTest) chunk(t *testing.T, id string, offset int64, data []byte) (int, sessionReply) {
	t.Helper()
	return doJSON(t, http.MethodPut, u.url+"/upload/session/"+id+"?offset="+strconv.FormatInt(offset, 10), bytes.NewReader(data), "application/octet-stream")
}

func TestChunkedUploadAssemblesFile(t *testing.T) {
	u := newUploadTest(t, 10, 0)
	content := bytes.Repeat([]byte("0123456789"), 100_000) // 1 MB
	status, s := u.startSession(t, u.token(t), "world.zip", int64(len(content)))
	require.Equal(t, http.StatusCreated, status, s.Error)
	require.Len(t, s.ID, 43)
	require.Equal(t, MaxUploadChunk, s.ChunkSize)

	const chunk = 300_000
	for off := 0; off < len(content); off += chunk {
		end := min(off+chunk, len(content))
		status, r := u.chunk(t, s.ID, int64(off), content[off:end])
		require.Equal(t, http.StatusOK, status, r.Error)
		require.Equal(t, int64(end), r.Received)
		require.Equal(t, end == len(content), r.Complete)
	}

	got, err := os.ReadFile(filepath.Join(u.root, "worlds", "world.zip"))
	require.NoError(t, err)
	require.Equal(t, content, got)

	// The session is gone once complete.
	status, _ = doJSON(t, http.MethodGet, u.url+"/upload/session/"+s.ID, nil, "")
	require.Equal(t, http.StatusNotFound, status)
}

func TestChunkedUploadResumesFromReceived(t *testing.T) {
	u := newUploadTest(t, 10, 0)
	content := []byte("hello resumable world")
	_, s := u.startSession(t, u.token(t), "notes.txt", int64(len(content)))

	status, _ := u.chunk(t, s.ID, 0, content[:5])
	require.Equal(t, http.StatusOK, status)

	// A retry of an old chunk (or a skipped one) is refused with the real position.
	status, r := u.chunk(t, s.ID, 0, content[:5])
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, int64(5), r.Received)
	status, r = u.chunk(t, s.ID, 10, content[10:])
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, int64(5), r.Received)

	// The client asks where to continue, then finishes.
	status, r = doJSON(t, http.MethodGet, u.url+"/upload/session/"+s.ID, nil, "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, int64(5), r.Received)
	status, r = u.chunk(t, s.ID, 5, content[5:])
	require.Equal(t, http.StatusOK, status)
	require.True(t, r.Complete)

	got, err := os.ReadFile(filepath.Join(u.root, "worlds", "notes.txt"))
	require.NoError(t, err)
	require.Equal(t, content, got)
}

func TestChunkedUploadLimits(t *testing.T) {
	u := newUploadTest(t, 1, 0)

	// Declared size over the upload limit.
	status, r := u.startSession(t, u.token(t), "big.bin", 2<<20)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, r.Error, "maximum file upload size")

	// Sending more than declared.
	_, s := u.startSession(t, u.token(t), "small.bin", 4)
	status, _ = u.chunk(t, s.ID, 0, []byte("too many bytes"))
	require.Equal(t, http.StatusBadRequest, status)
	_, err := os.Stat(filepath.Join(u.root, "worlds", "small.bin"))
	require.ErrorIs(t, err, os.ErrNotExist)

	// Path tricks in the name.
	for _, name := range []string{"../escape.txt", "a/b.txt", "", ".."} {
		status, _ = u.startSession(t, u.token(t), name, 1)
		require.Equal(t, http.StatusBadRequest, status, name)
	}
}

func TestChunkedUploadRespectsDiskLimit(t *testing.T) {
	u := newUploadTest(t, 10, 1)
	status, _ := u.startSession(t, u.token(t), "big.bin", 2<<20)
	require.GreaterOrEqual(t, status, http.StatusBadRequest)
}

func TestChunkedUploadTokenIsSingleUse(t *testing.T) {
	u := newUploadTest(t, 10, 0)
	token := u.token(t)
	status, _ := u.startSession(t, token, "a.txt", 1)
	require.Equal(t, http.StatusCreated, status)
	status, _ = u.startSession(t, token, "b.txt", 1)
	require.Equal(t, http.StatusNotFound, status)

	status, _ = u.startSession(t, "not-a-token", "c.txt", 1)
	require.GreaterOrEqual(t, status, http.StatusBadRequest)
}

func TestChunkedUploadCancelAndEmptyFile(t *testing.T) {
	u := newUploadTest(t, 10, 0)
	_, s := u.startSession(t, u.token(t), "cancel.txt", 10)
	status, _ := doJSON(t, http.MethodDelete, u.url+"/upload/session/"+s.ID, nil, "")
	require.Equal(t, http.StatusNoContent, status)
	status, _ = u.chunk(t, s.ID, 0, []byte("0123456789"))
	require.Equal(t, http.StatusNotFound, status)

	status, r := u.startSession(t, u.token(t), "empty.txt", 0)
	require.Equal(t, http.StatusCreated, status)
	require.True(t, r.Complete)
	fi, err := os.Stat(filepath.Join(u.root, "worlds", "empty.txt"))
	require.NoError(t, err)
	require.Zero(t, fi.Size())
}
