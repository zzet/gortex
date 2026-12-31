//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// offLaneFixture is a checkout with a commit to take in over a published base.
func offLaneFixture(t *testing.T) (*commitResumeFixture, *CheckoutCoordinator) {
	t.Helper()
	return offLaneFixtureWithCompilers(t, "2")
}

// The default number of compilers depends on the memory of the computer.
func offLaneFixtureWithCompilers(t *testing.T, compilers string) (*commitResumeFixture, *CheckoutCoordinator) {
	t.Helper()
	t.Setenv("GORTEX_GOTYPES_CONCURRENCY", compilers)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	baseTree, targetTree := admissionTreePair(4)
	targetTree["guide.md"] = "# Guide\n\nHow the pivot is called.\n"
	f := newCommitResumeFixture(t, baseTree, goTypesManager(t))
	builderWriteTree(t, f.worktree, targetTree)
	builderGit(t, f.worktree, "add", "-A")
	builderGit(t, f.worktree, "commit", "-m", "target")
	return f, f.newCoordinator(t, CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1})
}

// laneTakenDuringPass runs one cycle. Another build gets the lane as soon as the
// commit build leaves it, and keeps it until the commit build has finished its
// pass, waits for the lane, and meanwhile has run.
func (f *commitResumeFixture) laneTakenDuringPass(t *testing.T, c *CheckoutCoordinator, meanwhile func(ctx context.Context)) CheckoutCycle {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	waits := func() bool { return f.gate.Stats().BackgroundQueued > 0 }
	taken := make(chan func(), 1)
	c.cycleBarrier = func(context.Context) {
		go func() {
			if release, err := f.gate.Acquire(ctx, ViewBuildBackground); err == nil {
				taken <- release
			}
		}()
		for !waits() && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
	}
	outcomes := make(chan CheckoutCycle, 1)
	c.cycleDone = func(out CheckoutCycle) { outcomes <- out }
	defer func() { c.cycleBarrier, c.cycleDone = nil, nil }()
	go c.cycle(ctx)

	var release func()
	select {
	case release = <-taken:
	case <-ctx.Done():
		t.Fatal("the lane was not given back")
	}
	for !waits() && ctx.Err() == nil && len(outcomes) == 0 {
		time.Sleep(time.Millisecond)
	}
	if !waits() {
		release()
		t.Fatal("the commit build kept the lane during its pass")
	}
	func() {
		defer release()
		meanwhile(ctx)
	}()
	select {
	case out := <-outcomes:
		return out
	case <-ctx.Done():
		t.Fatal("the commit build did not end")
		return CheckoutCycle{}
	}
}

// requireNoGraphRows fails if the unfinished commit layer has a node or an edge.
func (f *commitResumeFixture) requireNoGraphRows(t *testing.T) {
	t.Helper()
	building := 0
	for _, row := range commitGenerationsForCheckout(t, f.catalog, f.checkoutID) {
		if row.State == store_sqlite.ViewGenerationBuilding {
			building++
			layer := f.store.AtGeneration(row.GenerationID)
			require.Zero(t, layer.NodeCount()+layer.EdgeCount(), "graph rows were written outside the lane")
		}
	}
	require.Equal(t, 1, building)
}

// The pass of a commit build runs while another build has the lane, and beside a
// large import. Its layer is that of a build that never left the lane. A pass
// that cannot hold its graph in memory is back in the lane before it writes it.
func TestTheCommitPassRunsOutsideTheLane(t *testing.T) {
	inLane, c := offLaneFixture(t)
	c.commitPassInLane = true
	want := runOneBackgroundCycle(t, c)
	require.NoError(t, want.Err)
	require.True(t, want.CommitBuilt)

	for name, inMemory := range map[string]bool{"in memory": true, "straight to disk": false} {
		t.Run(name, func(t *testing.T) {
			if !inMemory {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			}
			f, c := offLaneFixture(t)
			got := f.laneTakenDuringPass(t, c, func(ctx context.Context) {
				f.requireNoGraphRows(t)
				release, err := f.gate.acquireImportPreparation(ctx)
				require.NoError(t, err, "a large import waited for the commit pass")
				release()
			})
			require.NoError(t, got.Err)
			require.True(t, got.CommitBuilt)
			assertGenerationArtifactsEqual(t, inLane.store, want.CommitGenerationID, f.store, got.CommitGenerationID)
		})
	}
}

