//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const (
	layerWaitLine   = "initial committed base waits for a commit layer build"
	layerWaitedLine = "initial committed base waited for a commit layer build"
)

// awaitLogLine waits until a line was logged, or until giveUp is closed.
func awaitLogLine(logs *observer.ObservedLogs, line string, giveUp <-chan struct{}) bool {
	for logs.FilterMessage(line).Len() == 0 {
		select {
		case <-giveUp:
			return false
		case <-time.After(time.Millisecond):
		}
	}
	return true
}

// Given a worktree whose commit layer is being built, and that build writes all
// the time, when the family's first base is built, then its copy starts after
// the layer is finished and succeeds the first time.
func TestClaimedBaseCopyStartsAfterACommitLayer(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	b.copyRetryBackoff, b.copyRetryQuiet = shortCopyRetryBackoff, 20*time.Millisecond
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	gate := NewViewBuildGate()
	layerDone := gate.NoteCommitLayer("family", "worktree")
	defer layerDone()

	var early atomic.Bool
	restore := b.Store.SetInitialCopyHookForTest(func(ctx context.Context) {
		for len(gate.CommitLayers("family")) > 0 && ctx.Err() == nil {
			early.Store(true) // the layer's next write ends this copy
			time.Sleep(time.Millisecond)
		}
	})
	defer restore()
	built, layer := make(chan struct{}), make(chan error, 1)
	go func() {
		defer layerDone()
		waiting := make(chan struct{})
		go func() {
			if awaitLogLine(logs, layerWaitLine, built) {
				time.Sleep(200 * time.Millisecond)
				close(waiting)
			}
		}()
		for i := 0; ; i++ {
			select {
			case <-waiting:
				layer <- nil
				return
			case <-built:
				layer <- nil
				return
			case <-time.After(2 * time.Millisecond):
			}
			id := fmt.Sprintf("other/layer.go::L%d", i)
			node := &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "other/layer.go", RepoPrefix: "other"}
			if err := b.Store.AddBatchChecked([]*graph.Node{node}, nil); err != nil {
				layer <- err
				return
			}
		}
	}()

	id, _ := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID,
		HeldBy: func() []string { return gate.CommitLayers("family") }})
	close(built)
	require.NoError(t, <-layer)
	require.Equal(t, claim.GenerationID, id)
	require.False(t, early.Load(), "the copy started while the commit layer was being built")
	requireClaimedRoutes(t, logs, "copy_generation_zero")
	waits, ends := logs.FilterMessage(layerWaitLine).All(), logs.FilterMessage(layerWaitedLine).All()
	require.Len(t, waits, 1)
	require.Len(t, ends, 1)
	require.Equal(t, []any{"worktree"}, waits[0].ContextMap()["checkouts"])
	require.Equal(t, true, ends[0].ContextMap()["built"])
}

// Given a commit layer build that does not end, when the wait for it reaches
// its limit, then the copy runs all the same, and it is not held again.
func TestClaimedBaseCopyWaitForCommitLayersIsBounded(t *testing.T) {
	b, req, claim, logs := claimedCopyFixture(t)
	b.copyRetryBackoff, b.copyRetryQuiet, b.copyLayerWaitLimit = shortCopyRetryBackoff, 10*time.Millisecond, 100*time.Millisecond
	indexGenerationZero(t, b, req)
	assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
	id, _ := buildClaimedBaseWithReport(t, b, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID,
		HeldBy: func() []string { return []string{"worktree"} }})
	require.Equal(t, claim.GenerationID, id)
	requireClaimedRoutes(t, logs, "copy_generation_zero")
	ends := logs.FilterMessage(layerWaitedLine).All()
	require.Len(t, ends, 1)
	require.Equal(t, false, ends[0].ContextMap()["built"])
}

