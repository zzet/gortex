//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

// followupYieldFixture is a live coordinator that owes a follow-up for one
// edit: the test runs its cycles, and the follow-up worker runs as in the
// daemon unless the test turns it off. onFollowupBuild, once set, runs before
// the prepublish fence of each build started while it is set.
type followupYieldFixture struct {
	f               *coordinatorFixture
	c               *CheckoutCoordinator
	mgr             *semantic.Manager
	cycles          chan CheckoutCycle
	onFollowupBuild atomic.Pointer[func()]
	first           kindParityEdit
}

func newFollowupYieldFixture(t *testing.T) *followupYieldFixture {
	t.Helper()
	t.Setenv("GORTEX_ENRICHMENT_FOLLOWUP", "on")
	mgr := goTypesManager(t)
	x := &followupYieldFixture{mgr: mgr, cycles: make(chan CheckoutCycle, 8), first: kindParityEdits()[0]}
	x.f = newCoordinatorFixtureIndexedBy(t, kindParityTree(), builderIndexSemantic(mgr))
	builder := builderNewBuilder(x.f.store)
	builder.Semantic = mgr
	builder.wholeModuleCompilerLoad = false
	gate := NewViewBuildGate()
	gate.Open()
	x.c = x.f.coordinator(t, CheckoutCoordinatorConfig{
		Builder: builder, Gate: gate, Debounce: time.Hour, debounceDemand: true,
		cycleDone: func(out CheckoutCycle) { x.cycles <- out },
		dirtyBarrier: func() {
			if hook := x.onFollowupBuild.Load(); hook != nil {
				(*hook)()
			}
		},
	})
	x.c.followup.quiet = -1
	x.c.followup.manual.Store(true)
	coordinatorReconcile(t, x.c)
	applyKindParityEdit(t, x.f.worktree, x.first)
	coordinatorReconcile(t, x.c)
	require.NotEmpty(t, semanticOwed(t, x.c), "fixture: the edit owes no follow-up")
	return x
}

// blockFirstBuild makes the next build wait at its prepublish barrier until
// release is called, and counts the builds that reach it. A test that fails
// meanwhile releases it too: closing the coordinator waits for the build.
func (x *followupYieldFixture) blockFirstBuild(t *testing.T) (entered <-chan struct{}, release func(), builds *atomic.Int32) {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(out) })
	t.Cleanup(release)
	builds = &atomic.Int32{}
	hook := func() {
		if builds.Add(1) == 1 {
			close(in)
			<-out
		}
	}
	x.onFollowupBuild.Store(&hook)
	return in, release, builds
}

// requireSettled checks that nothing is owed and that the served view equals a
// clean index of the working tree.
func (x *followupYieldFixture) requireSettled(t *testing.T, label string, edits ...kindParityEdit) {
	t.Helper()
	debt, _, err := x.c.PendingDerived(t.Context())
	require.NoError(t, err)
	require.Empty(t, debt, "%s: still owed", label)
	primary := newKindParityPrimaryWith(t, x.f.worktree, x.mgr)
	var paths []string
	for _, edit := range edits {
		paths = append(paths, edit.paths()...)
	}
	primary.save(paths)
	view := chainMaterialize(t, x.f)
	defer view.Close()
	kindParityCheckIndexed(t, label, x.f.worktree, view.Reader, nil,
		func() graph.Reader { return primary.store }, builderIndexSemantic(x.mgr))
}

func followupYieldReceive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// followupYieldAwaitCancel holds a follow-up that has the lane until it is
// canceled, so that it cannot finish first on a slow machine.
func followupYieldAwaitCancel(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(30 * time.Second):
		t.Error("the follow-up that holds the lane was never canceled")
	}
}

