//go:build windows

package winnode

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const createNoWindow = 0x08000000

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}

var (
	jobsMu sync.Mutex
	jobs   = map[*exec.Cmd]windows.Handle{}
)

// attachProcess puts the node in a job object that ends it, and every game server it
// started, when the service's handle closes, so nothing outlives a crashed service.
func attachProcess(cmd *exec.Cmd) func() {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil
	}
	err = windows.AssignProcessToJobObject(job, h)
	_ = windows.CloseHandle(h)
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil
	}
	jobsMu.Lock()
	jobs[cmd] = job
	jobsMu.Unlock()
	return func() {
		jobsMu.Lock()
		delete(jobs, cmd)
		jobsMu.Unlock()
		// The node has exited; closing the job ends anything it left running.
		_ = windows.CloseHandle(job)
	}
}

// killProcess ends the node and everything in its job.
func killProcess(cmd *exec.Cmd) {
	jobsMu.Lock()
	job, ok := jobs[cmd]
	jobsMu.Unlock()
	if ok {
		_ = windows.TerminateJobObject(job, 1)
		return
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
