//go:build windows

package pairing

import (
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

// detectPlatform fills in the OS, memory and disk size on a native Windows
// node.
func detectPlatform(info *SystemInfo, dataDir string) {
	info.OS = "windows"

	var mem memoryStatusEx
	mem.Length = uint32(unsafe.Sizeof(mem))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&mem))); r != 0 {
		info.MemoryMB = int64(mem.TotalPhys / (1 << 20))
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
