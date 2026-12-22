package indexer

import (
	"bufio"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	retrackKillStoreEnv = "GORTEX_TEST_RETRACK_KILL_STORE"
	retrackKillRepoEnv  = "GORTEX_TEST_RETRACK_KILL_REPO"
	retrackKillModeEnv  = "GORTEX_TEST_RETRACK_KILL_MODE"
	// retrackKillReadyLine is what a helper that parks in its own code, not
	// at a test point, prints once it is there.
	retrackKillReadyLine = "retrack-kill-child: ready to be killed"
	// retrackKillPrefix is the repository's prefix in every kill test.
	retrackKillPrefix = "repo"
)

// retrackKillChildLogger logs warnings and the seam's lines to stderr, where
// the parent watches for the parked line.
func retrackKillChildLogger() *zap.Logger {
	return zap.New(zapcore.NewCore(
		zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()),
		zapcore.Lock(os.Stderr), zapcore.WarnLevel))
}

// retrackKillWait bounds how long a helper may take to reach its point.
const retrackKillWait = 5 * time.Minute

// killChildWhenReady re-runs this test binary on helper with env added,
// waits until a stderr line contains ready, then kills the process
// (TerminateProcess on Windows) and waits for it before the caller touches
// the store.
func killChildWhenReady(t *testing.T, helper, ready string, env ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+helper+"$", "-test.count=1")
	// The helper's own temporary files go under this test's directory: a
	// killed process removes nothing.
	tmp := t.TempDir()
	cmd.Env = append(append(os.Environ(), "TMPDIR="+tmp, "TEMP="+tmp, "TMP="+tmp, "GORTEX_PARSER_ISOLATION=0"), env...)
	// Backstop: Wait returns this long after the process exits even if a
	// grandchild still holds its pipes.
	cmd.WaitDelay = 10 * time.Second
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err)
	var stdout strings.Builder
	cmd.Stdout = &stdout
	require.NoError(t, cmd.Start())
	exited := false
	defer func() {
		if !exited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	parked := make(chan struct{}, 1)
	transcript := make(chan string, 1)
	go func() {
		var seen strings.Builder
		scanner := bufio.NewScanner(stderr)
		scanner.Buffer(make([]byte, 64<<10), 1<<20)
		for scanner.Scan() {
			line := scanner.Text()
			seen.WriteString(line + "\n")
			if strings.Contains(line, ready) {
				select {
				case parked <- struct{}{}:
				default:
				}
			}
		}
		transcript <- seen.String()
		close(parked)
	}()
	select {
	case _, ok := <-parked:
		if !ok {
			// The scanner can stop with the helper still alive (a stderr
			// line over its buffer): kill it before waiting.
			_ = cmd.Process.Kill()
			waitErr := cmd.Wait()
			exited = true
			t.Fatalf("helper exited before %q (%v):\nstderr:\n%s\nstdout:\n%s", ready, waitErr, <-transcript, stdout.String())
		}
	case <-time.After(retrackKillWait):
		t.Fatalf("helper did not reach %q within %s", ready, retrackKillWait)
	}
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait() // a killed process reports its signal, not success
	exited = true
}
