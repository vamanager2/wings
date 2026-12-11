//go:build !windows

package pairing

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// detectPlatform fills in the OS, memory and disk size on Linux (including
// the old WSL2-based Windows node).
func detectPlatform(info *SystemInfo, dataDir string) {
	if isWSL() {
		info.OS = "windows-wsl2"
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				f := strings.Fields(line)
				if len(f) >= 2 {
					kb, _ := strconv.ParseInt(f[1], 10, 64)
					info.MemoryMB = kb / 1024
				}
			}
		}
	}
	for _, dir := range []string{dataDir, "/"} {
		var st syscall.Statfs_t
		if dir != "" && syscall.Statfs(dir, &st) == nil {
			info.DiskMB = int64(st.Blocks) * int64(st.Bsize) / (1 << 20)
			break
		}
	}
}

func isWSL() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	return err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft")
}
