// Package pairing gets a node from "installed" to "paired with a Panel" without config
// files or tokens: it creates the node identity, requests a pairing code from the Panel,
// shows it, waits until someone claims it in the Panel, then stores the configuration the
// Panel returns. Setup Mode (setup.go) covers self-hosted nodes that do not know their
// Panel yet.
package pairing

import (
	"crypto/rand"
	"math/big"
	"strings"
)

// Alphabet for codes shown to people: no 0/O, 1/I/L.
const Alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// NewCode returns a random 8-character code formatted as XXXX-XXXX.
func NewCode() string {
	var b strings.Builder
	max := big.NewInt(int64(len(Alphabet)))
	for i := 0; i < 8; i++ {
		if i == 4 {
			b.WriteByte('-')
		}
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		b.WriteByte(Alphabet[n.Int64()])
	}
	return b.String()
}

// NormalizeCode upper-cases a typed code and removes spaces/dashes, then formats it as
// XXXX-XXXX. It returns "" if the input is not a valid code.
func NormalizeCode(in string) string {
	var raw []byte
	for _, r := range strings.ToUpper(in) {
		if r == '-' || r == ' ' {
			continue
		}
		if !strings.ContainsRune(Alphabet, r) {
			return ""
		}
		raw = append(raw, byte(r))
	}
	if len(raw) != 8 {
		return ""
	}
	return string(raw[:4]) + "-" + string(raw[4:])
}
