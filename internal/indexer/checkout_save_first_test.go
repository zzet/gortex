//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A file saved with any editor, in a checkout somebody has asked about, goes
// before the build of a commit in another checkout. A branch switch, a large
// change and a change in a checkout nobody uses wait for that build.
func TestASaveOnDiskGoesBeforeACommitBuildElsewhere(t *testing.T) {
	save := func(t *testing.T, f *coordinatorFixture) {
		builderWriteTree(t, f.worktree, map[string]string{"helper.go": "package fixture\n\nfunc Helper() { _ = 1 }\n"})
	}
	for _, tc := range []struct {
		name   string
		used   bool
		change func(*testing.T, *coordinatorFixture)
		first  bool
	}{
		{"a save", true, save, true},
		{"a save in a checkout nobody uses", false, save, false},
		{"a branch switch", true, func(_ *testing.T, f *coordinatorFixture) { f.commitTreeB() }, false},
		{"a large change", true, func(t *testing.T, f *coordinatorFixture) {
			files := map[string]string{}
			for i := range importInteractivePaths + 1 {
				files[fmt.Sprintf("many%d.go", i)] = fmt.Sprintf("package fixture\n\nfunc Many%d() {}\n", i)
			}
			builderWriteTree(t, f.worktree, files)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			gate := NewViewBuildGate()
			gate.Open()
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{Gate: gate})
			c.cycle(t.Context())
			before := f.route()
			if tc.used {
				c.wantRebase("a question", true)
			}
			tc.change(t, f)

			building := make(chan struct{})
			_, outcomes, stopBuild := startLaneYieldCycle(t, gate, 0, func(ctx context.Context) {
				close(building)
				<-ctx.Done()
			})
			<-building
			taken := make(chan struct{})
			go func() {
				defer close(taken)
				c.cycle(t.Context())
			}()
			if !tc.first {
				awaitCheckoutSelectionQueues(t, gate, 0, 1)
				require.Zero(t, gate.Stats().YieldRequests, "the commit build was asked to give way")
				stopBuild()
			}
			select {
			case <-taken:
			case <-time.After(20 * time.Second):
				stopBuild()
				<-taken
				t.Fatal("the change waited for the commit build")
			}
			if tc.first {
				require.Equal(t, laneYieldedToInteractive, awaitLaneYieldOutcome(t, outcomes).YieldedTo)
				require.NotEqual(t, before.DirtyGenerationID, f.route().DirtyGenerationID, "the save was not taken in")
			}
		})
	}
}

