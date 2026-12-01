//go:build windows

package platform

import (
	"os"
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// processTreeOS holds the job object the command and its descendants run in.
// The job is created with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, so closing its
// last handle — Close, or Gortex itself exiting — ends every process left in
// it.
type processTreeOS struct {
	mu      sync.Mutex
	job     windows.Handle
	adopted bool
}

func (t *processTreeOS) prepare(_ *exec.Cmd) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	t.mu.Lock()
	t.job = job
	t.mu.Unlock()
}

func (t *processTreeOS) adopt(p *os.Process) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 || p == nil {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.Pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h) //nolint:errcheck // best-effort handle close
	if windows.AssignProcessToJobObject(t.job, h) == nil {
		t.adopted = true
	}
}

func (t *processTreeOS) kill() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 || !t.adopted {
		return nil
	}
	return windows.TerminateJobObject(t.job, 1)
}

func (t *processTreeOS) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
}
