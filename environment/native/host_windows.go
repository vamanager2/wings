//go:build windows

package native

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/pterodactyl/wings/internal/winacct"
)

// WindowsHost starts every server process suspended, inside its own Job
// Object (memory cap, CPU cap, and the whole process tree ends with the job),
// under the server's own hidden local account, and only then lets it run.
type WindowsHost struct {
	// Isolate runs each server under its own local account. It is always on
	// for real nodes; tests turn it off because they cannot create accounts.
	Isolate bool
	// Logf receives diagnostic messages; it may be nil.
	Logf func(format string, args ...any)

	aclMu sync.Mutex
}

// NewWindowsHost returns the host used by a Windows node.
func NewWindowsHost(logf func(string, ...any)) *WindowsHost {
	return &WindowsHost{Isolate: true, Logf: logf}
}

func (h *WindowsHost) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
	}
}

// AccountName is the local account a server runs as: "vam2-" and the first
// twelve hex digits of its UUID (local account names are at most 20
// characters).
func AccountName(serverID string) string {
	id := strings.ReplaceAll(serverID, "-", "")
	if len(id) > 12 {
		id = id[:12]
	}
	return "vam2-" + strings.ToLower(id)
}

// randomPassword returns a new password that meets the default Windows
// complexity rules. Every start sets a fresh one, so it is never stored.
func randomPassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "Vm2!" + hex.EncodeToString(b) + "aZ9#", nil
}

// account makes sure the server's account exists, gives it modify access to
// the server and home directories, and signs in to it.
func (h *WindowsHost) account(spec ProcessSpec) (windows.Token, error) {
	name := AccountName(spec.ServerID)
	pw, err := randomPassword()
	if err != nil {
		return 0, err
	}
	err = winacct.Ensure(winacct.Account{
		Name:    name,
		Comment: "Runs the VAManager 2.0 game server " + spec.ServerID,
		Rights:  append([]string{"SeBatchLogonRight"}, winacct.DenyLogonRights...),
	}, pw)
	if err != nil {
		return 0, err
	}
	sid, err := winacct.SID(name)
	if err != nil {
		return 0, err
	}
	for _, d := range []string{spec.Dir, spec.Home} {
		if err := h.grant(d, sid); err != nil {
			return 0, err
		}
	}
	return winacct.Logon(name, pw)
}

