//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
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

// A save's own cycle has no refresh ticket when an editor wrote the file: it
// takes the cycle lock and queues for the build lane in the background. The
// follow-up holding that lane cannot install its result past the lock, so it
// gives way at once, and the worker pays the debt of both edits after the
// save is published.
func TestEnrichmentFollowupYieldsToItsCheckoutsQueuedCycle(t *testing.T) {
	x := newFollowupYieldFixture(t)
	c := x.c
	entered, release := make(chan struct{}), make(chan struct{})
	var builds atomic.Int32
	hook := func() {
		if builds.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	x.onFollowupBuild.Store(&hook)
	c.followup.manual.Store(false)
	c.scheduleEnrichmentFollowup()
	followupYieldReceive(t, entered, "the follow-up's build")

	second := kindParityEdits()[1]
	applyKindParityEdit(t, x.f.worktree, second)
	go c.cycle(context.Background())
	require.Eventually(t, func() bool { return c.gate.Stats().BackgroundQueued > 0 }, 30*time.Second, time.Millisecond,
		"the save's cycle never queued for the lane")
	close(release)

	out := followupYieldReceive(t, x.cycles, "the save's cycle")
	require.NoError(t, out.Err)
	require.True(t, out.DirtyBuilt)
	c.waitEnrichmentFollowups()
	stats := c.EnrichmentFollowupStats()
	require.Equal(t, 1, stats.Canceled, "the follow-up did not give way: %+v", stats)
	require.Zero(t, stats.HeadMoved+stats.TreeMoved+stats.Failed, "a build was finished for nothing: %+v", stats)
	require.Positive(t, stats.Landed, "nobody paid the debt after the save: %+v", stats)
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

// A save under a follow-up's build refuses the build, and the follow-up ends
// there: a second build would run the same passes only to lose to the save's
// own cycle. The debt stays recorded, and the next cycle has it paid, also
// when that cycle finds the save undone and builds nothing.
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