// Given a worktree whose commit layer is being built, when the family's first
// base cannot be copied, then the commit is read again only after the layer is
// finished or the wait has reached its limit, and it is copied after all if that
// is possible by then.
func TestClaimedBaseReparseStartsAfterACommitLayer(t *testing.T) {
	const copied, read = "copy_generation_zero", "reparse_git_tree"
	for _, tc := range []struct {
		name   string
		limit  time.Duration // the layer is never finished
		undone bool          // the main checkout's change is gone when the layer is finished
		yields bool          // every copy gives way, and the layer begins during the last one
		routes []string
	}{
		{name: "the main checkout has a change", routes: []string{read}},
		{name: "its change is gone after the wait", undone: true, routes: []string{copied}},
		{name: "the layer is not finished in time", limit: 50 * time.Millisecond, routes: []string{read}},
		{name: "every copy gave way", yields: true, routes: append(slices.Repeat([]string{copied}, len(shortCopyRetryBackoff)+1), read)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, req, claim, logs := claimedCopyFixture(t)
			b.copyRetryBackoff, b.copyRetryQuiet, b.copyLayerWaitLimit = shortCopyRetryBackoff, 10*time.Millisecond, tc.limit
			indexGenerationZero(t, b, req)
			assertGenerationZeroMatchesTheReservedExtractors(t, b, req)
			var layer atomic.Bool
			request := ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID,
				HeldBy: func() []string {
					if layer.Load() {
						return []string{"worktree"}
					}
					return nil
				}}
			path := filepath.Join(req.RootPath, "base.go")
			committed, err := os.ReadFile(path)
			require.NoError(t, err)
			if tc.yields {
				probe := &initialYieldCopyProbe{err: &store_sqlite.GenerationCopyYield{QueuedWriters: 1}}
				probe.before = func() { layer.Store(probe.calls > len(shortCopyRetryBackoff)) }
				request.CopySource = probe
			} else {
				layer.Store(true)
				writeFile(t, path, "package dedicated\n\nfunc Changed() {}\n")
			}
			plans := func() int { return logs.FilterMessage("claimed dedicated base source plan").Len() }
			built, early := make(chan struct{}), make(chan bool, 1)
			go func() {
				defer close(early)
				if tc.limit > 0 || !awaitLogLine(logs, layerWaitLine, built) {
					return
				}
				before := plans()
				time.Sleep(100 * time.Millisecond)
				early <- plans() > before
				if tc.undone {
					_ = os.WriteFile(path, committed, 0o644)
				}
				layer.Store(false)
			}()

			id, _ := buildClaimedBaseWithReport(t, b, request)
			close(built)
			require.False(t, <-early, "the base started while the commit layer was being built")
			require.Equal(t, claim.GenerationID, id)
			requireClaimedRoutes(t, logs, tc.routes...)
			ends := logs.FilterMessage(layerWaitedLine).All()
			require.Len(t, ends, 1)
			require.Equal(t, tc.limit == 0, ends[0].ContextMap()["built"])
		})
	}
}

// Given a base build that waits for a commit layer or for the contract inputs,
// when the build is cancelled, then it ends at once, copies nothing and keeps
// its reservation.
func TestClaimedBaseWaitsEndWithTheBuild(t *testing.T) {
	for _, waits := range []string{layerWaitLine, inputsWaitLine} {
		t.Run(waits, func(t *testing.T) {
			b, req, claim := asyncClaimedCopyFixture(t)
			core, logs := observer.New(zap.InfoLevel)
			b.Logger = zap.New(core)
			indexAsyncCopyPrimary(t, b, req, waits != inputsWaitLine)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var settled atomic.Bool
			ctx = withFirstCopySettled(ctx, func() { settled.Store(true) })
			ended := make(chan struct{})
			defer close(ended)
			var cancelled atomic.Int64
			go func() {
				if awaitLogLine(logs, waits, ended) {
					cancelled.Store(time.Now().UnixNano())
				}
				cancel()
			}()
			_, _, err := b.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{Claim: claim, RootPath: req.RootPath, WorkspaceID: req.WorkspaceID, ProjectID: req.ProjectID,
				HeldBy: func() []string { return []string{"worktree"} }, InputsRenewed: func() bool { return true }})
			require.ErrorIs(t, err, context.Canceled)
			require.Less(t, time.Since(time.Unix(0, cancelled.Load())), 10*time.Second)
			require.True(t, settled.Load(), "watcher start would wait for a copy that has not begun")
			requireClaimedRoutes(t, logs)
			row, ok, stateErr := b.Store.Catalog().GetViewGeneration(t.Context(), claim.GenerationID)
			require.NoError(t, stateErr)
			require.True(t, ok)
			require.Equal(t, store_sqlite.ViewGenerationBuilding, row.State)
		})
	}
}

