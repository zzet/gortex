//go:build !windows

package platform

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// processTreeOS makes the command the leader of a new process group, which
// its descendants join unless they start a group of their own.
type processTreeOS struct {
	mu  sync.Mutex
	pid int
}

func (t *processTreeOS) prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func (t *processTreeOS) adopt(p *os.Process) {
	if p == nil {
		return
	}
	t.mu.Lock()
	t.pid = p.Pid
	t.mu.Unlock()
}

func (t *processTreeOS) kill() error {
	t.mu.Lock()
	pid := t.pid
	t.mu.Unlock()
	if pid <= 0 {
		return nil
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// release forgets the group. It does not signal it: once the leader has been
// waited for, its process ID — and so the group's — can be reused.
func (t *processTreeOS) release() {
	t.mu.Lock()
	t.pid = 0
	t.mu.Unlock()
}
