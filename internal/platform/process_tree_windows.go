//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// processTreeOS holds the job object the command and its descendants run in.
// The job is created with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, so closing its
// last handle — Close, or Gortex itself exiting — ends every process left in
// it.
//
// Windows adds a process to its parent's job only when the process is
// created; a child started before its parent joined a job stays outside it.
// So the command is created suspended, assigned to the job, and only then
// allowed to run.
type processTreeOS struct {
	mu  sync.Mutex
	job windows.Handle
}

func (t *processTreeOS) prepare(cmd *exec.Cmd) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("set job object limits: %w", err)
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Added to the flags already set (ConfigureBackgroundCommand's
	// CREATE_NO_WINDOW, for one), not in place of them.
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	t.mu.Lock()
	t.job = job
	t.mu.Unlock()
	return nil
}

// adopt assigns the suspended command to the job and then lets it run.
func (t *processTreeOS) adopt(p *os.Process) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 || p == nil {
		return errors.New("no job object or process")
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.Pid))
	if err != nil {
		return fmt.Errorf("open process %d: %w", p.Pid, err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // best-effort handle close
	if err := windows.AssignProcessToJobObject(t.job, h); err != nil {
		return fmt.Errorf("assign process %d to job: %w", p.Pid, err)
	}
	return resumeProcess(uint32(p.Pid))
}

// resumeProcess resumes the threads of a process created suspended. exec.Cmd
// closes the handle of the process's first thread, so the thread is found
// again by listing the system's threads; a process created suspended has only
// that one.
func resumeProcess(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("list threads: %w", err)
	}
	defer windows.CloseHandle(snapshot) //nolint:errcheck // best-effort handle close
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	resumed := 0
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		th, oerr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if oerr != nil {
			return fmt.Errorf("open thread %d of process %d: %w", entry.ThreadID, pid, oerr)
		}
		_, rerr := windows.ResumeThread(th)
		_ = windows.CloseHandle(th)
		if rerr != nil {
			return fmt.Errorf("resume thread %d of process %d: %w", entry.ThreadID, pid, rerr)
		}
		resumed++
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return fmt.Errorf("list threads: %w", err)
	}
	if resumed == 0 {
		return fmt.Errorf("process %d has no thread to resume", pid)
	}
	return nil
}

func (t *processTreeOS) kill() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 {
		return nil
	}
	return windows.TerminateJobObject(t.job, 1)
}

// close closes the job's handle, which ends every process still in it.
func (t *processTreeOS) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
}