// What moves while a commit build waits for the lane is found before its first
// row is written. The next cycle takes in the new state.
func TestTheCommitPassChecksItsInputsBackInTheLane(t *testing.T) {
	for name, move := range map[string]func(*testing.T, *commitResumeFixture){
		"another commit": func(t *testing.T, f *commitResumeFixture) {
			builderWriteTree(t, f.worktree, map[string]string{"more.go": "package fixture\nfunc More() { Pivot() }\n"})
			builderGit(t, f.worktree, "add", "-A")
			builderGit(t, f.worktree, "commit", "-m", "more")
		},
		"another base": func(t *testing.T, f *commitResumeFixture) {
			builderWriteTree(t, f.primary, map[string]string{"base.go": "package fixture\nfunc Base() {}\n"})
			builderGit(t, f.primary, "add", "-A")
			builderGit(t, f.primary, "commit", "-m", "base")
			publishBaseForTB(t, f.committedBaseFixture)
		},
		"a corrected base": func(t *testing.T, f *commitResumeFixture) {
			corr, err := f.store.BeginDerivedCorrection(t.Context(), store_sqlite.DerivedCorrectionRequest{
				GenerationID: f.baseGen, Pass: "a_test", FromVersion: 0, ToVersion: 1, EdgeKinds: []graph.EdgeKind{graph.EdgeAccessesField},
			})
			require.NoError(t, err)
			require.NoError(t, corr.ReplaceSourceEdges(t.Context(), []string{"x.go::X"}, []*graph.Edge{
				{From: "x.go::X", To: "x.go::X", Kind: graph.EdgeAccessesField, FilePath: "x.go", Line: 1},
			}, nil))
			_, err = corr.Finish(t.Context())
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := offLaneFixture(t)
			written := false
			drainSubBatchHook = func() { written = true }
			t.Cleanup(func() { drainSubBatchHook = nil })
			out := f.laneTakenDuringPass(t, c, func(context.Context) { move(t, f) })
			require.False(t, out.CommitBuilt)
			require.False(t, written, "the layer was written for a state that is gone")

			next := runOneBackgroundCycle(t, c)
			require.NoError(t, next.Err)
			require.True(t, next.CommitBuilt)
			require.True(t, written)
		})
	}
}

// A build in the lane that has to wait for memory ends the pass outside it,
// which waits for the lane with that memory. The pass then runs in the lane.
func TestTheCommitPassMakesRoomForABuildInTheLane(t *testing.T) {
	f, c := offLaneFixture(t)
	memory := newIndexMemoryAdmissionBudget(1) // one pass at a time
	c.builder.Admissions = New(f.store, builderRegistry(), config.Default().Index, zap.NewNop())
	c.builder.Admissions.indexMemoryAdmission = memory
	out := f.laneTakenDuringPass(t, c, func(ctx context.Context) {
		require.EqualValues(t, 1, memory.snapshot().used)
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		lease, err := memory.acquire(ctx, 1)
		require.NoError(t, err, "the build in the lane waited for the one that waits for the lane")
		lease.Release()
	})
	require.False(t, out.CommitBuilt)
	require.True(t, out.Rescheduled)
	require.True(t, c.commitPassInLane)

	next := runOneBackgroundCycle(t, c)
	require.NoError(t, next.Err)
	require.True(t, next.CommitBuilt)
	require.False(t, c.commitPassInLane)
	require.Zero(t, memory.snapshot().used)
}

func TestTheCommitPassKeepsASelectionsInteractiveTurn(t *testing.T) {
	_, c := offLaneFixture(t)
	c.prioritizeSelection("selection")
	interactive := false
	c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
		if stage == commitStagePassDone {
			interactive = c.gate.heldInteractive()
		}
	}
	out := runOneBackgroundCycle(t, c)
	require.NoError(t, out.Err)
	require.True(t, out.CommitBuilt)
	require.True(t, interactive, "the selected build queued again as background work")
}

func TestCancelPromotedSelectionBeforeCommitPass(t *testing.T) {
	_, c := offLaneFixture(t)
	g := c.gate
	release, err := g.Acquire(t.Context(), ViewBuildBackground)
	require.NoError(t, err)
	defer release()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.cycle(ctx)
	}()
	defer func() { cancel(); <-done }()
	require.Eventually(t, func() bool { return g.Stats().BackgroundQueued == 1 }, 10*time.Second, time.Millisecond)
	c.PrioritizeSelection()
	require.Equal(t, 1, g.Stats().InteractiveQueued)
	cancel()
	<-done

	stats := g.Stats()
	require.Zero(t, stats.BackgroundQueued)
	require.Zero(t, stats.InteractiveQueued)
	require.EqualValues(t, 1, stats.CanceledInteractive)
	require.Zero(t, stats.CanceledBackground)
	g.mu.Lock()
	defer g.mu.Unlock()
	require.Zero(t, g.promotableQueued)
	require.Zero(t, g.flipsQueued)
}

