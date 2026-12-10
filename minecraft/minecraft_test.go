package minecraft

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStatusServer answers one status ping with the given JSON.
func fakeStatusServer(t *testing.T, statusJSON string) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				hs, err := readPacket(r)
				if err != nil || len(hs) == 0 || hs[0] != 0x00 {
					return
				}
				if _, err := readPacket(r); err != nil {
					return
				}
				var body bytes.Buffer
				writeVarInt(&body, 0x00)
				writeString(&body, statusJSON)
				_ = writePacket(c, body.Bytes())
			}(c)
		}
	}()
	a := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", a.Port
}

// fakeRcon accepts password pw and answers every command with reply.
func fakeRcon(t *testing.T, pw, reply string) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					id, typ, body, err := rconRead(c)
					if err != nil {
						return
					}
					switch typ {
					case rconAuth:
						if body != pw {
							id = -1
						}
						_ = rconWrite(c, id, rconCommand, "")
					case rconCommand:
						_ = rconWrite(c, id, 0, reply)
					}
				}
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestVarInt(t *testing.T) {
	for _, v := range []int{0, 1, 127, 128, 255, 25565, 2097151, 2147483647, -1} {
		var b bytes.Buffer
		writeVarInt(&b, v)
		got, err := readVarInt(bufio.NewReader(&b))
		require.NoError(t, err)
		assert.Equal(t, v, got)
	}
}

func TestPing(t *testing.T) {
	host, port := fakeStatusServer(t, `{"version":{"name":"Paper 1.21.4","protocol":769},
		"players":{"max":20,"online":2,"sample":[{"name":"alice","id":"a1b2c3d4-0000-0000-0000-000000000001"},{"name":"bob","id":"a1b2c3d4-0000-0000-0000-000000000002"}]},
		"description":{"text":"§aHello ","extra":[{"text":"world"}]}}`)
	st, err := Ping(ctx(t), net.JoinHostPort(host, strconv.Itoa(port)))
	require.NoError(t, err)
	assert.Equal(t, "Paper 1.21.4", st.Version)
	assert.Equal(t, 769, st.Protocol)
	assert.Equal(t, "Hello world", st.MOTD)
	assert.Equal(t, 2, st.Online)
	assert.Equal(t, 20, st.Max)
	assert.Equal(t, []Player{{"alice", "a1b2c3d4-0000-0000-0000-000000000001"}, {"bob", "a1b2c3d4-0000-0000-0000-000000000002"}}, st.Players)
}

func TestPingStringDescriptionAndDecorativeSample(t *testing.T) {
	host, port := fakeStatusServer(t, `{"version":{"name":"1.20.1","protocol":763},"players":{"max":10,"online":0,
		"sample":[{"name":"§7Welcome!","id":"00000000-0000-0000-0000-000000000000"}]},"description":"A §lbold§r server"}`)
	st, err := Ping(ctx(t), net.JoinHostPort(host, strconv.Itoa(port)))
	require.NoError(t, err)
	assert.Equal(t, "A bold server", st.MOTD)
	assert.Empty(t, st.Players)
}

func TestPingRefused(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	_, err := Ping(ctx(t), addr)
	assert.Error(t, err)
}

func TestRcon(t *testing.T) {
	port := fakeRcon(t, "s3cret", "There are 1 of a max of 20 players online: alice")
	out, err := Rcon(ctx(t), "127.0.0.1:"+strconv.Itoa(port), "s3cret", "list")
	require.NoError(t, err)
	assert.Equal(t, "There are 1 of a max of 20 players online: alice", out)

	_, err = Rcon(ctx(t), "127.0.0.1:"+strconv.Itoa(port), "wrong", "list")
	assert.ErrorIs(t, err, ErrRconAuth)
}

func TestParseList(t *testing.T) {
	assert.Equal(t, []string{"alice", "bob"}, ParseList("There are 2 of a max of 20 players online: alice, bob"))
	assert.Equal(t, []string{}, ParseList("There are 0 of a max of 20 players online: "))
	assert.Equal(t, []string{"alice", "bob", "carol"}, ParseList("There are 3/20 players online:\n§6default§r: alice, bob\nadmin: carol"))
	assert.Nil(t, ParseList("Unknown command"))
}

func TestParseProperties(t *testing.T) {
	p := ParseProperties([]byte("#Minecraft server properties\nenable-rcon=true\nrcon.port=25580\nrcon.password=p\\=w${x}\nmotd=hi\n"))
	assert.Equal(t, Properties{RconEnabled: true, RconPort: 25580, RconPassword: "p=w${x}"}, p)
	assert.Equal(t, Properties{RconPort: 25575}, ParseProperties([]byte("motd=x\n")))
}

func TestHostFor(t *testing.T) {
	assert.Equal(t, "127.0.0.1", HostFor("0.0.0.0"))
	assert.Equal(t, "127.0.0.1", HostFor(""))
	assert.Equal(t, "::1", HostFor("::"))
	assert.Equal(t, "10.0.0.5", HostFor("10.0.0.5"))
}

func TestPlayersUsesRconWhenSampleIsPartial(t *testing.T) {
	sample := `{"version":{"name":"1.21","protocol":767},"players":{"max":50,"online":3,"sample":[{"name":"alice","id":"u-a"}]},"description":""}`
	host, port := fakeStatusServer(t, sample)
	rport := fakeRcon(t, "pw", "There are 3 of a max of 50 players online: alice, bob, carol")

	// The first RCON host refuses connections; the second (the container address) answers.
	dead, _ := net.Listen("tcp", "127.0.0.2:0")
	deadHost := "127.0.0.2"
	if dead != nil {
		dead.Close()
	}
	rep := Players(ctx(t), host, port, &Properties{RconEnabled: true, RconPort: rport, RconPassword: "pw"}, deadHost, "127.0.0.1")
	require.True(t, rep.Reachable)
	assert.True(t, rep.Complete)
	assert.Equal(t, "rcon", rep.Source)
	assert.Equal(t, []Player{{"alice", "u-a"}, {"bob", ""}, {"carol", ""}}, rep.Players)

	// Without RCON the sample is returned and marked incomplete.
	rep = Players(ctx(t), host, port, nil)
	assert.False(t, rep.Complete)
	assert.Equal(t, "ping", rep.Source)
	assert.Len(t, rep.Players, 1)

	// A wrong password is reported, and the sample is still returned.
	rep = Players(ctx(t), host, port, &Properties{RconEnabled: true, RconPort: rport, RconPassword: "nope"})
	assert.Contains(t, rep.Error, "password")
	assert.Len(t, rep.Players, 1)
}

func TestPlayersUnreachable(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	rep := Players(ctx(t), "127.0.0.1", port, nil)
	assert.False(t, rep.Reachable)
	assert.NotEmpty(t, rep.Error)
}