// awaitAskedToYield waits until the build under ctx has been asked for the lane:
// it is stopped, or will be at the end of the part it is held for.
func awaitAskedToYield(ctx context.Context) {
	y, _ := ctx.Value(buildCommitPointKey{}).(*backgroundLaneYield)
	for y != nil && ctx.Err() == nil { // nil: this turn cannot be stopped
		y.mu.Lock()
		wanted := y.wanted
		y.mu.Unlock()
		if wanted {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// Somebody saves elsewhere in every turn a commit build gets, right at its
// start. The build is stopped three times, then finishes one part per turn, and
// its layer is that of a build nobody stopped. No save waits for more than one
// part. Without a published base nothing is kept after a stop, so there the
// turn after the third stop finishes the layer.
func TestACommitIsTakenInWhileSavesElsewhereGoOn(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	idle := CheckoutCoordinatorConfig{Debounce: time.Hour, PollInterval: -1}
	baseTree, targetTree := admissionTreePair(4)
	withBase := func(t *testing.T) (*commitResumeFixture, *CheckoutCoordinator) {
		f := newCommitResumeFixture(t, baseTree, goTypesManager(t))
		builderWriteTree(t, f.worktree, targetTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "target")
		c := f.newCoordinator(t, idle)
		c.commitPassInLane = true // outside it no save waits for the pass
		return f, c
	}
	// saveInEveryTurn queues an interactive build at the start of each turn.
	saveInEveryTurn := func(t *testing.T, c *CheckoutCoordinator) (served chan error) {
		served = make(chan error, 32)
		c.cycleBarrier = func(ctx context.Context) {
			go func() {
				waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				release, err := c.gate.Acquire(waitCtx, ViewBuildInteractive)
				if err == nil {
					release()
				}
				served <- err
			}()
			awaitAskedToYield(ctx)
		}
		return served
	}
	turnsUntilBuilt := func(t *testing.T, c *CheckoutCoordinator, limit int) (int, CheckoutCycle) {
		served := saveInEveryTurn(t, c)
		for turn := 1; turn <= limit; turn++ {
			out := runOneBackgroundCycle(t, c)
			require.NoError(t, out.Err)
			require.NoError(t, <-served)
			if out.CommitBuilt {
				return turn, out
			}
			require.Equal(t, laneYieldedToInteractive, out.YieldedTo)
			require.Equal(t, turn > maxViewBuildYields, c.suspendedDeadline.Load() != 0, "kept after turn %d", turn)
		}
		t.Fatalf("the commit was not taken in within %d turns", limit)
		return 0, CheckoutCycle{}
	}

	t.Run("a save in every turn", func(t *testing.T) {
		whole, c := withBase(t)
		want := runOneBackgroundCycle(t, c)
		require.NoError(t, want.Err)
		require.True(t, want.CommitBuilt)

		f, c := withBase(t)
		_, got := turnsUntilBuilt(t, c, maxViewBuildYields+int(commitStageMetadataWritten))
		assertGenerationArtifactsEqual(t, whole.store, want.CommitGenerationID, f.store, got.CommitGenerationID)
	})

	t.Run("a turn won by waiting", func(t *testing.T) {
		f, c := withBase(t)
		f.gate.backgroundStarvation = 0
		f.gate.interactiveBurst = maxInteractiveBuildBurst
		release, err := f.gate.Acquire(t.Context(), ViewBuildInteractive)
		require.NoError(t, err)
		served := make(chan error, 1)
		go func() {
			release, err := f.gate.Acquire(t.Context(), ViewBuildInteractive)
			if err == nil {
				release()
			}
			served <- err
		}()
		go func() {
			defer release()
			awaitCheckoutSelectionQueues(t, f.gate, 1, 1)
		}()
		out := runOneBackgroundCycle(t, c)
		require.NoError(t, <-served)
		require.Equal(t, laneYieldedToInteractive, out.YieldedTo, "the save waited for the whole build")
		require.NotZero(t, c.suspendedDeadline.Load(), "the first part was not kept")
	})

	t.Run("no published base", func(t *testing.T) {
		f := newCoordinatorFixture(t)
		f.commitTreeB()
		gate := NewViewBuildGate()
		gate.Open()
		c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, PollInterval: -1})
		served := saveInEveryTurn(t, c)
		for turn := 1; ; turn++ {
			out := runOneBackgroundCycle(t, c)
			require.NoError(t, errors.Join(out.Err, <-served))
			if out.CommitBuilt {
				require.Equal(t, maxViewBuildYields+1, turn)
				return
			}
			require.LessOrEqual(t, turn, maxViewBuildYields, "the commit was not taken in")
		}
	})
}

// Only the commit layer is held. The working tree that the same cycle takes in
// after it, and a large working tree in a turn won by waiting, give way to a
// save again once they have taken one step.
func TestTheHoldOfACommitLayerEndsWithIt(t *testing.T) {
	for name, start := range map[string]func(context.Context, *ViewBuildGate) (context.Context, *backgroundLaneYield){
		"the working tree after it": func(ctx context.Context, gate *ViewBuildGate) (context.Context, *backgroundLaneYield) {
			ctx, y := armBackgroundLaneYield(ctx, gate, maxViewBuildYields)
			reachBuildCommitPoint(ctx)
			return ctx, y
		},
		"a large working tree in a turn won by waiting": func(ctx context.Context, gate *ViewBuildGate) (context.Context, *backgroundLaneYield) {
			gate.mu.Lock()
			gate.activeStarved = true
			gate.mu.Unlock()
			ctx, y := privateImportLaneContext(ctx)
			y, err := rearmBackgroundLaneYield(ctx, gate, y)
			require.NoError(t, err)
			return ctx, y
		},
	} {
		t.Run(name, func(t *testing.T) {
			gate := NewViewBuildGate()
			gate.Open()
			release, err := gate.Acquire(t.Context(), ViewBuildBackground)
			require.NoError(t, err)
			defer release()
			ctx, y := start(t.Context(), gate)
			defer y.close()
			_, err = rearmBackgroundLaneYield(ctx, gate, y)
			require.NoError(t, err)
			go func() { _, _ = gate.Acquire(t.Context(), ViewBuildInteractive) }()
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the save waited for the working tree")
			}
		})
	}
}