// With one compiler at a time an edit elsewhere would end the pass's type check.
func TestTheCommitPassStaysInTheLaneWithOneCompiler(t *testing.T) {
	_, c := offLaneFixtureWithCompilers(t, "1")
	turns := uint64(0)
	c.builder.commitStageReached = func(_ context.Context, stage commitBuildStage) {
		if stage == commitStagePassDone {
			turns = c.gate.Stats().AdmittedBackground
		}
	}
	require.True(t, runOneBackgroundCycle(t, c).CommitBuilt)
	require.EqualValues(t, 1, turns, "the pass left the lane")
}

// A save that comes while the pass writes its rows waits for the last of them.
// Stopped before that, the pass would start over.
func TestTheCommitPassIsKeptWhenASaveComesWhileItIsWritten(t *testing.T) {
	f, c := offLaneFixture(t)
	served := make(chan error, 1)
	var cycle context.Context
	drainSubBatchHook = func() {
		drainSubBatchHook = nil
		go func() { served <- f.askForLane(t.Context()) }()
		y, _ := cycle.Value(buildCommitPointKey{}).(*backgroundLaneYield)
		for next := y; next != nil; next = next.following() {
			y = next
		}
		for wanted := false; !wanted && cycle.Err() == nil; time.Sleep(time.Millisecond) {
			y.mu.Lock()
			wanted = y.wanted
			y.mu.Unlock()
		}
	}
	t.Cleanup(func() { drainSubBatchHook = nil })
	c.cycleBarrier = func(ctx context.Context) { cycle = ctx }
	out := runOneBackgroundCycle(t, c)
	require.NoError(t, <-served)
	require.Equal(t, laneYieldedToInteractive, out.YieldedTo)
	require.NotZero(t, c.suspendedDeadline.Load(), "the pass was lost")
	require.True(t, runOneBackgroundCycle(t, c).CommitBuilt)
}

// A change in the checkout itself, or the end of the daemon, does stop a pass
// from outside while it writes its rows. Nothing of it is used or kept, the lane
// is free, and the next cycle takes the commit in.
func TestTheCommitPassStoppedWhileItIsWrittenLeavesNothing(t *testing.T) {
	f, c := offLaneFixture(t)
	rows := drainYieldRows
	drainYieldRows = 1
	t.Cleanup(func() { drainYieldRows, drainSubBatchHook = rows, nil })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	outside, written := false, 0
	drainSubBatchHook = func() {
		if written++; written == 5 {
			outside = f.gate.Stats().AdmittedBackground == 2
			cancel()
		}
	}
	var out CheckoutCycle
	c.cycleDone = func(got CheckoutCycle) { out = got }
	c.cycle(ctx)
	c.cycleDone, drainSubBatchHook = nil, nil
	require.True(t, outside, "the pass did not come back into the lane")
	require.Equal(t, 5, written, "rows were written after the stop")
	require.False(t, out.CommitBuilt)
	require.Zero(t, c.suspendedDeadline.Load())
	for _, row := range commitGenerationsForCheckout(t, f.catalog, f.checkoutID) {
		require.NotContains(t, []store_sqlite.ViewGenerationState{store_sqlite.ViewGenerationBuilding, store_sqlite.ViewGenerationReady}, row.State)
	}
	require.NoError(t, f.askForLane(t.Context()))
	require.True(t, runOneBackgroundCycle(t, c).CommitBuilt)
}

// A type-check repair never queues for the lane, and an edit of its own checkout
// ends it only while it has the lane. So it does not leave it.
func TestATypecheckRepairStaysInTheLane(t *testing.T) {
	// With one compiler every commit pass stays in the lane.
	t.Setenv("GORTEX_GOTYPES_CONCURRENCY", "2")
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	b.buildRefused(t)
	release()
	before, during := f.gate.Stats().AdmittedBackground, uint64(0)
	b.duringRepair(func(context.Context) { during = f.gate.Stats().AdmittedBackground })
	out := b.poll(t)
	require.NoError(t, out.Err)
	require.True(t, out.Recomposed)
	require.Equal(t, before+1, during, "the repair left the lane")
}

