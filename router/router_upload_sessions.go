package router

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apex/log"
	"github.com/gin-gonic/gin"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/internal/models"
	"github.com/pterodactyl/wings/router/middleware"
	"github.com/pterodactyl/wings/router/tokens"
	"github.com/pterodactyl/wings/server"
)

// Chunked, resumable uploads.
//
// Proxies in front of the Panel limit request bodies (Cloudflare rejects bodies over
// 100 MB on the free plan), so large files are sent in chunks:
//
//	POST   /upload/session?token=<upload JWT>  {"name","directory","size"} -> {"id","chunk_size","received"}
//	GET    /upload/session/{id}                -> {"received","size"}   (resume after a dropped connection)
//	PUT    /upload/session/{id}?offset=N       raw bytes, at most MaxUploadChunk; N must equal "received"
//	DELETE /upload/session/{id}                cancel
//
// The upload JWT is spent when the session is created; the random session id then
// authorizes its chunks. Chunks are staged outside the server's files and moved in, with
// the usual upload limit, disk limit and ignore-file checks, when the last one arrives.

// MaxUploadChunk is the largest chunk accepted (50 MiB, well under Cloudflare's limit).
const MaxUploadChunk int64 = 50 << 20

const uploadSessionTTL = 24 * time.Hour

var uploadSessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

var (
	errUploadOffset   = errors.New("upload: offset does not match the bytes received")
	errUploadOverflow = errors.New("upload: more data than the declared size")
	errChunkTooLarge  = errors.New("upload: chunk is larger than the maximum chunk size")
)

type uploadSession struct {
	mu         sync.Mutex
	ID         string
	ServerUUID string
	UserUUID   string
	Path       string // inside the server's files
	Size       int64
	Received   int64
	file       string // staging file
	expires    time.Time
	done       bool
}

type uploadStore struct {
	mu       sync.Mutex
	sessions map[string]*uploadSession
}

// uploadStagingDir is where chunks are collected, outside every server's files.
func uploadStagingDir() string {
	return filepath.Join(config.Get().System.RootDirectory, "uploads")
}

var (
	uploadsOnce sync.Once
	uploads     *uploadStore
)

func uploadSessions() *uploadStore {
	uploadsOnce.Do(func() {
		_ = os.RemoveAll(uploadStagingDir()) // sessions do not survive a restart; drop stale parts
		uploads = &uploadStore{sessions: map[string]*uploadSession{}}
		go func() {
			for range time.Tick(10 * time.Minute) {
				uploads.sweep(time.Now())
			}
		}()
	})
	return uploads
}

func (st *uploadStore) create(serverUUID, userUUID, p string, size int64) (*uploadSession, error) {
	dir := uploadStagingDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	sess := &uploadSession{
		ID:         base64.RawURLEncoding.EncodeToString(raw),
		ServerUUID: serverUUID,
		UserUUID:   userUUID,
		Path:       p,
		Size:       size,
		expires:    time.Now().Add(uploadSessionTTL),
	}
	sess.file = filepath.Join(dir, sess.ID+".part")
	f, err := os.OpenFile(sess.file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	st.mu.Lock()
	st.sessions[sess.ID] = sess
	st.mu.Unlock()
	return sess, nil
}

func (st *uploadStore) get(id string) *uploadSession {
	st.mu.Lock()
	defer st.mu.Unlock()
	sess := st.sessions[id]
	if sess != nil && time.Now().After(sess.expires) {
		st.removeLocked(sess)
		return nil
	}
	return sess
}

func (st *uploadStore) remove(sess *uploadSession) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.removeLocked(sess)
}

func (st *uploadStore) removeLocked(sess *uploadSession) {
	delete(st.sessions, sess.ID)
	_ = os.Remove(sess.file)
}

func (st *uploadStore) sweep(now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, sess := range st.sessions {
		if now.After(sess.expires) {
			st.removeLocked(sess)
		}
	}
}