// A save's own cycle has no refresh ticket when an editor wrote the file: it
// takes the cycle lock and queues for the build lane in the background. The
// follow-up holding that lane cannot install its result past the lock, so it
// gives way at once, and the worker pays the debt of both edits after the
// save is published.
func TestEnrichmentFollowupYieldsToItsCheckoutsQueuedCycle(t *testing.T) {
	x := newFollowupYieldFixture(t)
	c := x.c
	entered, release, _ := x.blockFirstBuild(t)
	c.followup.manual.Store(false)
	c.scheduleEnrichmentFollowup()
	followupYieldReceive(t, entered, "the follow-up's build")

	second := kindParityEdits()[1]
	applyKindParityEdit(t, x.f.worktree, second)
	go c.cycle(context.Background())
	require.Eventually(t, func() bool { return c.gate.Stats().BackgroundQueued > 0 }, 30*time.Second, time.Millisecond,
		"the save's cycle never queued for the lane")
	release()

	out := followupYieldReceive(t, x.cycles, "the save's cycle")
	require.NoError(t, out.Err)
	require.True(t, out.DirtyBuilt)
	c.waitEnrichmentFollowups()
	stats := c.EnrichmentFollowupStats()
	require.Equal(t, 1, stats.Canceled, "the follow-up did not give way: %+v", stats)
	require.Zero(t, stats.HeadMoved+stats.TreeMoved+stats.Failed, "a build was finished for nothing: %+v", stats)
	require.Equal(t, 1, stats.Landed, "the debt after the save was not paid once: %+v", stats)
	require.Equal(t, 2, stats.Started, "the cycle's wakeup ran a follow-up more than the one that served it: %+v", stats)
	x.requireSettled(t, "after the save and its follow-up", x.first, second)
}

// A follow-up that has not got the lane yet gives way as well: it queued ahead
// of the save's cycle and would build, for nothing, before it.
func TestEnrichmentFollowupQueuedForTheLaneYieldsToItsCheckoutsCycle(t *testing.T) {
	x := newFollowupYieldFixture(t)
	c := x.c
	releaseLane, err := c.gate.Acquire(t.Context(), ViewBuildBackground)
	require.NoError(t, err)
	defer func() { releaseLane() }()
	outcome := make(chan EnrichmentFollowupOutcome, 1)
	go func() { outcome <- c.runEnrichmentFollowup(context.Background()) }()
	require.Eventually(t, func() bool { return c.gate.Stats().BackgroundQueued == 1 }, 30*time.Second, time.Millisecond)

	second := kindParityEdits()[1]
	applyKindParityEdit(t, x.f.worktree, second)
	go c.cycle(context.Background())
	require.Equal(t, followupCanceled, followupYieldReceive(t, outcome, "the queued follow-up"))
	// The cycle may end without publishing, and then schedules nothing.
	c.followup.mu.Lock()
	again := c.followup.again
	c.followup.mu.Unlock()
	require.True(t, again, "a follow-up that gave way does not come back for its debt")
	releaseLane()
	releaseLane = func() {}
	out := followupYieldReceive(t, x.cycles, "the save's cycle")
	require.NoError(t, out.Err)
	require.True(t, out.DirtyBuilt)
	require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
	x.requireSettled(t, "after the save and its follow-up", x.first, second)
}

// An import gives the lane up while it prepares its payload, and keeps the
// cycle lock. The follow-up that gave way must not take that lane: it could not
// install its result either, and the import would wait for it to publish.
func TestEnrichmentFollowupStaysOutOfADetachedImport(t *testing.T) {
	x := newFollowupYieldFixture(t)
	c := x.c
	// Another checkout's import has the preparation slot, so this cycle's
	// import waits for it with the lane given up.
	otherImport, err := c.gate.acquireImportPreparation(t.Context())
	require.NoError(t, err)
	t.Cleanup(otherImport)
	cycleCtx, stopCycle := context.WithCancel(context.Background())
	t.Cleanup(stopCycle)
	var preparing atomic.Bool
	prepared := make(chan error, 1)
	c.cycleBarrier = func(ctx context.Context) {
		lane, _ := ctx.Value(importBuildLaneKey{}).(*importBuildLane)
		preparing.Store(true)
		finish, err := lane.begin(ctx)
		if err == nil {
			finish()
			_, err = lane.reenter(ctx, false)
		}
		prepared <- err
	}
	entered, release, builds := x.blockFirstBuild(t)
	c.followup.manual.Store(false)
	c.scheduleEnrichmentFollowup()
	followupYieldReceive(t, entered, "the follow-up's build")

	second := kindParityEdits()[1]
	applyKindParityEdit(t, x.f.worktree, second)
	go c.cycle(cycleCtx)
	require.Eventually(t, func() bool { return c.gate.Stats().BackgroundQueued > 0 }, 30*time.Second, time.Millisecond)
	release()
	require.Eventually(t, preparing.Load, 30*time.Second, time.Millisecond, "the save's cycle never got the lane")
	require.Never(t, func() bool { return builds.Load() > 1 }, 2*time.Second, 5*time.Millisecond,
		"the follow-up built in the lane its checkout's import had given up")
	otherImport()
	require.NoError(t, followupYieldReceive(t, prepared, "the import's preparation"))
	out := followupYieldReceive(t, x.cycles, "the save's cycle")
	require.NoError(t, out.Err)
	require.True(t, out.DirtyBuilt)
	c.waitEnrichmentFollowups()
	stats := c.EnrichmentFollowupStats()
	require.Zero(t, stats.HeadMoved+stats.TreeMoved+stats.Failed, "a build was finished for nothing: %+v", stats)
	require.Equal(t, 1, stats.Landed, "the debt after the save was not paid once: %+v", stats)
	require.Equal(t, 2, stats.Started, "the cycle's wakeup ran a follow-up more than the one that served it: %+v", stats)
	x.requireSettled(t, "after the import and the follow-up", x.first, second)
}

