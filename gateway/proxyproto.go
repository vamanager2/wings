package gateway

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
)

// PROXY protocol (v1 and v2), so the gateway sees an SFTP client's own address when a TCP
// relay such as playit forwards the connection: the Panel throttles failed logins per
// client address, and without it every login would come from the relay.

var proxyV2Sig = []byte("\r\n\r\n\x00\r\nQUIT\n")

var errProxyHeader = errors.New("gateway: bad or missing PROXY protocol header")

// readProxyHeader reads the header at the start of conn and returns the client address it
// names ("" for a LOCAL or UNKNOWN connection: a health check, say) and a reader for the
// rest of the stream.
func readProxyHeader(conn net.Conn) (string, *bufio.Reader, error) {
	br := bufio.NewReaderSize(conn, 512)
	peek, err := br.Peek(len(proxyV2Sig))
	if err != nil {
		return "", nil, errProxyHeader
	}
	if bytes.Equal(peek, proxyV2Sig) {
		ip, err := readProxyV2(br)
		return ip, br, err
	}
	if !bytes.HasPrefix(peek, []byte("PROXY ")) {
		return "", nil, errProxyHeader
	}
	// v1: one line of at most 107 bytes.
	line, err := br.ReadSlice('\n')
	if err != nil || len(line) > 107 || !bytes.HasSuffix(line, []byte("\r\n")) {
		return "", nil, errProxyHeader
	}
	f := strings.Fields(string(line[:len(line)-2]))
	if len(f) >= 2 && f[1] == "UNKNOWN" {
		return "", br, nil
	}
	if len(f) != 6 || (f[1] != "TCP4" && f[1] != "TCP6") {
		return "", nil, errProxyHeader
	}
	ip := net.ParseIP(f[2])
	if ip == nil {
		return "", nil, errProxyHeader
	}
	return ip.String(), br, nil
}

func readProxyV2(br *bufio.Reader) (string, error) {
	var hdr [16]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return "", errProxyHeader
	}
	if hdr[12]>>4 != 2 {
		return "", errProxyHeader
	}
	body := make([]byte, binary.BigEndian.Uint16(hdr[14:16]))
	if _, err := io.ReadFull(br, body); err != nil {
		return "", errProxyHeader
	}
	switch hdr[12] & 0x0f {
	case 0: // LOCAL
		return "", nil
	case 1: // PROXY
	default:
		return "", errProxyHeader
	}
	switch hdr[13] >> 4 {
	case 1: // IPv4
		if len(body) < 12 {
			return "", errProxyHeader
		}
		return net.IP(body[0:4]).String(), nil
	case 2: // IPv6
		if len(body) < 36 {
			return "", errProxyHeader
		}
		return net.IP(body[0:16]).String(), nil
	default: // UNSPEC or unix sockets: no client address to use
		return "", nil
	}
}

// bufferedConn reads through the reader that consumed the PROXY header.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