// grant gives sid modify access to dir and everything in it, through
// inheritance. A marker file records the grant so the (recursive) change is
// only made once per account.
func (h *WindowsHost) grant(dir string, sid *windows.SID) error {
	h.aclMu.Lock()
	defer h.aclMu.Unlock()
	marker := filepath.Join(dir, ".vam2-acl")
	if b, err := os.ReadFile(marker); err == nil && string(b) == sid.String() {
		return nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := icacls(dir, "/grant", "*"+sid.String()+":(OI)(CI)M", "/C", "/Q"); err != nil {
		return err
	}
	if err := os.WriteFile(marker, []byte(sid.String()), 0o600); err != nil {
		return err
	}
	// Hide the marker from the server's own account.
	return icacls(marker, "/inheritance:r", "/grant:r", "*S-1-5-18:F", "*S-1-5-32-544:F", "/Q")
}

func icacls(args ...string) error {
	cmd := exec.Command("icacls.exe", args...)
	cmd.SysProcAttr = &windows.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("icacls %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// LockDown makes dir readable only by SYSTEM and Administrators, removing
// inherited access such as the Users group's read access to ProgramData. The
// node's configuration and keys, and the folders holding every server's
// files, are locked down this way; each server's own folder then grants its
// account access.
func LockDown(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return icacls(dir, "/inheritance:r", "/grant:r", "*S-1-5-18:(OI)(CI)F", "*S-1-5-32-544:(OI)(CI)F", "/Q")
}

// AllowUsersRead lets every local user (and so every server account) read and
// run what is in dir, such as the Java runtimes.
func AllowUsersRead(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return icacls(dir, "/grant", "*S-1-5-32-545:(OI)(CI)RX", "/Q")
}

// AllowUsersList lets every local user (and so every server account) list
// dir itself, and nothing below it. A server's own folder sits under
// directories locked down to SYSTEM and Administrators, and Java's
// Path.toRealPath (which Paper's launcher uses) looks up every directory of a
// path by name, from the drive down, which needs this on each parent. Only
// names are listed; files and subfolders keep their own permissions.
func AllowUsersList(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return icacls(dir, "/grant", "*S-1-5-32-545:(RX)", "/Q")
}

// Remove deletes the server's account and home directory.
func (h *WindowsHost) Remove(serverID, home string) error {
	var errs []error
	if h.Isolate {
		errs = append(errs, winacct.Delete(AccountName(serverID)))
	}
	if home != "" {
		errs = append(errs, os.RemoveAll(home))
	}
	return errors.Join(errs...)
}

// jobCPURateControl is JOBOBJECT_CPU_RATE_CONTROL_INFORMATION with a hard cap.
type jobCPURateControl struct {
	ControlFlags uint32
	CPURate      uint32
}

const (
	jobObjectCPURateControlInformation = 15
	jobCPURateControlEnable            = 0x1
	jobCPURateControlHardCap           = 0x4
)

// jobBasicAccounting is JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobBasicAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// processMemoryCounters is PROCESS_MEMORY_COUNTERS.
type processMemoryCounters struct {
	Cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

var procK32GetProcessMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// errCPULimit wraps a failure to apply the CPU cap. It is not fatal: the
// server runs without the cap and a warning is logged.
var errCPULimit = errors.New("the CPU limit could not be applied")

func setJobLimits(job windows.Handle, memory, cpu int64) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE |
		windows.JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION
	if memory > 0 {
		info.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_JOB_MEMORY
		info.JobMemoryLimit = uintptr(memory)
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return fmt.Errorf("setting the memory limit: %w", err)
	}

	var rate jobCPURateControl
	if cpu > 0 {
		// The rate is in hundredths of a percent of all processors; the
		// limit is a percentage of one core.
		r := cpu * 100 / int64(runtime.NumCPU())
		r = min(max(r, 1), 10000)
		rate = jobCPURateControl{ControlFlags: jobCPURateControlEnable | jobCPURateControlHardCap, CPURate: uint32(r)}
	}
	if _, err := windows.SetInformationJobObject(job, jobObjectCPURateControlInformation,
		uintptr(unsafe.Pointer(&rate)), uint32(unsafe.Sizeof(rate))); err != nil && cpu > 0 {
		return fmt.Errorf("%w: %w", errCPULimit, err)
	}
	return nil
}

// environmentBlock builds the process environment: what Windows programs
// expect, pointed at the server's home directory, then the server's own
// variables. The node's own environment is not passed on.
func environmentBlock(spec ProcessSpec) *uint16 {
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	path := []string{filepath.Join(sysRoot, "System32"), sysRoot, filepath.Join(sysRoot, "System32", "Wbem")}
	if strings.EqualFold(filepath.Base(spec.Path), "java.exe") {
		path = append([]string{filepath.Dir(spec.Path)}, path...)
	}
	home := spec.Home
	vars := map[string]string{
		"SystemRoot":             sysRoot,
		"windir":                 sysRoot,
		"SystemDrive":            os.Getenv("SystemDrive"),
		"ComSpec":                filepath.Join(sysRoot, "System32", "cmd.exe"),
		"OS":                     "Windows_NT",
		"PATH":                   strings.Join(path, ";"),
		"PATHEXT":                ".COM;.EXE;.BAT;.CMD",
		"NUMBER_OF_PROCESSORS":   os.Getenv("NUMBER_OF_PROCESSORS"),
		"PROCESSOR_ARCHITECTURE": os.Getenv("PROCESSOR_ARCHITECTURE"),
		"USERPROFILE":            home,
		"HOME":                   home,
		"APPDATA":                filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA":           filepath.Join(home, "AppData", "Local"),
		"TEMP":                   filepath.Join(home, "Temp"),
		"TMP":                    filepath.Join(home, "Temp"),
	}
	for _, kv := range spec.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		// Server variables may not replace what keeps the process inside
		// its directories.
		if _, reserved := vars[k]; reserved {
			continue
		}
		vars[k] = v
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int { return strings.Compare(strings.ToUpper(a), strings.ToUpper(b)) })
	var block []uint16
	for _, k := range keys {
		block = append(block, utf16.Encode([]rune(k+"="+vars[k]))...)
		block = append(block, 0)
	}
	block = append(block, 0)
	return &block[0]
}

func (h *WindowsHost) Start(spec ProcessSpec) (Process, error) {
	for _, d := range []string{spec.Dir, spec.Home, filepath.Join(spec.Home, "Temp"),
		filepath.Join(spec.Home, "AppData", "Roaming"), filepath.Join(spec.Home, "AppData", "Local")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}

	var token windows.Token
	if h.Isolate {
		t, err := h.account(spec)
		if err != nil {
			return nil, fmt.Errorf("preparing the server account: %w", err)
		}
		token = t
		defer token.Close()
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("creating the job object: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = windows.TerminateJobObject(job, 1)
			_ = windows.CloseHandle(job)
		}
	}()
	if err := setJobLimits(job, spec.MemoryLimit, spec.CPULimit); err != nil {
		if !errors.Is(err, errCPULimit) {
			return nil, err
		}
		h.logf("server %s: %v", spec.ServerID, err)
	}

	// Pipes: the child's ends are inheritable, ours are not.
	sa := &windows.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	var inR, inW, outR, outW windows.Handle
	if err := windows.CreatePipe(&inR, &inW, sa, 0); err != nil {
		return nil, err
	}
	if err := windows.CreatePipe(&outR, &outW, sa, 0); err != nil {
		_ = windows.CloseHandle(inR)
		_ = windows.CloseHandle(inW)
		return nil, err
	}
	_ = windows.SetHandleInformation(inW, windows.HANDLE_FLAG_INHERIT, 0)
	_ = windows.SetHandleInformation(outR, windows.HANDLE_FLAG_INHERIT, 0)
	closeChildEnds := func() {
		_ = windows.CloseHandle(inR)
		_ = windows.CloseHandle(outW)
	}

	// Only the two pipe ends are inherited, never other handles of the node.
	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		closeChildEnds()
		return nil, err
	}
	defer attrs.Delete()
	inherit := []windows.Handle{inR, outW}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&inherit[0]), uintptr(len(inherit))*unsafe.Sizeof(inherit[0])); err != nil {
		closeChildEnds()
		return nil, err
	}

	desktop, _ := windows.UTF16PtrFromString("") // a window station of the account's own logon session
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES | windows.STARTF_USESHOWWINDOW
	si.ShowWindow = windows.SW_HIDE
	si.StdInput, si.StdOutput, si.StdErr = inR, outW, outW
	if h.Isolate {
		si.Desktop = desktop
	}

	app, err := windows.UTF16PtrFromString(spec.Path)
	if err != nil {
		closeChildEnds()
		return nil, err
	}
	cmdline, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{spec.Path}, spec.Args...)))
	if err != nil {
		closeChildEnds()
		return nil, err
	}
	dir, err := windows.UTF16PtrFromString(spec.Dir)
	if err != nil {
		closeChildEnds()
		return nil, err
	}
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW |
		windows.CREATE_NEW_PROCESS_GROUP | windows.EXTENDED_STARTUPINFO_PRESENT)
	env := environmentBlock(spec)

	var pi windows.ProcessInformation
	if h.Isolate {
		err = windows.CreateProcessAsUser(token, app, cmdline, nil, nil, true, flags, env, dir, &si.StartupInfo, &pi)
	} else {
		err = windows.CreateProcess(app, cmdline, nil, nil, true, flags, env, dir, &si.StartupInfo, &pi)
	}
	closeChildEnds()
	if err != nil {
		_ = windows.CloseHandle(inW)
		_ = windows.CloseHandle(outR)
		return nil, fmt.Errorf("starting %s: %w", filepath.Base(spec.Path), err)
	}

	// The process is suspended until it is in the job, so nothing it starts
	// can escape the limits.
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(inW)
		_ = windows.CloseHandle(outR)
		return nil, fmt.Errorf("placing the process in its job: %w", err)
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(inW)
		_ = windows.CloseHandle(outR)
		return nil, fmt.Errorf("resuming the process: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	ok = true

	h.logf("started %s for server %s (pid %d)", filepath.Base(spec.Path), spec.ServerID, pi.ProcessId)
	return &windowsProcess{
		job:    job,
		proc:   pi.Process,
		stdin:  os.NewFile(uintptr(inW), "stdin"),
		out:    os.NewFile(uintptr(outR), "output"),
		memory: spec.MemoryLimit,
	}, nil
}

