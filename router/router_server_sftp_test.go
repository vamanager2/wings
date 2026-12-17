package router

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gbrlsnchs/jwt/v3"
	"github.com/google/uuid"
	"github.com/pkg/sftp"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/router/tokens"
)

func sftpToken(t *testing.T, server string, permissions []string, scope tokens.JwtScope) string {
	t.Helper()
	now := time.Now().Add(2 * time.Second)
	payload := tokens.SftpPayload{
		Payload: jwt.Payload{
			IssuedAt:       jwt.NumericDate(now),
			ExpirationTime: jwt.NumericDate(now.Add(time.Minute)),
		},
		Scoped:      tokens.Scoped{Scope: string(scope)},
		ServerUuid:  server,
		UserUuid:    "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		Permissions: permissions,
		RemoteIP:    "203.0.113.7",
		UniqueId:    uuid.NewString(),
	}
	token, err := jwt.Sign(&payload, config.GetJwtAlgorithm())
	require.NoError(t, err)
	return string(token)
}

// openSftp asks the node for a session the way the gateway does.
func openSftp(t *testing.T, addr, server, token string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	req, _ := http.NewRequest(http.MethodGet, "http://node/api/servers/"+server+"/sftp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", SftpUpgrade)
	require.NoError(t, req.Write(conn))
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	require.NoError(t, err)
	return conn, br, resp.StatusCode
}

func TestSftpThroughTheGateway(t *testing.T) {
	d := newDenylistTest(t)
	srv := httptest.NewServer(d.engine)
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	token := sftpToken(t, denylistTestServerUuid, []string{"file.read", "file.read-content", "file.create", "file.update"}, tokens.SftpTunnel)
	conn, br, status := openSftp(t, addr, denylistTestServerUuid, token)
	require.Equal(t, http.StatusSwitchingProtocols, status)

	client, err := sftp.NewClientPipe(br, conn)
	require.NoError(t, err)
	defer client.Close()

	f, err := client.Open("/open.txt")
	require.NoError(t, err)
	b, err := io.ReadAll(f)
	require.NoError(t, err)
	require.Equal(t, "public", string(b))
	f.Close()

	w, err := client.Create("/uploaded.txt")
	require.NoError(t, err)
	_, err = w.Write([]byte("from sftp"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	got, err := os.ReadFile(filepath.Join(d.root, "uploaded.txt"))
	require.NoError(t, err)
	require.Equal(t, "from sftp", string(got))

	// The egg's denylist still applies, and there is no delete permission.
	_, err = client.Open("/blocked.txt")
	require.Error(t, err)
	require.Error(t, client.Remove("/open.txt"))

	// The token was for one session.
	_, _, status = openSftp(t, addr, denylistTestServerUuid, token)
	require.Equal(t, http.StatusForbidden, status)
}

func TestSftpRefusesBadTokens(t *testing.T) {
	d := newDenylistTest(t)
	srv := httptest.NewServer(d.engine)
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	other := "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	for name, token := range map[string]string{
		"none":         "",
		"garbage":      "not.a.token",
		"other server": sftpToken(t, other, []string{"*"}, tokens.SftpTunnel),
		"other scope":  sftpToken(t, denylistTestServerUuid, []string{"*"}, tokens.FileDownload),
	} {
		_, _, status := openSftp(t, addr, denylistTestServerUuid, token)
		require.Equal(t, http.StatusForbidden, status, name)
	}

	// A token issued before the user's access was revoked (tokens are issued 2s ahead).
	token := sftpToken(t, denylistTestServerUuid, []string{"*"}, tokens.SftpTunnel)
	time.Sleep(3 * time.Second)
	tokens.DenyForServer(denylistTestServerUuid, "cccccccc-cccc-4ccc-8ccc-cccccccccccc")
	_, _, status := openSftp(t, addr, denylistTestServerUuid, token)
	require.Equal(t, http.StatusForbidden, status)
}
