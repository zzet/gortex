package platform

import (
	"errors"
	"os"
	"os/exec"
)

// ProcessTree runs a command so that stopping it stops every process it
// started, not only the first one.
//
// exec.CommandContext kills only the process it started. A tool launched
// through a wrapper — a .cmd or shell script, npm's launcher for a Node
// program — is a grandchild of Gortex, so cancelling killed the wrapper and
// left the tool running. The tool also keeps the wrapper's output pipes open,
// so cmd.Wait went on waiting for it: the cancelled run neither stopped nor
// returned. Use NewProcessTree for a command whose children must not outlive
// it, and set cmd.WaitDelay so a wait stays bounded whatever happens.
//
// On Windows the processes are held in a job object: Kill terminates every
// process in it, and Close terminates any still running, so a tool's
// leftover children end with the run. On Unix the command leads its own
// process group, and Kill signals the whole group.
type ProcessTree struct {
	cmd *exec.Cmd
	os  processTreeOS
}

// NewProcessTree prepares cmd, which must not have been started, and makes
// its context cancellation (cmd.Cancel) kill the whole tree.
func NewProcessTree(cmd *exec.Cmd) *ProcessTree {
	t := &ProcessTree{cmd: cmd}
	t.os.prepare(cmd)
	cmd.Cancel = t.Kill
	return t
}

// Start starts the command and places it in the tree before it can start a
// child of its own in the common case. A command that could not be placed is
// still started; Kill then falls back to killing that one process.
func (t *ProcessTree) Start() error {
	if err := t.cmd.Start(); err != nil {
		t.os.release()
		return err
	}
	t.os.adopt(t.cmd.Process)
	return nil
}

// Kill stops every process in the tree. It is safe to call more than once
// and after the processes have exited.
func (t *ProcessTree) Kill() error {
	err := t.os.kill()
	if p := t.cmd.Process; p != nil {
		if perr := p.Kill(); perr != nil && !errors.Is(perr, os.ErrProcessDone) && err == nil {
			err = perr
		}
	}
	return err
}

// Close releases the tree once the command has been waited for. On Windows
// it also ends any process the command left running.
func (t *ProcessTree) Close() {
	t.os.release()
}