type windowsProcess struct {
	job, proc windows.Handle
	stdin     *os.File
	out       *os.File

	mu     sync.Mutex
	memory int64
	closed bool
}

func (p *windowsProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *windowsProcess) Output() io.Reader     { return p.out }

func (p *windowsProcess) Wait() (int, bool, error) {
	if _, err := windows.WaitForSingleObject(p.proc, windows.INFINITE); err != nil {
		return -1, false, err
	}
	var code uint32
	_ = windows.GetExitCodeProcess(p.proc, &code)

	// The process hit its memory limit if the job's peak reached it.
	oom := false
	p.mu.Lock()
	limit := p.memory
	p.mu.Unlock()
	if limit > 0 {
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		if windows.QueryInformationJobObject(p.job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil) == nil {
			oom = int64(info.PeakJobMemoryUsed) >= limit-(1<<20)
		}
	}

	// End anything the server left running, then release the job.
	_ = windows.TerminateJobObject(p.job, 1)
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		_ = windows.CloseHandle(p.job)
		_ = windows.CloseHandle(p.proc)
		_ = p.stdin.Close()
	}
	p.mu.Unlock()
	// Give the output reader time to drain, then make sure it ends.
	time.AfterFunc(5*time.Second, func() { _ = p.out.Close() })
	return int(int32(code)), oom, nil
}

