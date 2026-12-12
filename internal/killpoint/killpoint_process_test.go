package killpoint

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A helper process (this test binary re-run on TestHelperKillPointChild)
// starts with the seam armed by its environment, the way a crash-recovery
// test arms the process it kills; the parent waits for the parked line and
// kills it there (TerminateProcess on Windows), as the store's upgrade kill
// tests do.

const (
	killPointChildEnv   = "GORTEX_TEST_KILLPOINT_CHILD"
	killPointPassedLine = "killpoint-child: passed the other phase"
	killPointChildWait  = 2 * time.Minute
)

// TestHelperKillPointChild is the helper process: armed from its start
// environment, it reaches another phase, then the armed one, and must not
// get past it.
func TestHelperKillPointChild(t *testing.T) {
	if os.Getenv(killPointChildEnv) != "1" {
		t.Skip("helper process for TestKillPointArmedProcessParksUntilKilled")
	}
	logger, err := zap.NewDevelopment() // logs to stderr
	require.NoError(t, err)
	phase := ArmFromEnv(logger)
	require.NotEmpty(t, phase, "the child must start armed")
	Reached(phase + "_other")
	fmt.Fprintln(os.Stderr, killPointPassedLine)
	Reached(phase)
	t.Fatalf("Reached(%q) returned in an armed process", phase)
}

func TestKillPointArmedProcessParksUntilKilled(t *testing.T) {
	const phase = "node_loop"
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperKillPointChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), killPointChildEnv+"=1", EnvVar+"="+phase)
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

	parked := make(chan string, 1)
	transcript := make(chan string, 1)
	go func() {
		var seen strings.Builder
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			seen.WriteString(line + "\n")
			if strings.Contains(line, ParkedMarker(phase)) {
				select {
				case parked <- line:
				default:
				}
			}
		}
		transcript <- seen.String()
		close(parked)
	}()

	select {
	case line, ok := <-parked:
		if !ok {
			waitErr := cmd.Wait()
			exited = true
			t.Fatalf("child exited without parking (%v):\nstderr:\n%s\nstdout:\n%s", waitErr, <-transcript, stdout.String())
		}
		pidAtEnd := regexp.MustCompile(regexp.QuoteMeta(ParkedMarker(phase)) + strconv.Itoa(cmd.Process.Pid) + `\b`)
		require.Regexp(t, pidAtEnd, line, "the parked line names the child's pid")
	case <-time.After(killPointChildWait):
		t.Fatalf("child did not park at %s within %s", phase, killPointChildWait)
	}

	// Parked means it stays there: give a goroutine that got past the seam
	// time to finish the test, then kill it.
	time.Sleep(200 * time.Millisecond)
	require.NoError(t, cmd.Process.Kill())
	var seen string
	select {
	case seen = <-transcript:
	case <-time.After(killPointChildWait):
		t.Fatal("child's stderr did not close after the kill")
	}
	waitErr := cmd.Wait()
	exited = true
	require.Error(t, waitErr, "a killed process does not report success")

	armedAt := strings.Index(seen, "killpoint: armed")
	passedAt := strings.Index(seen, killPointPassedLine)
	parkedAt := strings.Index(seen, ParkedMarker(phase))
	require.GreaterOrEqual(t, armedAt, 0, "arming is logged:\n%s", seen)
	require.Greater(t, passedAt, armedAt, "another phase does not park:\n%s", seen)
	require.Greater(t, parkedAt, passedAt, "the armed phase parks:\n%s", seen)
	require.NotContains(t, stdout.String(), "FAIL", "the child got past the seam")
	require.NotContains(t, stdout.String(), "PASS", "the child got past the seam")
}