// Given a linked worktree, when its cycles run, then the commit layer of a new
// worktree and of a branch switch is noted while the cycle builds it, the first
// one already when the cycle asks for the base; the cycle after a save notes
// nothing.
func TestOnlyCommitLayerBuildsHoldTheBaseCopy(t *testing.T) {
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	var atDemand, inCycle []string
	c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, Incarnation: "incarnation-worktree", RequestBase: func(string) {
		atDemand = gate.CommitLayers(f.familyID)
	}})
	c.cycleBarrier = func(context.Context) { inCycle = gate.CommitLayers(f.familyID) }
	noted := []string{f.checkoutID}

	out := runOneBackgroundCycle(t, c)
	require.NoError(t, out.Err)
	require.Positive(t, out.CommitGenerationID)
	require.Equal(t, noted, atDemand, "the base was asked for before the layer was noted")
	require.Equal(t, noted, inCycle)
	require.Empty(t, gate.CommitLayers(f.familyID), "the note outlived its cycle")

	inCycle = nil
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 1\n}\n")
	out = runOneBackgroundCycle(t, c)
	require.NoError(t, out.Err)
	require.True(t, out.DirtyBuilt, "the save built nothing")
	require.Empty(t, inCycle, "a build after a save holds the base copy")

	f.commitTreeB()
	out = runOneBackgroundCycle(t, c)
	require.NoError(t, out.Err)
	require.True(t, out.CommitBuilt, "the new commit built no commit layer")
	require.Equal(t, noted, inCycle)
	require.Empty(t, gate.CommitLayers(f.familyID))
	require.Empty(t, gate.CommitLayers("another family"))
}