// A follow-up that gives way while it still reads what is owed reads nothing
// or half of it. That is not a debt that is paid, or a failure: it comes back.
func TestEnrichmentFollowupThatYieldsWhileReadingItsDebtComesBack(t *testing.T) {
	x := newFollowupYieldFixture(t)
	c := x.c
	cycleCtx, stopCycle := context.WithCancel(context.Background())
	t.Cleanup(stopCycle)
	c.followup.admitted = func(ctx context.Context) {
		go c.cycle(cycleCtx)
		followupYieldAwaitCancel(t, ctx)
	}
	second := kindParityEdits()[1]
	applyKindParityEdit(t, x.f.worktree, second)
	outcome := c.runEnrichmentFollowup(t.Context())
	require.Equal(t, followupCanceled, outcome)
	stats := c.EnrichmentFollowupStats()
	require.Zero(t, stats.NotNeeded+stats.Failed, "the interrupted read was counted as an answer: %+v", stats)
	c.followup.mu.Lock()
	again := c.followup.again
	c.followup.mu.Unlock()
	require.True(t, again, "a follow-up that gave way does not come back for its debt")
	out := followupYieldReceive(t, x.cycles, "the save's cycle")
	require.NoError(t, out.Err)
	c.followup.admitted = nil
	require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
	x.requireSettled(t, "after the save and its follow-up", x.first, second)
}

// A follow-up serves the wakeups that arrived before it was admitted, unless it
// is canceled: then the wakeup still stands.
func TestEnrichmentFollowupKeepsTheWakeupItDidNotServe(t *testing.T) {
	x := newFollowupYieldFixture(t)
	c := x.c
	pending := func() bool {
		c.followup.mu.Lock()
		defer c.followup.mu.Unlock()
		return c.followup.again
	}
	c.followup.mu.Lock()
	c.followup.again = true
	c.followup.mu.Unlock()
	// Foreground work of another checkout, which brings this one no cycle.
	var foreground sync.WaitGroup
	c.followup.admitted = func(ctx context.Context) {
		foreground.Go(func() {
			if release, err := c.gate.Acquire(context.Background(), ViewBuildInteractive); err == nil {
				release()
			}
		})
		followupYieldAwaitCancel(t, ctx)
	}
	require.Equal(t, followupCanceled, c.runEnrichmentFollowup(t.Context()))
	foreground.Wait()
	require.True(t, pending(), "the canceled follow-up lost the wakeup")
	c.followup.admitted = nil
	require.Equal(t, followupLanded, c.runEnrichmentFollowup(t.Context()))
	require.False(t, pending(), "the follow-up left the wakeup it served")
	x.requireSettled(t, "after the second follow-up", x.first)
}