// The lane looks free while a commit build elsewhere runs its pass outside it. A
// repair that took it would keep that build from its first row.
func TestATypecheckRepairWaitsForACommitPassOutsideTheLane(t *testing.T) {
	f := newTypecheckRepairFixture(t)
	b := f.checkout(t, "alpha")
	release := f.holdSlots(t)
	b.buildRefused(t)
	release()
	passDone, err := f.gate.acquirePlace(t.Context(), &f.gate.commitPass)
	require.NoError(t, err)
	require.True(t, idle(b.poll(t)), "a repair started beside a commit pass")
	passDone()
	out := b.poll(t)
	require.NoError(t, out.Err)
	require.True(t, out.Recomposed)
}

// waitForCommitPass runs one cycle of c while the commit-pass place is held,
// runs meanwhile once c has left the lane to wait for that place, then releases
// the place and returns c's cycle outcome.
func (f *commitResumeFixture) waitForCommitPass(t *testing.T, c *CheckoutCoordinator, meanwhile func(ctx context.Context)) CheckoutCycle {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	releasePlace, err := f.gate.acquirePlace(ctx, &f.gate.commitPass)
	require.NoError(t, err)
	placeReleased := false
	defer func() {
		if !placeReleased {
			releasePlace()
		}
	}()

	entered := make(chan struct{}, 1)
	c.cycleBarrier = func(context.Context) { entered <- struct{}{} }
	outcomes := make(chan CheckoutCycle, 1)
	c.cycleDone = func(out CheckoutCycle) { outcomes <- out }
	defer func() { c.cycleBarrier, c.cycleDone = nil, nil }()

	go c.cycle(ctx)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the commit build did not enter the lane")
	}
	// Once c detaches to wait for commitPass, another background build can
	// take and release the lane immediately.
	releaseLane, err := f.gate.Acquire(ctx, ViewBuildBackground)
	require.NoError(t, err)
	releaseLane()
	require.Eventually(t, f.gate.commitPassWaiting, 5*time.Second, time.Millisecond, "the commit build did not block on commitPass")

	meanwhile(ctx)
	placeReleased = true
	releasePlace()

	select {
	case out := <-outcomes:
		return out
	case <-ctx.Done():
		t.Fatal("the commit build did not finish after releasing commitPass")
		return CheckoutCycle{}
	}
}

// When another worktree publishes the same commit's layer while this one waits
// for the commit-pass place, this checkout reuses that layer instead of
// building a second copy.
func TestTheCommitPassReusesALayerPublishedWhileItWaits(t *testing.T) {
	f, c := offLaneFixture(t)
	target := builderGit(t, f.worktree, "rev-parse", "HEAD")
	second, _ := f.secondWorktreeCoordinator(t, target)
	second.commitPassInLane = true

	var built CheckoutCycle
	out := f.waitForCommitPass(t, c, func(context.Context) {
		built = runOneBackgroundCycle(t, second)
		require.NoError(t, built.Err)
		require.True(t, built.CommitBuilt)
	})
	require.NoError(t, out.Err)
	require.False(t, out.CommitBuilt, "the second worktree rebuilt a commit layer that was already published")
	require.True(t, out.CommitReused)
	require.Equal(t, built.CommitGenerationID, out.CommitGenerationID)
}

// If this checkout commits again while waiting for the commit-pass place, it
// must not adopt the layer built for the old commit.
func TestTheCommitPassDoesNotReuseAnOldLayerAfterAnotherCommit(t *testing.T) {
	f, c := offLaneFixture(t)
	target := builderGit(t, f.worktree, "rev-parse", "HEAD")
	second, _ := f.secondWorktreeCoordinator(t, target)
	second.commitPassInLane = true

	var built CheckoutCycle
	out := f.waitForCommitPass(t, c, func(context.Context) {
		built = runOneBackgroundCycle(t, second)
		require.NoError(t, built.Err)
		require.True(t, built.CommitBuilt)
		builderWriteTree(t, f.worktree, map[string]string{"more.go": "package fixture\nfunc More() { Pivot() }\n"})
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "more")
	})
	require.False(t, out.CommitBuilt)
	require.False(t, out.CommitReused, "the checkout adopted a commit layer for an older HEAD")
	require.NotEqual(t, built.CommitGenerationID, out.CommitGenerationID)

	next := runOneBackgroundCycle(t, c)
	require.NoError(t, next.Err)
	require.True(t, next.CommitBuilt)
}