// Given a worktree whose new commit layer is refused because the store's log is
// full, when it waits for room, then the base copy stays held and no cycle runs.
// An edit or a moving tree that stops a cycle early changes nothing about that.
// The layer is built seconds after there is room, and the copy is held no longer
// than somebody needs the layer.
func TestCommitLayerWaitingForWALHeadroomHoldsTheBaseCopy(t *testing.T) {
	type waiting struct {
		*coordinatorFixture
		c    *CheckoutCoordinator
		full atomic.Bool
	}
	for _, tc := range []struct {
		name  string
		end   func(t *testing.T, w *waiting)
		built bool
	}{
		{name: "the log has room", built: true, end: func(_ *testing.T, w *waiting) { w.full.Store(false) }},
		{name: "HEAD goes back to a commit that has its layer", end: func(t *testing.T, w *waiting) {
			builderGit(t, w.worktree, "reset", "--hard", "HEAD~1")
			w.c.Signal("HEAD moved")
		}},
		{name: "the folder is gone", end: func(t *testing.T, w *waiting) { require.NoError(t, os.RemoveAll(w.worktree)) }},
		{name: "the worktree is removed", end: func(t *testing.T, w *waiting) { require.NoError(t, w.c.Close()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			f.bubble(t, func(t *testing.T) {
				gate := NewViewBuildGate()
				gate.Open()
				outcomes := make(chan CheckoutCycle, 64)
				w := &waiting{coordinatorFixture: f}
				w.c = f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, PollInterval: defaultCheckoutPollInterval,
					cycleDone: func(out CheckoutCycle) { outcomes <- out }})
				w.c.refreshWALReadyCheck = func() bool { return !w.full.Load() }
				var moving atomic.Bool
				w.c.holdSample = func(ctx context.Context) error {
					if moving.Load() {
						return fmt.Errorf("%w: %w", gitstate.ErrDirtyUnavailable, gitstate.ErrDirtyMoved)
					}
					_, err := w.c.cycleSample(ctx)
					return err
				}
				settle := func(wait time.Duration) (cycles []CheckoutCycle) {
					time.Sleep(wait)
					synctest.Wait()
					for len(outcomes) > 0 {
						cycles = append(cycles, <-outcomes)
						require.NoError(t, cycles[len(cycles)-1].Err)
					}
					return cycles
				}
				last := func(cycles []CheckoutCycle) CheckoutCycle {
					require.NotEmpty(t, cycles)
					return cycles[len(cycles)-1]
				}
				noted := []string{f.checkoutID}
				moving.Store(true)
				w.c.Signal("new worktree")
				require.True(t, last(settle(time.Second)).Held)
				require.Equal(t, noted, gate.CommitLayers(f.familyID), "the base copy could start before the first look")
				moving.Store(false)
				require.False(t, last(settle(time.Second)).Held)
				require.Empty(t, gate.CommitLayers(f.familyID))

				w.full.Store(true)
				f.commitTreeB()
				w.c.Signal("new commit")
				require.Equal(t, stallReasonWALPressure, last(settle(time.Second)).rescheduledBy)
				require.Empty(t, settle(2*time.Minute), "a cycle ran although the log was full")
				require.Equal(t, noted, gate.CommitLayers(f.familyID), "the base copy could start in the pause")
				require.Equal(t, defaultCheckoutPollInterval, w.c.failedCyclePollDelay(), "a build that never began counts as a failed one")

				w.c.byteMu.Lock()
				w.c.byteDemand++
				w.c.byteMu.Unlock()
				w.c.Signal("an edit")
				require.Equal(t, "byte_demand", last(settle(time.Second)).YieldedTo)
				require.Equal(t, noted, gate.CommitLayers(f.familyID), "the base copy could start during an edit")
				moving.Store(true)
				w.c.decrementByteDemand()
				w.c.wakeAfterPhysicalDemand(false)
				require.True(t, last(settle(time.Second)).Held)
				require.Equal(t, noted, gate.CommitLayers(f.familyID), "the base copy could start while the tree moves")
				moving.Store(false)
				require.Equal(t, stallReasonWALPressure, last(settle(time.Second)).rescheduledBy)

				tc.end(t, w)
				var built bool
				for _, out := range settle(maxRefreshWALBackoff + time.Second) {
					built = built || out.CommitBuilt
				}
				require.Equal(t, tc.built, built)
				require.Empty(t, gate.CommitLayers(f.familyID), "the note outlived the wait")
			})
		})
	}
}

// Given a worktree with a commit layer to build, when a cycle ends without it,
// then the note stays only if another cycle follows by itself. A worktree that
// was deferred may wait for the base, which its note would hold.
func TestNoteOfACommitLayerAfterACycleWithoutIt(t *testing.T) {
	report := func(out CheckoutCycle) func(*CheckoutCoordinator) {
		return func(c *CheckoutCoordinator) { c.reportCheckoutCycle(t.Context(), 0, out) }
	}
	for _, tc := range []struct {
		name  string
		end   func(*CheckoutCoordinator)
		stays bool
	}{
		{"a save interrupted it", report(CheckoutCycle{Rescheduled: true, YieldedTo: "byte_mutation"}), true},
		{"a save waits for WAL headroom", report(CheckoutCycle{Err: fmt.Errorf("commit layer: %w", store_sqlite.ErrWarmupWALPressure)}), true},
		{"it failed", report(CheckoutCycle{Err: os.ErrNotExist}), false},
		{"it was deferred", report(CheckoutCycle{Deferred: true}), false},
		{"the family is not admitted", (*CheckoutCoordinator).deferCycle, false},
	} {
		gate := NewViewBuildGate()
		c := &CheckoutCoordinator{familyID: "family", checkoutID: "worktree", gate: gate, logger: zap.NewNop()}
		c.noteCommitLayer(true)
		tc.end(c)
		require.Equal(t, tc.stays, len(gate.CommitLayers("family")) == 1, tc.name)
	}
}

