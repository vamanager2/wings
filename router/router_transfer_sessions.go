package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/router/middleware"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/server/transfer"
)

// Chunked transfers.
//
// A server used to be transferred in one request carrying the whole archive, which the
// proxies in front of the Panel refuse (Cloudflare rejects bodies over 100 MB, and
// transfers to tunnel nodes go through the Panel's domain). The source node now sends it
// in chunks:
//
//	POST /api/transfers/session                 Authorization: Bearer <transfer JWT> -> {"id","chunk_size","received"}
//	PUT  /api/transfers/session/{id}?offset=N   raw bytes, at most MaxTransferChunk; N must equal "received"
//	POST /api/transfers/session/{id}/complete   {"size","checksum"}: the SHA-256 of the whole archive
//	POST /api/transfers/session/{id}/abort
//
// The JWT is checked when the session is created; the random session id then authorizes
// its requests, so a transfer may take longer than the JWT lives. Complete answers as
// soon as the checksum matches and unpacks the archive afterwards; as with a transfer in
// one request, this node then tells the Panel whether the transfer succeeded. A session
// no request reaches for transferSessionIdle is abandoned. The single-request endpoint
// stays for nodes that do not know sessions.

// MaxTransferChunk is the largest chunk accepted, well under Cloudflare's limit and the
// 60 MB the Panel's own proxy allows.
const MaxTransferChunk int64 = 48 << 20

const transferSessionIdle = 15 * time.Minute

var transferSessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

type transferSession struct {
	mu       sync.Mutex
	id       string
	trnsfr   *transfer.Transfer
	manager  *server.Manager
	file     string
	received int64
	sum      hash.Hash
	lastSeen time.Time
	closed   bool          // completing, completed or abandoned: no more chunks
	done     chan struct{} // closed once the outcome is reported
}

var transferSessions = struct {
	sync.Mutex
	m    map[string]*transferSession
	once sync.Once
}{m: map[string]*transferSession{}}

// transferStagingDir holds the archives being received, outside every server's files.
func transferStagingDir() string {
	return filepath.Join(config.Get().System.ArchiveDirectory, "incoming")
}

func startTransferSweeper() {
	transferSessions.once.Do(func() {
		_ = os.RemoveAll(transferStagingDir()) // sessions do not survive a restart
		go func() {
			for range time.Tick(time.Minute) {
				sweepTransferSessions(time.Now())
			}
		}()
	})
}

// sweepTransferSessions abandons sessions that went quiet: the source node stopped
// without saying so.
func sweepTransferSessions(now time.Time) {
	transferSessions.Lock()
	var idle []*transferSession
	for _, sess := range transferSessions.m {
		idle = append(idle, sess)
	}
	transferSessions.Unlock()
	for _, sess := range idle {
		if !sess.mu.TryLock() {
			continue // a chunk is being written
		}
		quiet := !sess.closed && now.Sub(sess.lastSeen) > transferSessionIdle
		sess.mu.Unlock()
		if quiet {
			sess.trnsfr.Log().Warn("no data arrived for the transfer in a while; abandoning it")
			sess.trnsfr.Cancel()
		}
	}
}

// watch ends the session when its transfer is cancelled: by the Panel, the source node
// or the sweeper. Until the archive is complete nothing else runs, so this cleans up.
func (sess *transferSession) watch() {
	select {
	case <-sess.done:
		return
	case <-sess.trnsfr.Context().Done():
	}
	sess.mu.Lock()
	closed := sess.closed
	sess.closed = true
	sess.mu.Unlock()
	if !closed {
		sess.finish(false)
	}
}

// finish removes the session and reports the outcome, like a transfer in one request.
func (sess *transferSession) finish(successful bool) {
	transferSessions.Lock()
	delete(transferSessions.m, sess.id)
	transferSessions.Unlock()
	_ = os.Remove(sess.file)
	completeIncomingTransfer(sess.manager, sess.trnsfr, successful)
	close(sess.done)
}

// append writes one chunk at offset, keeping the running checksum in step. The caller
// holds sess.mu.
func (sess *transferSession) append(offset int64, r io.Reader) (int64, error) {
	if offset != sess.received {
		return 0, errUploadOffset
	}
	f, err := os.OpenFile(sess.file, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	// A chunk cut short is dropped whole, so the checksum must be able to go back too.
	saved, err := sess.sum.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(io.MultiWriter(f, sess.sum), io.LimitReader(r, MaxTransferChunk+1))
	if err == nil && n > MaxTransferChunk {
		err = errChunkTooLarge
	}
	if err != nil {
		_ = f.Truncate(sess.received)
		_ = sess.sum.(encoding.BinaryUnmarshaler).UnmarshalBinary(saved)
		return 0, err
	}
	sess.received += n
	sess.lastSeen = time.Now()
	return n, nil
}

func lookupTransferSession(c *gin.Context) (*transferSession, bool) {
	var sess *transferSession
	if id := c.Param("id"); transferSessionID.MatchString(id) {
		transferSessions.Lock()
		sess = transferSessions.m[id]
		transferSessions.Unlock()
	}
	if sess == nil {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "This transfer does not exist or was abandoned."})
		return nil, false
	}
	return sess, true
}