// append writes one chunk at offset. The caller holds sess.mu.
func (sess *uploadSession) append(offset int64, r io.Reader) error {
	if offset != sess.Received {
		return errUploadOffset
	}
	f, err := os.OpenFile(sess.file, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	limit := min(MaxUploadChunk, sess.Size-sess.Received)
	n, err := io.Copy(f, io.LimitReader(r, limit+1))
	if err != nil {
		// Keep only what was fully written so the client can resume from there.
		_ = f.Truncate(sess.Received)
		return err
	}
	if n > limit {
		_ = f.Truncate(sess.Received)
		if limit < MaxUploadChunk {
			return errUploadOverflow
		}
		return errChunkTooLarge
	}
	sess.Received += n
	sess.expires = time.Now().Add(uploadSessionTTL)
	return nil
}

func uploadSessionJSON(sess *uploadSession) gin.H {
	return gin.H{"id": sess.ID, "size": sess.Size, "received": sess.Received, "chunk_size": MaxUploadChunk, "complete": sess.done}
}

// POST /upload/session
func postUploadSession(c *gin.Context) {
	manager := middleware.ExtractManager(c)
	token := tokens.UploadPayload{}
	if err := tokens.ParseToken([]byte(c.Query("token")), &token); err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	s, ok := manager.Get(token.ServerUuid)
	if !ok || token.Denylisted() || !token.IsUniqueRequest() || !token.HasScope(tokens.FileUpload) {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "The requested resource was not found on this server."})
		return
	}

	var in struct {
		Name      string `json:"name"`
		Directory string `json:"directory"`
		Size      int64  `json:"size"`
	}
	if err := c.BindJSON(&in); err != nil {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || name != path.Base(name) || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "The file name is not valid."})
		return
	}
	maxMiB := config.Get().Api.UploadLimit
	if in.Size < 0 || in.Size > maxMiB*1024*1024 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
			"error": "File " + name + " is larger than the maximum file upload size of " + strconv.FormatInt(maxMiB, 10) + " MB.",
		})
		return
	}
	p := filepath.Join(in.Directory, name)
	if err := s.Filesystem().IsIgnored(p); err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	if err := s.Filesystem().HasSpaceFor(in.Size); err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}

	sess, err := uploadSessions().create(s.ID(), token.UserUuid, p, in.Size)
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	if in.Size == 0 {
		sess.mu.Lock()
		err := finishUpload(c, s, sess)
		sess.mu.Unlock()
		if err != nil {
			return
		}
	}
	c.JSON(http.StatusCreated, uploadSessionJSON(sess))
}

// lookupUploadSession finds the session and its server, or aborts with 404.
func lookupUploadSession(c *gin.Context) (*uploadSession, *server.Server, bool) {
	id := c.Param("id")
	var sess *uploadSession
	if uploadSessionID.MatchString(id) {
		sess = uploadSessions().get(id)
	}
	var s *server.Server
	if sess != nil {
		s, _ = middleware.ExtractManager(c).Get(sess.ServerUUID)
	}
	if sess == nil || s == nil {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "This upload does not exist or has expired. Start it again."})
		return nil, nil, false
	}
	return sess, s, true
}

// GET /upload/session/:id
func getUploadSession(c *gin.Context) {
	sess, _, ok := lookupUploadSession(c)
	if !ok {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	c.JSON(http.StatusOK, uploadSessionJSON(sess))
}

// PUT /upload/session/:id?offset=N
func putUploadChunk(c *gin.Context) {
	sess, s, ok := lookupUploadSession(c)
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
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "Another chunk for this upload is still being written."})
		return
	}
	defer sess.mu.Unlock()
	if sess.done {
		c.JSON(http.StatusOK, uploadSessionJSON(sess))
		return
	}

	switch err := sess.append(offset, c.Request.Body); {
	case errors.Is(err, errUploadOffset):
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "The chunk does not continue the upload.", "received": sess.Received})
		return
	case errors.Is(err, errChunkTooLarge):
		c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Chunks may be at most " + strconv.FormatInt(MaxUploadChunk>>20, 10) + " MB."})
		return
	case errors.Is(err, errUploadOverflow):
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "The upload is larger than its declared size."})
		return
	case err != nil:
		// A dropped connection: the client resumes from "received".
		log.WithField("error", err).Debug("upload chunk interrupted")
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "The chunk was interrupted.", "received": sess.Received})
		return
	}

	if sess.Received == sess.Size {
		if err := finishUpload(c, s, sess); err != nil {
			return
		}
	}
	c.JSON(http.StatusOK, uploadSessionJSON(sess))
}

// DELETE /upload/session/:id
func deleteUploadSession(c *gin.Context) {
	sess, _, ok := lookupUploadSession(c)
	if !ok {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	uploadSessions().remove(sess)
	c.Status(http.StatusNoContent)
}

// finishUpload moves the staged file into the server's files. The caller holds sess.mu.
// On failure it aborts the request and drops the session.
func finishUpload(c *gin.Context, s *server.Server, sess *uploadSession) error {
	defer uploadSessions().remove(sess)

	f, err := os.Open(sess.file)
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return err
	}
	defer f.Close()

	maxMiB := config.Get().Api.UploadLimit
	if err := handleFileUpload(sess.Path, s, f, maxMiB*1024*1024); err != nil {
		if errors.Is(err, errUploadTooLarge) {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "The file is larger than the maximum file upload size of " + strconv.FormatInt(maxMiB, 10) + " MB."})
			return err
		}
		middleware.CaptureAndAbort(c, err)
		return err
	}
	sess.done = true
	s.SaveActivity(s.NewRequestActivity(sess.UserUUID, c.ClientIP()), server.ActivityFileUploaded, models.ActivityMeta{
		"file":      path.Base(sess.Path),
		"directory": filepath.Clean(filepath.Dir(sess.Path)),
	})
	return nil
}
