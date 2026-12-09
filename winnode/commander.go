package winnode

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode/utf16"
)

// Commander runs a program and returns its output (stdout and stderr combined).
type Commander interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecCommander runs real programs, without a console window on Windows.
type ExecCommander struct{}

func (ExecCommander) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// wsl.exe prints UTF-16 unless asked for UTF-8.
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	hideWindow(cmd)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	b := []byte(decodeOutput(out.Bytes()))
	if err != nil {
		msg := strings.TrimSpace(string(b))
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		if msg != "" {
			return b, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, msg)
		}
		return b, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return b, nil
}

// decodeOutput turns UTF-16LE output (older wsl.exe ignores WSL_UTF8) into UTF-8.
func decodeOutput(b []byte) string {
	b = bytes.TrimPrefix(b, []byte{0xff, 0xfe})
	if len(b) >= 2 && len(b)%2 == 0 {
		zeros := 0
		for i := 1; i < len(b); i += 2 {
			if b[i] == 0 {
				zeros++
			}
		}
		if zeros*2 >= len(b)/2 { // mostly ASCII in UTF-16LE
			u := make([]uint16, len(b)/2)
			for i := range u {
				u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
			}
			return string(utf16.Decode(u))
		}
	}
	return string(b)
}