func (p *windowsProcess) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	return windows.TerminateJobObject(p.job, 1)
}

func (p *windowsProcess) Usage() (Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return Usage{}, os.ErrClosed
	}
	var acct jobBasicAccounting
	if err := windows.QueryInformationJobObject(p.job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&acct)), uint32(unsafe.Sizeof(acct)), nil); err != nil {
		return Usage{}, err
	}
	u := Usage{CPUTime: time.Duration(acct.TotalUserTime+acct.TotalKernelTime) * 100}

	// JOBOBJECT_BASIC_PROCESS_ID_LIST: two 32-bit counts (one 64-bit word on
	// x64), then the process IDs.
	const maxPIDs = 256
	buf := make([]uintptr, 1+maxPIDs)
	if err := windows.QueryInformationJobObject(p.job, windows.JobObjectBasicProcessIdList,
		uintptr(unsafe.Pointer(&buf[0])), uint32(len(buf))*uint32(unsafe.Sizeof(buf[0])), nil); err == nil {
		n := int(uint32(uint64(buf[0]) >> 32)) // NumberOfProcessIdsInList
		for _, pid := range buf[1 : 1+min(n, maxPIDs)] {
			h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
			if err != nil {
				continue
			}
			var mc processMemoryCounters
			mc.Cb = uint32(unsafe.Sizeof(mc))
			if r, _, _ := procK32GetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&mc)), uintptr(mc.Cb)); r != 0 {
				u.Memory += uint64(mc.WorkingSetSize)
			}
			_ = windows.CloseHandle(h)
		}
	}
	return u, nil
}

func (p *windowsProcess) SetLimits(memory, cpu int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.memory = memory
	if err := setJobLimits(p.job, memory, cpu); err != nil && !errors.Is(err, errCPULimit) {
		return err
	}
	return nil
}
