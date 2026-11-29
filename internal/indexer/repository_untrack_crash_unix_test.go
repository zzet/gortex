//go:build unix

package indexer

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// These tests cover the one boundary the unit and returned-error tests around
// the explicit untrack cannot: the process actually exits after the durable
// untrack work has committed and before — or instead of — the configuration
// write. The purge, the cleanup journal and the checkout rows are on disk; the
// tracked-repository entry is not removed yet. A restart has to finish the
// untrack without repeating committed work and without re-tracking the
// repository from the stale entry.
//
// The existing config-write retry test parks the same phase on a returned
// error. This pair uses a real SIGKILL, so no deferred write, WAL checkpoint or
// in-process continuation gets a chance to run.

// Environment names that hand the disposable fixture to the helper process.
const (
	untrackCrashDBEnv   = "GORTEX_TEST_UNTRACK_CRASH_DB"
	untrackCrashCfgEnv  = "GORTEX_TEST_UNTRACK_CRASH_CFG"
	untrackCrashDirEnv  = "GORTEX_TEST_UNTRACK_CRASH_DIR"
	untrackCrashMainEnv = "GORTEX_TEST_UNTRACK_CRASH_MAIN"
)

// TestHelperExplicitUntrackCrashChild is the helper process: it reopens the
// fixture the parent built, runs the explicit untrack and is killed by its own
// test seam exactly at the durable configuration boundary.
func TestHelperExplicitUntrackCrashChild(t *testing.T) {
	dbPath := os.Getenv(untrackCrashDBEnv)
	if dbPath == "" {
		t.Skip("helper process for TestExplicitUntrackCrashAtConfigurationBoundary")
	}
	f := &lifecycleFixture{
		t:       t,
		dir:     os.Getenv(untrackCrashDirEnv),
		dbPath:  dbPath,
		cfgPath: os.Getenv(untrackCrashCfgEnv),
		watcher: newFakeWatcher(),
		notify:  &countingNotifier{},
		clock:   newManualClock(),
	}
	f.open()
	defer f.close()

	repositoryConfigFinalizeHook = func() {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		for {
			time.Sleep(time.Hour)
		}
	}
	if _, err := f.lc.Untrack(context.Background(), os.Getenv(untrackCrashMainEnv)); err != nil {
		t.Fatalf("untrack returned before the configuration boundary: %v", err)
	}
	t.Fatal("untrack finished without the crash hook firing")
}

// TestExplicitUntrackCrashAtConfigurationBoundary crashes a real process at the
// durable untrack/configuration boundary and proves a restart converges on the
// same result an uninterrupted untrack produces.
func TestExplicitUntrackCrashAtConfigurationBoundary(t *testing.T) {
	f := newFamilyFixture(t, "untrack-crash")
	main, dir, dbPath, cfgPath := f.main, f.dir, f.dbPath, f.cfgPath
	mainPrefix, primaryGraph, familyID := f.mainPrefix, f.primaryGraph, f.familyID
	f.close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperExplicitUntrackCrashChild$")
	cmd.Env = append(os.Environ(),
		untrackCrashDBEnv+"="+dbPath,
		untrackCrashCfgEnv+"="+cfgPath,
		untrackCrashDirEnv+"="+dir,
		untrackCrashMainEnv+"="+main,
	)
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr,
		"the helper has to die at the boundary, not exit on its own; output:\n%s", output)
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok, "helper exit carries no wait status: %v", err)
	require.True(t, status.Signaled() && status.Signal() == syscall.SIGKILL,
		"helper exited without the boundary SIGKILL (signaled=%v signal=%v); output:\n%s",
		status.Signaled(), status.Signal(), output)

	ctx := context.Background()
	f.open()
	defer f.close()

	// The crash really landed at the durable boundary: the cleanup journal owns
	// the teardown and the dedicated graph row is still there, while the
	// tracked-repository entry was never removed.
	require.True(t, f.configLists(main), "the crash must land before the configuration write")
	entries, err := f.catalog.ListCleanupEntries(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, entries, "the crash must land after the cleanup journal was committed")
	_, graphPresent, err := f.catalog.GetDedicatedGraph(ctx, primaryGraph)
	require.NoError(t, err)
	require.True(t, graphPresent, "the release phase must not have finished before the crash")

	// A daemon restart resumes the journal and finishes the untrack. Two
	// drivers can replay the same journal — this Resume call and the cleanup
	// runtime's own repair loop — and the loser is refused by the
	// completed-cleanup guard, so the contract fixes the outcome, not which
	// driver produced it: the entry retires exactly once and the configuration
	// entry goes with it. A Seed error is reported only if the state never
	// converges.
	seedErr := f.lc.Seed(ctx)

	deadline := time.Now().Add(10 * time.Second)
	for f.configLists(main) || len(cleanupEntries(t, f.lifecycleFixture)) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("restart did not finish the untrack (seed error: %v): config still lists the repo=%v journal=%+v",
				seedErr, f.configLists(main), cleanupEntries(t, f.lifecycleFixture))
		}
		time.Sleep(10 * time.Millisecond)
	}

	require.False(t, f.configLists(main), "restart left the untracked repository in the configuration")
	require.Empty(t, cleanupEntries(t, f.lifecycleFixture), "restart left cleanup journal entries behind")
	_, graphPresent, err = f.catalog.GetDedicatedGraph(ctx, primaryGraph)
	require.NoError(t, err)
	require.False(t, graphPresent, "restart left the dedicated graph row behind")
	checkouts, err := f.catalog.ListCheckouts(ctx, familyID)
	require.NoError(t, err)
	require.Empty(t, checkouts, "restart left checkout rows behind")
	require.Nil(t, f.mi.GetMetadata(mainPrefix), "restart re-tracked the repository the untrack removed")
}

// cleanupEntries reads the cleanup journal through the fixture's live store.
func cleanupEntries(t *testing.T, f *lifecycleFixture) []store_sqlite.CleanupEntry {
	t.Helper()
	entries, err := f.catalog.ListCleanupEntries(context.Background())
	require.NoError(t, err)
	return entries
}