// Given a base whose copy waits for a commit layer, when somebody waits for
// that base, or HEAD moves on, or the daemon stops, then the wait for the layer
// ends right away.
func TestWaitForACommitLayerNeverHoldsSomebodyWhoWaits(t *testing.T) {
	setup := func(t *testing.T) (*lifecycleFixture, *InitialBasePublisher, string, *observer.ObservedLogs) {
		core, logs := observer.New(zap.InfoLevel)
		f := newLifecycleFixture(t, zap.New(core))
		installStartupPublisherRuntime(t, f)
		gate := NewViewBuildGate()
		gate.Open()
		f.lc.SetBuildGate(gate)
		root := f.gitRepo("held")
		registered, err := f.lc.Register(t.Context(), config.RepoEntry{Path: root, Name: "held"}, TrackSourceCLI)
		require.NoError(t, err)
		allocateDependentCheckout(t, f, registered.FamilyID, "held-dependent")
		t.Cleanup(gate.NoteCommitLayer(registered.FamilyID, "checkout-held-dependent"))
		publisher := startupPublisher(t, f)
		publisher.Schedule(registered.Prefix)
		publisher.BeginDraining()
		giveUp, stop := context.WithTimeout(t.Context(), time.Minute)
		defer stop()
		require.True(t, awaitLogLine(logs, layerWaitLine, giveUp.Done()), "the base did not wait for the commit layer")
		require.Empty(t, publisher.Outcomes())
		return f, publisher, registered.Prefix, logs
	}
	t.Run("a caller waits for the base", func(t *testing.T) {
		f, publisher, prefix, logs := setup(t)
		defer f.close()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		outcomes, err := publisher.JoinScheduled(ctx)
		require.NoError(t, err)
		require.Len(t, outcomes, 1)
		require.NoError(t, outcomes[0].Err)
		require.Equal(t, outcomes[0].GenerationID, f.familyOf(prefix).ActiveGenerationID)
		requireClaimedRoutes(t, logs, "copy_generation_zero")
	})
	t.Run("HEAD moves", func(t *testing.T) {
		f, publisher, prefix, _ := setup(t)
		defer f.close()
		publisher.headReturned(prefix)
		require.Eventually(t, func() bool { return len(publisher.Outcomes()) == 1 }, time.Minute, 10*time.Millisecond)
	})
	t.Run("the daemon stops", func(t *testing.T) {
		f, _, _, _ := setup(t)
		started := time.Now()
		f.close()
		require.Less(t, time.Since(started), time.Minute)
	})
}

// Given a base whose copy waits for a commit layer or for the contract inputs,
// when its repository is removed, whose cleanup waits for the build, then the
// copy is not held.
func TestClosingARepositoryReleasesItsBaseCopy(t *testing.T) {
	slot := &dedicatedBaseOwnerAdmission{}
	p := &dedicatedBasePublisher{runtime: &dedicatedBaseRuntime{}, admission: slot}
	heldBy := untilClosing(p, func() []string { return []string{"worktree"} })
	renewed := untilClosing(p, func() bool { return true })
	require.Equal(t, []string{"worktree"}, heldBy())
	require.True(t, renewed())
	slot.closing = true
	require.Empty(t, heldBy())
	require.False(t, renewed())
}
