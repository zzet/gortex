package platform

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProcessTreeHelper stands in for an index tool started through a
// launcher. As "launcher" it starts itself again as "tool", handing over its
// output, and waits; as "early-launcher" it does the same and exits at once;
// as "tool" it records its process ID and runs for a minute.
func TestProcessTreeHelper(t *testing.T) {
	switch mode := os.Getenv("GORTEX_PROCESS_TREE_HELPER"); mode {
	case "launcher", "early-launcher":
		tool := exec.Command(os.Args[0], "-test.run=^TestProcessTreeHelper$")
		tool.Env = append(os.Environ(), "GORTEX_PROCESS_TREE_HELPER=tool")
		tool.Stdout, tool.Stderr = os.Stdout, os.Stderr
		if err := tool.Start(); err != nil {
			os.Exit(3)
		}
		if mode == "early-launcher" {
			os.Exit(0)
		}
		time.Sleep(time.Minute)
	case "tool":
		_ = os.WriteFile(os.Getenv("GORTEX_PROCESS_TREE_PIDFILE"), []byte(strconv.Itoa(os.Getpid())), 0o644)
		time.Sleep(time.Minute)
	}
}

// startTreeHelper starts the helper in the given mode inside a ProcessTree.
// killFirst calls Kill before Start, as a cancellation that arrives before
// the command is in the tree would. It returns the tree, its command, and the
// file the tool writes its process ID to.
func startTreeHelper(t *testing.T, mode string, killFirst bool) (*ProcessTree, *exec.Cmd, string) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "tool.pid")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProcessTreeHelper$")
	cmd.Env = append(os.Environ(), "GORTEX_PROCESS_TREE_HELPER="+mode, "GORTEX_PROCESS_TREE_PIDFILE="+pidFile)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.WaitDelay = time.Second
	ConfigureBackgroundCommand(cmd)
	tree := NewProcessTree(cmd)
	if killFirst {
		require.NoError(t, tree.Kill())
	}
	require.NoError(t, tree.Start())
	t.Cleanup(func() {
		if pid, ok := toolPID(pidFile); ok && ProcessAlive(pid) {
			_ = KillProcess(pid)
		}
	})
	return tree, cmd, pidFile
}

func toolPID(pidFile string) (int, bool) {
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(string(raw))
	return pid, err == nil && pid > 0
}

func waitForTool(t *testing.T, pidFile string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		var ok bool
		pid, ok = toolPID(pidFile)
		return ok
	}, 20*time.Second, 20*time.Millisecond, "the launcher never started the tool")
	return pid
}

func waitReturns(t *testing.T, cmd *exec.Cmd, within time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(within):
		t.Fatalf("Wait did not return within %s", within)
	}
}

// TestProcessTreeKillStopsTheToolBehindALauncher: killing the tree stops the
// tool the launcher started, not only the launcher, and the wait returns.
func TestProcessTreeKillStopsTheToolBehindALauncher(t *testing.T) {
	tree, cmd, pidFile := startTreeHelper(t, "launcher", false)
	pid := waitForTool(t, pidFile)

	require.NoError(t, tree.Kill())
	waitReturns(t, cmd, 10*time.Second)
	tree.Close()
	assert.Eventually(t, func() bool { return !ProcessAlive(pid) }, 5*time.Second, 20*time.Millisecond,
		"the tool behind the launcher must be stopped with it")
}

// TestProcessTreeKillBeforeOwnershipIsCarriedOut: exec.Cmd watches the
// command's context from the moment the process exists, which is before Start
// has placed it in the tree. A cancellation in that gap must not stop only
// the launcher and let the tool it may already have started run on: the stop
// is held and carried out once the tree is owned.
func TestProcessTreeKillBeforeOwnershipIsCarriedOut(t *testing.T) {
	tree, cmd, pidFile := startTreeHelper(t, "launcher", true)

	waitReturns(t, cmd, 10*time.Second)
	tree.Close()
	if pid, ok := toolPID(pidFile); ok {
		assert.Eventually(t, func() bool { return !ProcessAlive(pid) }, 5*time.Second, 20*time.Millisecond,
			"a tool started before the stop was carried out must be stopped too")
	}
}

// TestProcessTreeCloseEndsWhatAnEarlyExitingLauncherLeft: a launcher can exit
// at once while the tool it started runs on, holding the output open. The wait
// gives up after WaitDelay; Close must then stop the tool, or the caller goes
// on (and removes the tool's working files) with the tool still running.
func TestProcessTreeCloseEndsWhatAnEarlyExitingLauncherLeft(t *testing.T) {
	tree, cmd, pidFile := startTreeHelper(t, "early-launcher", false)
	pid := waitForTool(t, pidFile)

	waitReturns(t, cmd, 10*time.Second)
	require.True(t, ProcessAlive(pid), "the tool outlives the launcher until the tree is closed")
	tree.Close()
	assert.Eventually(t, func() bool { return !ProcessAlive(pid) }, 5*time.Second, 20*time.Millisecond,
		"closing the tree must stop what the launcher left running")
}
