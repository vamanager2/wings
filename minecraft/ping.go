// Package minecraft talks to a running Minecraft: Java Edition server: the status ping
// (the "Server List Ping" a game client uses for its server list) and RCON.
package minecraft

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"emperror.dev/errors"
)

// Player is one entry of the player list.
type Player struct {
	Name string `json:"name"`
	UUID string `json:"uuid,omitempty"`
}

// Status is what a server reports to the server list.
type Status struct {
	Version   string   `json:"version"`
	Protocol  int      `json:"protocol"`
	MOTD      string   `json:"motd"`
	Online    int      `json:"online"`
	Max       int      `json:"max"`
	Players   []Player `json:"players"`
	LatencyMs int64    `json:"latency_ms"`
}

// maxPacket bounds what is read from the server; a status response is a few KiB
// (more with a large favicon).
const maxPacket = 1 << 21

// Ping asks the server at addr (host:port) for its status.
func Ping(ctx context.Context, addr string) (*Status, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, err
	}

	var d net.Dialer
	start := time.Now()
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	// Handshake (next state 1 = status), then the status request.
	var hs bytes.Buffer
	writeVarInt(&hs, 0x00)
	writeVarInt(&hs, -1) // protocol version: -1 asks for the server's own
	writeString(&hs, host)
	_ = binary.Write(&hs, binary.BigEndian, uint16(port))
	writeVarInt(&hs, 1)
	if err := writePacket(conn, hs.Bytes()); err != nil {
		return nil, err
	}
	if err := writePacket(conn, []byte{0x00}); err != nil {
		return nil, err
	}

	r := bufio.NewReader(conn)
	body, err := readPacket(r)
	if err != nil {
		return nil, errors.Wrap(err, "minecraft: reading status")
	}
	latency := time.Since(start)
	br := bytes.NewReader(body)
	id, err := readVarInt(br)
	if err != nil || id != 0x00 {
		return nil, errors.New("minecraft: unexpected status packet")
	}
	n, err := readVarInt(br)
	if err != nil || n < 0 || n > br.Len() {
		return nil, errors.New("minecraft: bad status length")
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(br, raw); err != nil {
		return nil, err
	}
	st, err := parseStatus(raw)
	if err != nil {
		return nil, err
	}
	st.LatencyMs = latency.Milliseconds()
	return st, nil
}

func parseStatus(raw []byte) (*Status, error) {
	var v struct {
		Version struct {
			Name     string `json:"name"`
			Protocol int    `json:"protocol"`
		} `json:"version"`
		Players struct {
			Max    int `json:"max"`
			Online int `json:"online"`
			Sample []struct {
				Name string `json:"name"`
				ID   string `json:"id"`
			} `json:"sample"`
		} `json:"players"`
		Description json.RawMessage `json:"description"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errors.Wrap(err, "minecraft: bad status JSON")
	}
	st := &Status{
		Version:  v.Version.Name,
		Protocol: v.Version.Protocol,
		MOTD:     stripFormatting(chatText(v.Description)),
		Online:   v.Players.Online,
		Max:      v.Players.Max,
		Players:  []Player{},
	}
	for _, p := range v.Players.Sample {
		// Some servers put decorative lines in the sample ("...and 5 more"); real
		// players have a UUID other than the nil UUID.
		if p.Name == "" || p.ID == "" || p.ID == "00000000-0000-0000-0000-000000000000" {
			continue
		}
		st.Players = append(st.Players, Player{Name: p.Name, UUID: p.ID})
	}
	return st, nil
}

// chatText flattens a chat component (a string, or an object with text/extra) to text.
func chatText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var c struct {
		Text  string            `json:"text"`
		Extra []json.RawMessage `json:"extra"`
	}
	if json.Unmarshal(raw, &c) != nil {
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) != nil {
			return ""
		}
		c.Extra = list
	}
	var b strings.Builder
	b.WriteString(c.Text)
	for _, e := range c.Extra {
		b.WriteString(chatText(e))
	}
	return b.String()
}

// stripFormatting removes legacy § colour and style codes.
func stripFormatting(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] == '§' && i+1 < len(rs) {
			i++
			continue
		}
		b.WriteRune(rs[i])
	}
	return b.String()
}

func writeVarInt(w *bytes.Buffer, v int) {
	u := uint32(v)
	for {
		if u&^0x7f == 0 {
			w.WriteByte(byte(u))
			return
		}
		w.WriteByte(byte(u&0x7f | 0x80))
		u >>= 7
	}
}

func readVarInt(r io.ByteReader) (int, error) {
	var out uint32
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		out |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return int(int32(out)), nil
		}
	}
	return 0, errors.New("minecraft: varint too long")
}

func writeString(w *bytes.Buffer, s string) {
	writeVarInt(w, len(s))
	w.WriteString(s)
}

func writePacket(w io.Writer, body []byte) error {
	var p bytes.Buffer
	writeVarInt(&p, len(body))
	p.Write(body)
	_, err := w.Write(p.Bytes())
	return err
}

func readPacket(r *bufio.Reader) ([]byte, error) {
	n, err := readVarInt(r)
	if err != nil {
		return nil, err
	}
	if n <= 0 || n > maxPacket {
		return nil, errors.New("minecraft: bad packet length")
	}
	body := make([]byte, n)
	_, err = io.ReadFull(r, body)
	return body, err
}