// POST /api/transfers/session
func postTransferSession(c *gin.Context) {
	u, ok := transferTokenSubject(c)
	if !ok {
		return
	}
	startTransferSweeper()
	manager := middleware.ExtractManager(c)

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	if err := os.MkdirAll(transferStagingDir(), 0o700); err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	sess := &transferSession{
		id:       base64.RawURLEncoding.EncodeToString(raw),
		manager:  manager,
		sum:      sha256.New(),
		lastSeen: time.Now(),
		done:     make(chan struct{}),
	}
	sess.file = filepath.Join(transferStagingDir(), sess.id+".tar.gz")
	f, err := os.OpenFile(sess.file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	_ = f.Close()

	// The transfer outlives this request.
	trnsfr, ok := beginIncomingTransfer(c, manager, u, context.Background())
	if !ok {
		_ = os.Remove(sess.file)
		return
	}
	sess.trnsfr = trnsfr
	transferSessions.Lock()
	transferSessions.m[sess.id] = sess
	transferSessions.Unlock()
	go sess.watch()

	trnsfr.Log().WithField("session", sess.id[:8]).Info("receiving a server transfer in chunks")
	c.JSON(http.StatusCreated, gin.H{"id": sess.id, "chunk_size": MaxTransferChunk, "received": 0})
}

// PUT /api/transfers/session/:id?offset=N
func putTransferChunk(c *gin.Context) {
	sess, ok := lookupTransferSession(c)
	if !ok {
		return
	}
	middleware.ClearDeadlines(c)

	offset, err := strconv.ParseInt(c.Query("offset"), 10, 64)
	if err != nil || offset < 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "A numeric offset is required."})
		return
	}
	if !sess.mu.TryLock() {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "Another chunk of this transfer is still being written."})
		return
	}
	defer sess.mu.Unlock()
	if sess.closed {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "The transfer is no longer receiving data."})
		return
	}

	switch _, err := sess.append(offset, c.Request.Body); {
	case errors.Is(err, errUploadOffset):
		// Also what a retry of a chunk that did arrive gets: the source compares "received".
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "The chunk does not continue the transfer.", "received": sess.received})
	case errors.Is(err, errChunkTooLarge):
		c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf("Chunks may be at most %d MB.", MaxTransferChunk>>20)})
	case err != nil:
		sess.trnsfr.Log().WithError(err).Debug("transfer chunk interrupted")
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "The chunk was interrupted.", "received": sess.received})
	default:
		c.JSON(http.StatusOK, gin.H{"received": sess.received})
	}
}

// POST /api/transfers/session/:id/complete
func postTransferComplete(c *gin.Context) {
	sess, ok := lookupTransferSession(c)
	if !ok {
		return
	}
	var in struct {
		Size     int64  `json:"size"`
		Checksum string `json:"checksum"`
	}
	if err := c.BindJSON(&in); err != nil {
		return
	}

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "The transfer is no longer receiving data."})
		return
	}
	actual := hex.EncodeToString(sess.sum.Sum(nil))
	if in.Size != sess.received || in.Checksum != actual {
		received := sess.received
		sess.mu.Unlock()
		err := fmt.Errorf("checksums don't match: the source sent %d bytes hashing to %s, the %d bytes received hash to %s",
			in.Size, in.Checksum, received, actual)
		sess.trnsfr.Log().WithError(err).Error("transfer failed")
		sess.trnsfr.Cancel()
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	sess.closed = true
	sess.mu.Unlock()

	// Unpacking a large server takes longer than proxies wait for an answer, so it happens
	// after this request; the Panel hears the outcome from this node.
	go func() {
		err := unpackTransfer(sess)
		if err != nil {
			sess.trnsfr.Log().WithError(err).Error("failed to unpack the transferred server")
		}
		sess.finish(err == nil)
	}()
	c.JSON(http.StatusAccepted, gin.H{"received": in.Size})
}

func unpackTransfer(sess *transferSession) error {
	f, err := os.Open(sess.file)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := sess.trnsfr.Server.EnsureDataDirectoryExists(); err != nil {
		return err
	}
	if err := sess.trnsfr.Server.Filesystem().ExtractTransfer(sess.trnsfr.Context(), f); err != nil {
		return err
	}
	return sess.trnsfr.Server.CreateEnvironment()
}

// POST /api/transfers/session/:id/abort
func postTransferAbort(c *gin.Context) {
	sess, ok := lookupTransferSession(c)
	if !ok {
		return
	}
	sess.trnsfr.Log().Info("the source node abandoned the transfer")
	sess.trnsfr.Cancel()
	c.Status(http.StatusNoContent)
}
