//go:build windows

package pairing

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/pterodactyl/wings/system"
)

// detectPlatform fills in the OS, memory and disk size on a native Windows
// node.
func detectPlatform(info *SystemInfo, dataDir string) {
	info.OS = "windows"

	if total := system.TotalMemory(); total > 0 {
		info.MemoryMB = int64(total / (1 << 20)) //nolint:gosec // memory sizes fit
	}

	for _, dir := range []string{dataDir, os.Getenv("ProgramData"), os.Getenv("SystemDrive") + `\`} {
		if dir == "" {
			continue
		}
		p, err := windows.UTF16PtrFromString(filepath.VolumeName(dir) + `\`)
		if err != nil {
			continue
		}
		var free, total, totalFree uint64
		if windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree) == nil {
			info.DiskMB = int64(total / (1 << 20))
			break
		}
	}
}
