//go:build windows

package native

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// externalProcess is a server that was started outside the node. Only the process
// itself is watched and ended: it is not in a job object of ours.
type externalProcess struct {
	proc     windows.Handle
	launcher windows.Handle // the start script's cmd.exe; 0 if there is none
	started  time.Time

	mu     sync.Mutex
	closed bool
}

var errOtherProcess = errors.New("the process has ended")

func processStarted(h windows.Handle) (time.Time, error) {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, created.Nanoseconds()), nil
}

func openExternal(pid int, started time.Time) (ExternalProcess, error) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil, err
	}
	at, err := processStarted(h)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	// Windows uses process IDs again: it must be the process that had the lock.
	if !started.IsZero() && !at.Equal(started) {
		_ = windows.CloseHandle(h)
		return nil, errOtherProcess
	}
	return &externalProcess{proc: h, launcher: findLauncher(uint32(pid), at), started: at}, nil
}

// findLauncher returns the cmd.exe that started the process from a batch file, or 0.
// A cmd.exe someone types in is left alone.
func findLauncher(pid uint32, started time.Time) windows.Handle {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(snap)
	var parent uint32
	names := map[uint32]string{}
	pe := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		names[pe.ProcessID] = windows.UTF16ToString(pe.ExeFile[:])
		if pe.ProcessID == pid {
			parent = pe.ParentProcessID
		}
	}
	if parent == 0 || !strings.EqualFold(names[parent], "cmd.exe") {
		return 0
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, parent)
	if err != nil {
		return 0
	}
	// A process that started later only has the ID the real parent had.
	if at, err := processStarted(h); err != nil || at.After(started) || !runsBatch(commandLine(h)) {
		_ = windows.CloseHandle(h)
		return 0
	}
	return h
}

// runsBatch reports whether a cmd.exe command line runs a batch file and then ends.
func runsBatch(cmdline string) bool {
	c := strings.ToLower(cmdline)
	return strings.Contains(c, "/c") && (strings.Contains(c, ".bat") || strings.Contains(c, ".cmd"))
}

func commandLine(h windows.Handle) string {
	const processCommandLineInformation = 60
	buf := make([]byte, 64<<10)
	var n uint32
	if err := windows.NtQueryInformationProcess(h, processCommandLineInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)), &n); err != nil {
		return ""
	}
	return (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String()
}

func (p *externalProcess) Started() time.Time    { return p.started }
func (p *externalProcess) Stdin() io.WriteCloser { return nil }
func (p *externalProcess) Output() io.Reader     { return nil }

func (p *externalProcess) Wait() (int, bool, error) {
	if _, err := windows.WaitForSingleObject(p.proc, windows.INFINITE); err != nil {
		return -1, false, err
	}
	var code uint32
	_ = windows.GetExitCodeProcess(p.proc, &code)
	p.mu.Lock()
	p.closed = true
	_ = windows.CloseHandle(p.proc)
	p.mu.Unlock()
	return int(int32(code)), false, nil
}

func (p *externalProcess) EndLauncher() {
	if p.launcher != 0 {
		_ = windows.TerminateProcess(p.launcher, 0)
	}
}

func (p *externalProcess) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	return windows.TerminateProcess(p.proc, 1)
}

func (p *externalProcess) Usage() (Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return Usage{}, os.ErrClosed
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(p.proc, &created, &exited, &kernel, &user); err != nil {
		return Usage{}, err
	}
	// Durations, in units of 100 ns (Filetime.Nanoseconds is for dates).
	ticks := func(f windows.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) }
	u := Usage{CPUTime: time.Duration(ticks(kernel)+ticks(user)) * 100}
	var mc processMemoryCounters
	mc.Cb = uint32(unsafe.Sizeof(mc))
	if r, _, err := procK32GetProcessMemoryInfo.Call(uintptr(p.proc), uintptr(unsafe.Pointer(&mc)), uintptr(mc.Cb)); r == 0 {
		return Usage{}, err
	}
	u.Memory = uint64(mc.WorkingSetSize)
	return u, nil
}

// SetLimits does nothing: the node only limits what it starts.
func (p *externalProcess) SetLimits(int64, int64) error { return nil }
