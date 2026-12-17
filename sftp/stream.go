package sftp

import (
	"io"

	"github.com/pkg/sftp"

	"github.com/pterodactyl/wings/server"
)

// ServeStream serves one SFTP session on a stream the gateway opened through the
// tunnel. The gateway ended the SSH connection and the Panel authenticated the user;
// the stream carries the SFTP protocol itself.
func ServeStream(conn io.ReadWriteCloser, srv *server.Server, user, ip string, permissions []string) error {
	handler := NewUserHandler(srv, user, ip, permissions)
	ctx := srv.Sftp().Context(handler.User())
	rs := sftp.NewRequestServer(conn, handler.Handlers())

	// Close the session when access is revoked, and stop waiting for that once the
	// session ends on its own.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			srv.Log().WithField("user", user).Warn("sftp: terminating active session")
			_ = rs.Close()
		case <-done:
		}
	}()

	err := rs.Serve()
	_ = rs.Close()
	if err == io.EOF {
		return nil
	}
	return err
}
