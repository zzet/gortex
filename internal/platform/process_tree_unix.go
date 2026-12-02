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

func (t *processTreeOS) prepare(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	return nil
}

// adopt records the group. The command is its leader from its first
// instruction, so anything it has started already is in the group.
func (t *processTreeOS) adopt(p *os.Process) error {
	if p == nil {
		return errors.New("no process")
	}
	t.mu.Lock()
	t.pid = p.Pid
	t.mu.Unlock()
	return nil
}

func (t *processTreeOS) kill() error {
	t.mu.Lock()
	pid := t.pid
	t.mu.Unlock()
	return killGroup(pid)
}

// close signals whatever is left of the group, then forgets it.
//
// It runs just after the leader has been waited for. A launcher can exit while
// the tool it started goes on, holding the output open; without this the run
// would return and remove the tool's working files with the tool still
// running. Signalling a group whose leader has been reaped is safe while any
// member remains, because the system does not reuse a group's number while
// the group exists. If none remains, the signal finds no group, unless the
// number has been handed to a new group leader in the moment since the wait,
// which would require the system to cycle through every process number.
func (t *processTreeOS) close() {
	t.mu.Lock()
	pid := t.pid
	t.pid = 0
	t.mu.Unlock()
	_ = killGroup(pid)
}

func killGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
