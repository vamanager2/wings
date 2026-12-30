//go:build windows

package native

import (
	"errors"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// findLockHolder returns the process holding a lock on the file (Java's
// FileChannel.tryLock is a LockFileEx lock here), or nil if it is not locked.
// The Restart Manager names the process; if it cannot, the holder is unnamed.
func findLockHolder(path string) (*LockHolder, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	switch {
	case errors.Is(err, windows.ERROR_SHARING_VIOLATION):
		// Opened without sharing: in use all the same.
	case err != nil:
		return nil, err
	default:
		ol := new(windows.Overlapped)
		err = windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
		if err == nil {
			_ = windows.UnlockFileEx(h, 0, 1, 0, ol)
		}
		_ = windows.CloseHandle(h)
		if err == nil {
			return nil, nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, err
		}
	}

	holder := &LockHolder{}
	if procs, err := rmFileUsers(path); err == nil {
		for _, pi := range procs {
			h := LockHolder{
				PID:     int(pi.Process.PID),
				Name:    processImageName(pi.Process.PID),
				Started: time.Unix(0, pi.Process.StartTime.Nanoseconds()),
			}
			if h.Name == "" {
				h.Name = windows.UTF16ToString(pi.AppName[:])
			}
			// Everything that has the file open is listed, a backup program too: the
			// server is the Java process.
			if holder.PID == 0 || (holder.Name == "" && h.Name != "") || isJava(h.Name) {
				*holder = h
			}
			if isJava(h.Name) {
				break
			}
		}
	}
	return holder, nil
}

func processImageName(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return ""
	}
	return filepath.Base(windows.UTF16ToString(buf[:n]))
}

var (
	rstrtmgr                = windows.NewLazySystemDLL("rstrtmgr.dll")
	procRmStartSession      = rstrtmgr.NewProc("RmStartSession")
	procRmRegisterResources = rstrtmgr.NewProc("RmRegisterResources")
	procRmGetList           = rstrtmgr.NewProc("RmGetList")
	procRmEndSession        = rstrtmgr.NewProc("RmEndSession")
)

// RM_UNIQUE_PROCESS and RM_PROCESS_INFO (restartmanager.h).
type rmUniqueProcess struct {
	PID       uint32
	StartTime windows.Filetime
}

type rmProcessInfo struct {
	Process          rmUniqueProcess
	AppName          [256]uint16 // CCH_RM_MAX_APP_NAME+1
	ServiceShortName [64]uint16  // CCH_RM_MAX_SVC_NAME+1
	AppType          uint32
	AppStatus        uint32
	TSSessionID      uint32
	Restartable      int32
}

// rmFileUsers lists the processes that have the file open.
func rmFileUsers(path string) ([]rmProcessInfo, error) {
	var session uint32
	var key [33]uint16 // CCH_RM_SESSION_KEY+1
	if r, _, _ := procRmStartSession.Call(uintptr(unsafe.Pointer(&session)), 0, uintptr(unsafe.Pointer(&key[0]))); r != 0 {
		return nil, syscall.Errno(r)
	}
	defer procRmEndSession.Call(uintptr(session)) //nolint:errcheck // nothing to do if it fails

	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	files := []*uint16{p}
	if r, _, _ := procRmRegisterResources.Call(uintptr(session), 1, uintptr(unsafe.Pointer(&files[0])), 0, 0, 0, 0); r != 0 {
		return nil, syscall.Errno(r)
	}

	infos := make([]rmProcessInfo, 4)
	for range 3 {
		var needed, reasons uint32
		n := uint32(len(infos))
		r, _, _ := procRmGetList.Call(uintptr(session), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&n)),
			uintptr(unsafe.Pointer(&infos[0])), uintptr(unsafe.Pointer(&reasons)))
		switch syscall.Errno(r) {
		case 0:
			return infos[:n], nil
		case windows.ERROR_MORE_DATA:
			infos = make([]rmProcessInfo, needed+1)
		default:
			return nil, syscall.Errno(r)
		}
	}
	return nil, windows.ERROR_MORE_DATA
}
