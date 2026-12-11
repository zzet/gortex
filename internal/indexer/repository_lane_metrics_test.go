package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// The repository lane's wait and hold histograms are split by the class a
// tenant was admitted at: a point patch an edit waits on is interactive,
// every other tenant (external file events, coalesced reconciles, deferred
// passes, topology, enrichment, janitors) is background. The keys are spelled
// out because they are what the status payload carries.
const (
	laneWaitInteractive = "views_repository_lane_wait_seconds{class=interactive}"
	laneWaitBackground  = "views_repository_lane_wait_seconds{class=background}"
	laneHoldInteractive = "views_repository_lane_hold_seconds{class=interactive}"
	laneHoldBackground  = "views_repository_lane_hold_seconds{class=background}"
)

func laneDurationDelta(before, after viewmetrics.Snapshot, key string) int64 {
	return after.Durations[key].Count - before.Durations[key].Count
}

func TestRepositoryLaneWaitAndHoldAreObservedByClass(t *testing.T) {
	ctx := context.Background()
	c := newRepositoryMutationCoordinator(func([]string) (*IndexResult, error) { return &IndexResult{}, nil })

	before := viewmetrics.Read()
	const held = 20 * time.Millisecond
	require.NoError(t, c.runExclusiveFor(ctx, OutputEntryDeferredPasses, func() error {
		time.Sleep(held) // the tenure being measured, not a wait for a condition
		return nil
	}))
	require.NoError(t, c.runExclusiveFor(withInteractiveRepositoryLane(ctx), OutputEntryWatcherPatchGraph, func() error { return nil }))
	after := viewmetrics.Read()

	require.Equal(t, int64(1), laneDurationDelta(before, after, laneWaitInteractive), "the edit's point patch admission is an interactive wait")
	require.Equal(t, int64(1), laneDurationDelta(before, after, laneHoldInteractive), "the point patch's tenure is an interactive hold")
	require.GreaterOrEqual(t, laneDurationDelta(before, after, laneWaitBackground), int64(1), "the deferred pass's admission is a background wait")
	require.GreaterOrEqual(t, laneDurationDelta(before, after, laneHoldBackground), int64(1), "the deferred pass's tenure is a background hold")
	require.GreaterOrEqual(t, after.Durations[laneHoldBackground].Longest, held, "a hold lasts at least as long as its tenant held the lane")
}

// A coalesced reconcile pass waits for the lane like any blocking admission;
// a try-admission never waits, so it adds a hold and no wait.
func TestRepositoryLaneReconcileWaitsAndTryAdmissionOnlyHolds(t *testing.T) {
	ctx := context.Background()
	c := newRepositoryMutationCoordinator(func([]string) (*IndexResult, error) { return &IndexResult{}, nil })

	before := viewmetrics.Read()
	_, err := c.reconcile(ctx, []string{"a.go"})
	require.NoError(t, err)
	afterReconcile := viewmetrics.Read()
	require.GreaterOrEqual(t, laneDurationDelta(before, afterReconcile, laneWaitBackground), int64(1), "a reconcile pass waited for the lane")
	require.GreaterOrEqual(t, laneDurationDelta(before, afterReconcile, laneHoldBackground), int64(1), "a reconcile pass held the lane")

	// The drain takes the lane once more to find no waiters; let it stop.
	require.Eventually(t, func() bool { return !c.stats().Running && !c.laneHeld() }, 5*time.Second, time.Millisecond)
	afterReconcile = viewmetrics.Read()
	release, ok := c.tryExclusive(OutputEntryContractRepair)
	require.True(t, ok)
	release()
	afterTry := viewmetrics.Read()
	// Other tests' background lanes may still settle, so background counts
	// are lower bounds; nothing here is interactive.
	require.GreaterOrEqual(t, laneDurationDelta(afterReconcile, afterTry, laneHoldBackground), int64(1), "a try-admission holds the lane, as background")
	require.Zero(t, laneDurationDelta(afterReconcile, afterTry, laneHoldInteractive), "a try-admission is never interactive")
	require.Zero(t, laneDurationDelta(afterReconcile, afterTry, laneWaitInteractive), "a try-admission never waited")
}

// The status payload is where a benchmark reads the lane and build-wait
// percentiles from: ViewsHealth's counters carry each series' p95 next to
// its count and total.
func TestViewsHealthCarriesWaitPercentiles(t *testing.T) {
	ctx := context.Background()
	c := newRepositoryMutationCoordinator(func([]string) (*IndexResult, error) { return &IndexResult{}, nil })
	require.NoError(t, c.runExclusiveFor(withInteractiveRepositoryLane(ctx), OutputEntryWatcherPatchGraph, func() error { return nil }))
	viewmetrics.Observe(viewmetrics.ViewBuildWaitSeconds, 10*time.Millisecond, viewmetrics.BuildPriorityInteractive)

	var lifecycle *CheckoutLifecycle
	health, _ := lifecycle.ViewsHealth(ctx) // a nil lifecycle still reports the registry
	for _, key := range []string{
		laneWaitInteractive + "|p95_ms",
		laneHoldInteractive + "|p95_ms",
		"views_build_wait_seconds{priority=interactive}|p95_ms",
	} {
		require.Contains(t, health.Counters, key)
	}
}
