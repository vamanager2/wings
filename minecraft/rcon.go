package minecraft

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"regexp"
	"strings"

	"emperror.dev/errors"
)

const (
	rconAuth     = 3
	rconCommand  = 2
	rconMaxReply = 1 << 16
)

// ErrRconAuth means the server rejected the RCON password.
var ErrRconAuth = errors.New("minecraft: RCON password rejected")

// Rcon runs one command over RCON and returns its output.
func Rcon(ctx context.Context, addr, password, command string) (string, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	if err := rconWrite(conn, 1, rconAuth, password); err != nil {
		return "", err
	}
	// The server answers a login with its id, or -1 when the password is wrong. Some
	// servers send an empty response packet first.
	for {
		id, typ, _, err := rconRead(conn)
		if err != nil {
			return "", err
		}
		if id == -1 {
			return "", ErrRconAuth
		}
		if typ == rconCommand {
			break
		}
	}

	if err := rconWrite(conn, 2, rconCommand, command); err != nil {
		return "", err
	}
	_, _, body, err := rconRead(conn)
	return body, err
}

func rconWrite(w io.Writer, id, typ int32, body string) error {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, int32(4+4+len(body)+2))
	_ = binary.Write(&b, binary.LittleEndian, id)
	_ = binary.Write(&b, binary.LittleEndian, typ)
	b.WriteString(body)
	b.Write([]byte{0, 0})
	_, err := w.Write(b.Bytes())
	return err
}

func rconRead(r io.Reader) (id, typ int32, body string, err error) {
	var size int32
	if err = binary.Read(r, binary.LittleEndian, &size); err != nil {
		return
	}
	if size < 10 || size > rconMaxReply {
		err = errors.New("minecraft: bad RCON packet")
		return
	}
	buf := make([]byte, size)
	if _, err = io.ReadFull(r, buf); err != nil {
		return
	}
	id = int32(binary.LittleEndian.Uint32(buf[0:4]))
	typ = int32(binary.LittleEndian.Uint32(buf[4:8]))
	body = string(bytes.TrimRight(buf[8:], "\x00"))
	return
}

// "There are 2 of a max of 20 players online: alice, bob" (vanilla, Paper) or
// "There are 2/20 players online:" (older versions and some forks).
var listRe = regexp.MustCompile(`(?s)online:\s*(.*)$`)

// ParseList reads the player names out of the output of the "list" command.
func ParseList(out string) []string {
	out = stripFormatting(out)
	m := listRe.FindStringSubmatch(out)
	if m == nil {
		return nil
	}
	names := []string{}
	for _, part := range strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || r == '\n' }) {
		name := strings.TrimSpace(part)
		// Paper groups players with "default: alice, bob" when permissions plugins are
		// used; keep the last word of each part.
		if i := strings.LastIndexAny(name, ": "); i >= 0 {
			name = strings.TrimSpace(name[i+1:])
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}
