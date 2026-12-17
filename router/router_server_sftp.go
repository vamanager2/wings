package router

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/pterodactyl/wings/router/middleware"
	"github.com/pterodactyl/wings/router/tokens"
	"github.com/pterodactyl/wings/sftp"
)

// SftpUpgrade is the protocol a gateway asks for on GET /api/servers/:server/sftp: after
// "101 Switching Protocols" the connection carries the SFTP protocol.
const SftpUpgrade = "vam-sftp"

// getServerSftp turns the request's connection into an SFTP session for one user, on a
// token the Panel signed after it checked the user's credentials (the gateway's SFTP
// port: tunnel nodes have no SFTP port of their own that anyone can reach).
func getServerSftp(c *gin.Context) {
	s := ExtractServer(c)

	var token tokens.SftpPayload
	raw := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
	if err := tokens.ParseToken([]byte(raw), &token); err != nil ||
		!token.HasScope(tokens.SftpTunnel) || token.ServerUuid != s.ID() || token.UserUuid == "" ||
		token.Denylisted() || !token.IsUniqueRequest() {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "This SFTP session is not authorized."})
		return
	}
	if !strings.EqualFold(c.GetHeader("Upgrade"), SftpUpgrade) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Expected an upgrade to " + SftpUpgrade + "."})
		return
	}
	if s.IsInstalling() || s.IsTransferring() || s.IsRestoring() {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "The server is busy; try again shortly."})
		return
	}

	hj, ok := c.Writer.(http.Hijacker)
	if !ok {
		middleware.CaptureAndAbort(c, errNoHijack)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		middleware.CaptureAndAbort(c, err)
		return
	}
	// The request had the deadlines of an unauthenticated one; the session may last.
	_ = conn.SetDeadline(time.Time{})
	if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + SftpUpgrade + "\r\nConnection: Upgrade\r\n\r\n"); err != nil {
		conn.Close()
		return
	}
	if err := rw.Flush(); err != nil {
		conn.Close()
		return
	}
	stream := &bufferedConn{Conn: conn, r: rw.Reader}
	if err := sftp.ServeStream(stream, s, token.UserUuid, token.RemoteIP, token.Permissions); err != nil {
		s.Log().WithField("error", err).Debug("sftp: session through the gateway ended")
	}
	_ = conn.Close()
}

var errNoHijack = errors.New("the connection cannot be taken over for SFTP")

// bufferedConn reads what the HTTP server already buffered before the connection.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

var _ io.ReadWriteCloser = (*bufferedConn)(nil)
