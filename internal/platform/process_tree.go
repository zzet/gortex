package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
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
// On Windows the processes are held in a job object. The command is created
// suspended and placed in the job before it runs, so nothing it starts can be
// outside it. On Unix the command leads its own process group, which its
// descendants join. Kill stops every process in the tree, and Close ends any
// the command left running when it exited.
type ProcessTree struct {
	cmd *exec.Cmd
	os  processTreeOS

	mu sync.Mutex
	// owned is set once every process the command starts is in the tree.
	owned bool
	// stopRequested records a Kill that arrived before then; Start carries
	// it out as soon as the tree is owned.
	stopRequested bool
}

// NewProcessTree takes cmd, which must have been made with exec.CommandContext
// and not started, and makes its context cancellation (cmd.Cancel) kill the
// whole tree. exec refuses to start a command that has a Cancel but no context.
func NewProcessTree(cmd *exec.Cmd) *ProcessTree {
	t := &ProcessTree{cmd: cmd}
	cmd.Cancel = t.Kill
	return t
}

// Start starts the command inside the tree. If the command cannot be placed
// in the tree it is stopped and Start returns an error, rather than leaving a
// process whose children could escape.
//
// exec.Cmd begins watching the command's context as soon as the process
// exists, which is before it is in the tree. A cancellation in that gap is
// held and carried out here, once killing the tree reaches everything the
// command may already have started.
func (t *ProcessTree) Start() error {
	if err := t.os.prepare(t.cmd); err != nil {
		return fmt.Errorf("process tree: %w", err)
	}
	if err := t.cmd.Start(); err != nil {
		t.os.close()
		return err
	}
	if err := t.os.adopt(t.cmd.Process); err != nil {
		_ = t.cmd.Process.Kill()
		_ = t.cmd.Wait()
		t.os.close()
		return fmt.Errorf("process tree: %w", err)
	}
	t.mu.Lock()
	t.owned = true
	stop := t.stopRequested
	t.mu.Unlock()
	if stop {
		_ = t.os.kill()
	}
	return nil
}

// Kill stops every process in the tree. Called before Start has placed the
// command in the tree, it is held until then. It is safe to call more than
// once and after the processes have exited.
func (t *ProcessTree) Kill() error {
	t.mu.Lock()
	if !t.owned {
		t.stopRequested = true
		t.mu.Unlock()
		return nil
	}
	t.mu.Unlock()
	err := t.os.kill()
	if err == nil {
		// The tree's kill reached the command too. Killing it again directly
		// is not just redundant: Windows refuses TerminateProcess on a process
		// the job is still tearing down ("Access is denied"), which would
		// report a stop that succeeded as a failure.
		return nil
	}
	// The tree could not be signalled; stop at least the command itself.
	if p := t.cmd.Process; p != nil {
		if perr := p.Kill(); perr == nil || errors.Is(perr, os.ErrProcessDone) {
			return nil
		}
	}
	return err
}

// Close is called once the command has been waited for. It ends any process
// the command left running — a launcher can exit while the tool it started
// goes on — and releases the tree.
func (t *ProcessTree) Close() {
	t.os.close()
}
