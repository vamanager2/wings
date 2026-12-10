package router

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/apex/log"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/minecraft"
	"github.com/pterodactyl/wings/remote"
	wserver "github.com/pterodactyl/wings/server"
)

type runningTestEnvironment struct{ backupTestEnvironment }

func (runningTestEnvironment) State() string { return environment.ProcessRunningState }

// statusOnce answers status pings with a fixed response, like a Minecraft server.
func statusOnce(t *testing.T, status string) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			r := bufio.NewReader(c)
			for i := 0; i < 2; i++ { // handshake, status request
				n, _ := readTestVarInt(r)
				_, _ = io.CopyN(io.Discard, r, int64(n))
			}
			var body bytes.Buffer
			body.WriteByte(0x00)
			writeTestVarInt(&body, len(status))
			body.WriteString(status)
			var pkt bytes.Buffer
			writeTestVarInt(&pkt, body.Len())
			pkt.Write(body.Bytes())
			_, _ = c.Write(pkt.Bytes())
			c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func writeTestVarInt(b *bytes.Buffer, v int) {
	for v >= 0x80 {
		b.WriteByte(byte(v&0x7f | 0x80))
		v >>= 7
	}
	b.WriteByte(byte(v))
}

func readTestVarInt(r *bufio.Reader) (int, error) {
	out := 0
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		out |= int(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			break
		}
	}
	return out, nil
}

func minecraftTestServer(t *testing.T, port int, running bool) *wserver.Server {
	previous := config.Get()
	t.Cleanup(func() { config.Set(previous) })
	cfg, err := config.NewAtPath(filepath.Join(t.TempDir(), "config.yml"))
	require.NoError(t, err)
	cfg.AuthenticationToken = "test-token"
	cfg.System.Data = t.TempDir()
	config.Set(cfg)

	const uuid = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	settings, err := json.Marshal(map[string]any{
		"uuid":        uuid,
		"allocations": map[string]any{"default": map[string]any{"ip": "0.0.0.0", "port": port}},
	})
	require.NoError(t, err)
	s, err := wserver.NewEmptyManager(backupTestRemoteClient{}).InitServer(uuid, remote.ServerConfigurationResponse{Settings: settings, ProcessConfiguration: &remote.ProcessConfiguration{}})
	require.NoError(t, err)
	t.Cleanup(s.CtxCancel)
	if running {
		s.Environment = runningTestEnvironment{}
	} else {
		s.Environment = backupTestEnvironment{}
	}
	return s
}

func callPlayers(t *testing.T, s *wserver.Server) minecraft.Report {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/servers/"+s.ID()+"/minecraft/players", nil)
	c.Set("server", s)
	c.Set("logger", log.WithField("test", t.Name()))
	getServerMinecraftPlayers(c)
	require.Equal(t, http.StatusOK, w.Code)
	var rep minecraft.Report
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rep))
	return rep
}

func TestMinecraftPlayers(t *testing.T) {
	port := statusOnce(t, `{"version":{"name":"1.21.4","protocol":769},"players":{"max":20,"online":1,"sample":[{"name":"alice","id":"u-1"}]},"description":"hi"}`)
	s := minecraftTestServer(t, port, true)
	require.NoError(t, os.WriteFile(filepath.Join(s.Filesystem().Path(), "server.properties"), []byte("enable-rcon=false\n"), 0o644))

	rep := callPlayers(t, s)
	assert.True(t, rep.Reachable)
	assert.True(t, rep.Complete)
	require.NotNil(t, rep.Status)
	assert.Equal(t, 20, rep.Max)
	assert.Equal(t, []minecraft.Player{{Name: "alice", UUID: "u-1"}}, rep.Players)
}

func TestMinecraftPlayersWhenStopped(t *testing.T) {
	s := minecraftTestServer(t, 1, false)
	rep := callPlayers(t, s)
	assert.False(t, rep.Reachable)
	assert.Equal(t, "server is not running", rep.Error)
}