// A save under a follow-up's build refuses the build, and the follow-up ends
// there: a second build at once would run the same passes only to lose to the
// save's own cycle. The debt stays recorded, and the next cycle has it paid,
// also when that cycle finds the save undone and builds nothing.
func TestEnrichmentFollowupIsNotRebuiltOverASave(t *testing.T) {
	for _, undone := range []bool{false, true} {
		t.Run(map[bool]string{false: "the save stays", true: "the save is undone"}[undone], func(t *testing.T) {
			x := newFollowupYieldFixture(t)
			c := x.c
			second := kindParityEdits()[1]
			var builds atomic.Int32
			hook := func() {
				if builds.Add(1) == 1 {
					applyKindParityEdit(t, x.f.worktree, second)
				}
			}
			x.onFollowupBuild.Store(&hook)
			before, owed := x.f.route(), semanticOwed(t, c)
			require.Equal(t, followupTreeMoved, c.runEnrichmentFollowup(t.Context()))
			require.EqualValues(t, 1, builds.Load(), "the follow-up was built again over the save")
			require.Equal(t, before, x.f.route())
			require.Equal(t, owed, semanticOwed(t, c), "the refused follow-up lost its debt")
			require.True(t, c.enrichmentDeferredByMotion())
			require.Len(t, c.retirementBacklog(), 1, "the refused build is owed a retirement")

			edits := []kindParityEdit{x.first, second}
			if undone {
				edits = edits[:1]
				for rel := range second.write {
					builderWriteFile(t, x.f.worktree, rel, kindParityTree()[rel])
				}
			}
			c.followup.manual.Store(false)
			c.cycle(t.Context())
			out := followupYieldReceive(t, x.cycles, "the next cycle")
			require.NoError(t, out.Err)
			require.Equal(t, !undone, out.DirtyBuilt)
			c.waitEnrichmentFollowups()
			require.Positive(t, c.EnrichmentFollowupStats().Landed, "nobody paid the debt")
			require.False(t, c.enrichmentDeferredByMotion(), "the paid debt left the deferral on")
			x.requireSettled(t, "after the next cycle's follow-up", edits...)
		})
	}
}

// A change to a file that indexing excludes refuses a follow-up's build as
// well, because git sees it, but the checkout's watcher does not report it and
// no cycle follows. The worker comes back once by itself. After a second
// refusal it leaves the debt to the next cycle: the quiet wait does not see
// these changes either, and would not keep it from building over and over.
func TestEnrichmentFollowupComesBackOnceAfterAMovedTree(t *testing.T) {
	save := func(t *testing.T, x *followupYieldFixture, n int32) kindParityEdit {
		t.Helper()
		edit := kindParityEdit{name: "save", write: map[string]string{
			"prod/sib_b.go": fmt.Sprintf("package prod\n\n// Other is a sibling whose body changes.\nfunc Other() int {\n\t_ = %d\n\treturn Limit\n}\n", 10+n)}}
		applyKindParityEdit(t, x.f.worktree, edit)
		return edit
	}
	for _, tc := range []struct {
		name                   string
		saves                  int32
		moved, landed, started int
	}{{"one save", 1, 1, 1, 2}, {"a save under every build", 100, 2, 0, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			x := newFollowupYieldFixture(t)
			c := x.c
			var builds atomic.Int32
			var last kindParityEdit
			hook := func() {
				if n := builds.Add(1); n <= tc.saves {
					last = save(t, x, n)
				}
			}
			x.onFollowupBuild.Store(&hook)
			c.followup.manual.Store(false)
			c.scheduleEnrichmentFollowup()
			c.waitEnrichmentFollowups()
			stats := c.EnrichmentFollowupStats()
			require.Equal(t, []int{tc.moved, tc.landed, tc.started}, []int{stats.TreeMoved, stats.Landed, stats.Started},
				"moved, landed, started: %+v", stats)
			if tc.landed == 0 {
				require.NotEmpty(t, semanticOwed(t, c), "the refused follow-ups lost their debt")
				// The next request has both attempts again.
				builds.Store(tc.saves - 1)
				c.scheduleEnrichmentFollowup()
				c.waitEnrichmentFollowups()
				stats = c.EnrichmentFollowupStats()
				require.Equal(t, []int{3, 1}, []int{stats.TreeMoved, stats.Landed}, "moved, landed: %+v", stats)
			}
			x.requireSettled(t, "after the last follow-up", x.first, last)
		})
	}
}
