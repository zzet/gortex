//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// flipContention parks a background cycle inside the route prewarm of one
// slot, where it has published a generation and given the build lane back,
// and puts another checkout's builds in front of it: one holds the lane and
// one is queued. The queued build keeps the lane once it is granted, so
// anything the cycle still needs the lane for afterwards never happens.
//
// Both serve edits: other builds do not get the lane meanwhile (keepLaneFor).
type flipContention struct {
	gate        *ViewBuildGate
	releaseHeld func()
	resume      func()
	// nextGranted closes once the queued build holds the lane.
	nextGranted <-chan struct{}
	// workingTreeBuilt closes once the cycle has built its working-tree layer.
	workingTreeBuilt <-chan struct{}
	cycleDone        <-chan struct{}
}

// acquireForEdit takes the lane for the build of an edit in another checkout.
func acquireForEdit(ctx context.Context, gate *ViewBuildGate) (func(), error) {
	return gate.Acquire(gate.withAttempt(ctx, "checkout_mutation", "edited", nil), ViewBuildInteractive)
}

func contendForFlip(t *testing.T, c *CheckoutCoordinator, slot store_sqlite.RouteSlot) flipContention {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	entered, resume := make(chan struct{}), make(chan struct{})
	var enterOnce, resumeOnce sync.Once
	wantGenerations := 2
	if slot == store_sqlite.RouteSlotCommit {
		wantGenerations = 1
	}
	workingTreeBuilt := make(chan struct{})
	builtOnce := sync.OnceFunc(func() { close(workingTreeBuilt) })
	c.prewarm = func(ctx context.Context, generations []int64) {
		if len(generations) == 2 {
			builtOnce()
		}
		if len(generations) != wantGenerations {
			return
		}
		enterOnce.Do(func() { close(entered) })
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}
	cycleDone, nextGranted, nextDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	contention := flipContention{
		gate: c.gate, nextGranted: nextGranted, workingTreeBuilt: workingTreeBuilt, cycleDone: cycleDone,
		resume: func() { resumeOnce.Do(func() { close(resume) }) },
	}
	go func() { defer close(cycleDone); c.cycle(ctx) }()
	semanticMotionReceive(t, entered)

	held, err := acquireForEdit(ctx, c.gate)
	require.NoError(t, err, "the prewarm must not hold the build lane")
	contention.releaseHeld = held
	go func() {
		defer close(nextDone)
		release, err := acquireForEdit(ctx, c.gate)
		if err != nil {
			return
		}
		close(nextGranted)
		<-ctx.Done()
		release()
	}()
	t.Cleanup(func() {
		contention.resume()
		cancel()
		held()
		for _, done := range []<-chan struct{}{nextDone, cycleDone} {
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("a contender did not stop")
			}
		}
	})
	require.Eventually(t, func() bool { return c.gate.Stats().InteractiveQueued == 1 }, 10*time.Second, time.Millisecond)
	return contention
}

// queueFlip lets the prewarm return and waits until the cycle asks for the
// lane again, behind the build already queued for it.
func (f flipContention) queueFlip(t *testing.T) {
	t.Helper()
	f.resume()
	require.Eventually(t, func() bool {
		stats := f.gate.Stats()
		return stats.InteractiveQueued+stats.BackgroundQueued == 2
	}, 10*time.Second, time.Millisecond, "the flip never asked for the build lane")
}

// A background cycle that has published its working-tree layer owes the
// checkout one route flip. Queued as an ordinary background build, the flip
// waited out other checkouts' edits, and the cycle then queued a second time
// with nothing left to write, holding the checkout's cycle lock throughout: an
// edit of this checkout could not start until both waits were over.
func TestBackgroundDirtyFlipDoesNotWaitForQueuedBuilds(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	before := f.route()
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc FlippedHelper() {}\n")
	contention := contendForFlip(t, c, store_sqlite.RouteSlotDirty)
	require.Equal(t, before, f.route(), "the parked flip must not have moved the route")

	type admission struct {
		mutation *CheckoutMutation
		err      error
	}
	edit := make(chan admission, 1)
	incarnation := byteFixtureIncarnation(t, f)
	go func() {
		mutation, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
		edit <- admission{mutation, err}
	}()
	require.Eventually(t, func() bool {
		c.byteMu.Lock()
		defer c.byteMu.Unlock()
		return c.byteDemand == 1
	}, 10*time.Second, time.Millisecond, "the edit never asked for the checkout")

	contention.queueFlip(t)
	contention.releaseHeld()
	semanticMotionReceive(t, contention.nextGranted)
	after := f.route()
	require.NotEqual(t, before.DirtyGenerationID, after.DirtyGenerationID,
		"another checkout's queued build was granted before the published layer was routed")

	// The queued build keeps the lane from here on.
	semanticMotionReceive(t, contention.cycleDone)
	admitted := semanticMotionReceive(t, edit)
	require.NoError(t, admitted.err)
	admitted.mutation.Close()
	require.Equal(t, after.DirtyGenerationID, f.route().DirtyGenerationID)
}

// The commit slot's flip is the same publication step. What follows it in the
// cycle is ordinary background work on a grant that skipped the queue, so the
// cycle gives the lane up to the edit that was waiting before it samples Git
// for the working-tree layer. That holds however the cycle was promoted: a
// grant taken for a selection arms no yield of its own. The selection is still
// unanswered then, so its demand must promote the next cycle.
func TestBackgroundCommitFlipDoesNotWaitForQueuedBuilds(t *testing.T) {
	for _, tc := range []struct {
		name             string
		selected, repeat bool
	}{
		{name: "background"},
		{name: "selected before its first turn", selected: true},
		{name: "selected while the flip waits", repeat: true},
		{name: "selected throughout", selected: true, repeat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			gate := NewViewBuildGate()
			gate.Open()
			outcomes := make(chan CheckoutCycle, 1)
			c := f.coordinator(t, CheckoutCoordinatorConfig{
				Gate: gate, Debounce: time.Hour, debounceDemand: true,
				cycleDone: func(out CheckoutCycle) { outcomes <- out },
			})
			if tc.selected {
				c.prioritizeSelection("refresh_ticket")
			}
			contention := contendForFlip(t, c, store_sqlite.RouteSlotCommit)
			require.Empty(t, c.selectionRequests(), "the first turn did not take the selection's demand")
			sampled := c.sampler.SamplesTaken()
			if tc.repeat {
				c.prioritizeSelection("refresh_ticket")
			}

			contention.queueFlip(t)
			contention.releaseHeld()
			semanticMotionReceive(t, contention.nextGranted)
			route := f.route()
			require.Positive(t, route.CommitGenerationID,
				"another checkout's queued build was granted before the published commit layer was routed")
			semanticMotionReceive(t, contention.cycleDone)
			out := semanticMotionReceive(t, outcomes)
			require.NoError(t, out.Err)
			require.True(t, out.Rescheduled)
			require.Equal(t, laneYieldedToInteractive, out.YieldedTo)
			require.Zero(t, f.route().DirtyGenerationID)
			require.Equal(t, sampled, c.sampler.SamplesTaken(), "the cycle sampled Git before it gave the lane up")
			want := 0
			if tc.selected || tc.repeat {
				want = 1
			}
			require.Len(t, c.selectionRequests(), want, "demand left for the next cycle")
			require.Equal(t, want == 1, c.selectionGitDemand.Load(), "the next cycle's Git sample lost the selection's priority")
			if want == 1 {
				require.Equal(t, "refresh_ticket", <-c.selectionRequests(), "the next promotion is attributed to another source")
			}
		})
	}
}

// An edit that waits for this checkout is the exception. No queued build ranks
// above it, and giving way to builds of equal rank would route the commit layer
// of every new worktree before finishing any of them, so each edit would wait
// for all the others.
func TestBackgroundCommitFlipKeepsTheLaneForAWaitingEdit(t *testing.T) {
	for _, selected := range []bool{false, true} {
		t.Run(fmt.Sprintf("selected=%t", selected), func(t *testing.T) {
			f := newCoordinatorFixture(t)
			gate := NewViewBuildGate()
			gate.Open()
			c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, debounceDemand: true})
			lifecycle := &CheckoutLifecycle{}
			c.mutationWaiting = func() bool { return lifecycle.MutationRouteWaiting(f.checkoutID) }
			defer lifecycle.BeginMutationRouteWait(f.checkoutID)()
			if selected {
				c.PrioritizeSelection()
			}
			contention := contendForFlip(t, c, store_sqlite.RouteSlotCommit)
			contention.queueFlip(t)
			contention.releaseHeld()
			select {
			case <-contention.workingTreeBuilt:
			case <-contention.cycleDone:
				t.Fatal("the cycle gave the lane up while an edit waited for its working-tree layer")
			case <-time.After(10 * time.Second):
				t.Fatal("the working-tree layer was never built")
			}
		})
	}
}

// A commit flip may take a lane that is kept for another checkout's finished
// layer, but the working-tree build after it may not: that checkout's edits
// would wait for the whole build. The flip leaves unless an edit waits here.
func TestCommitFlipPastAKeptLaneBuildsNothingMore(t *testing.T) {
	for _, editWaiting := range []bool{false, true} {
		t.Run(fmt.Sprintf("edit waiting=%t", editWaiting), func(t *testing.T) {
			f := newCoordinatorFixture(t)
			gate := NewViewBuildGate()
			gate.Open()
			outcomes := make(chan CheckoutCycle, 1)
			c := f.coordinator(t, CheckoutCoordinatorConfig{
				Gate: gate, Debounce: time.Hour, debounceDemand: true,
				cycleDone: func(out CheckoutCycle) { outcomes <- out },
			})
			c.mutationWaiting = func() bool { return editWaiting }
			var built atomic.Bool
			c.dirtyBarrier = func() { built.Store(true) }
			var own *buildAttempt
			c.cycleBarrier = func(ctx context.Context) { own = attemptFrom(ctx) }
			another := gate.withAttempt(t.Context(), "poll", "another", nil)
			var held func()
			c.prewarm = func(_ context.Context, generations []int64) {
				if len(generations) != 1 {
					return
				}
				// A cycle whose import gave the lane back before does not keep it.
				gate.letLaneGo(own)
				release, err := acquireForEdit(t.Context(), gate)
				if err != nil {
					t.Errorf("the prewarm must not hold the build lane: %v", err)
					return
				}
				held = release
				gate.keepLaneFor(attemptFrom(another))
			}
			flipQueued := func(want int) {
				t.Helper()
				require.Eventually(t, func() bool { return gate.Stats().BackgroundQueued == want }, 10*time.Second, time.Millisecond)
			}
			done := make(chan struct{})
			go func() { defer close(done); c.cycle(t.Context()) }()
			flipQueued(1)
			type grant struct {
				release func()
				built   bool
				err     error
			}
			anotherFlip := make(chan grant, 1)
			go func() {
				release, err := gate.AcquireFlipForFamily(another, nil, nil, "")
				anotherFlip <- grant{release, built.Load(), err}
			}()
			flipQueued(2)
			held()
			got := semanticMotionReceive(t, anotherFlip)
			require.NoError(t, got.err)
			require.Positive(t, f.route().CommitGenerationID, "the commit flip had to wait for the kept lane")
			require.Equal(t, editWaiting, got.built, "working-tree layer built before the flip the lane was kept for")
			got.release()
			gate.letLaneGo(attemptFrom(another))
			semanticMotionReceive(t, done)
			out := semanticMotionReceive(t, outcomes)
			require.NoError(t, out.Err)
			require.Equal(t, !editWaiting, out.Rescheduled)
			if !editWaiting {
				require.Zero(t, f.route().DirtyGenerationID)
				c.cycle(t.Context())
				require.NoError(t, semanticMotionReceive(t, outcomes).Err)
			}
			require.Positive(t, f.route().DirtyGenerationID)
		})
	}
}

// A cycle granted through the starvation path completes one layer past waiting
// builds. On a new worktree that is the commit layer, so under steady demand
// the working-tree layer takes the next starved grant.
func TestStarvedCycleCompletesOneLayerPerGrant(t *testing.T) {
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.backgroundStarvation = 0
	gate.Open()
	outcomes := make(chan CheckoutCycle, 1)
	c := f.coordinator(t, CheckoutCoordinatorConfig{
		Gate: gate, Debounce: time.Hour, debounceDemand: true,
		cycleDone: func(out CheckoutCycle) { outcomes <- out },
	})
	starved := false
	c.cycleBarrier = func(context.Context) {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		starved = gate.activeStarved
	}
	queued := func(want int) {
		t.Helper()
		require.Eventually(t, func() bool {
			stats := gate.Stats()
			return stats.InteractiveQueued+stats.BackgroundQueued == want
		}, 10*time.Second, time.Millisecond)
	}
	starvedCycle := func() CheckoutCycle {
		t.Helper()
		held, err := acquireForEdit(t.Context(), gate)
		require.NoError(t, err)
		done, grants := make(chan struct{}), make(chan func(), 2)
		go func() { defer close(done); c.cycle(t.Context()) }()
		queued(1)
		for range 2 {
			go func() {
				if release, err := acquireForEdit(t.Context(), gate); err == nil {
					grants <- release
				}
			}()
		}
		queued(3)
		gate.mu.Lock()
		gate.interactiveBurst = maxInteractiveBuildBurst
		gate.mu.Unlock()
		held()
		// The first build runs while the cycle warms its published layer, and
		// the second still waits when the layer has been routed.
		release := semanticMotionReceive(t, grants)
		queued(2)
		release()
		semanticMotionReceive(t, grants)()
		semanticMotionReceive(t, done)
		require.True(t, starved, "the cycle was not granted through the starvation path")
		out := semanticMotionReceive(t, outcomes)
		require.NoError(t, out.Err)
		return out
	}

	out := starvedCycle()
	require.Equal(t, laneYieldedToInteractive, out.YieldedTo)
	route := f.route()
	require.Positive(t, route.CommitGenerationID)
	require.Zero(t, route.DirtyGenerationID)

	out = starvedCycle()
	require.Empty(t, out.YieldedTo)
	require.True(t, out.DirtyBuilt)
	require.Equal(t, route.CommitGenerationID, f.route().CommitGenerationID)
	require.Positive(t, f.route().DirtyGenerationID)
}

// Routing the commit layer ahead of queued builds is free, but the cycle then
// builds the working-tree layer on that same grant. While the lane is kept for
// the cycle, that belongs to the turn it had. Without that it is a turn of its
// own, or background work queued earlier would lose one to it.
func TestTurnOfABuildAfterACommitFlip(t *testing.T) {
	for _, keptForAnother := range []bool{false, true} {
		t.Run(fmt.Sprintf("kept for another=%t", keptForAnother), func(t *testing.T) {
			testBuildAfterCommitFlip(t, keptForAnother)
		})
	}
}

func testBuildAfterCommitFlip(t *testing.T, keptForAnother bool) {
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	outcomes := make(chan CheckoutCycle, 1)
	c := f.coordinator(t, CheckoutCoordinatorConfig{
		Gate: gate, Debounce: time.Hour, debounceDemand: true,
		cycleDone: func(out CheckoutCycle) { outcomes <- out },
	})
	want := maxInteractiveBuildBurst
	if keptForAnother {
		want = 0
		gate.keepLaneFor(attemptFrom(gate.withAttempt(t.Context(), "poll", "another", nil)))
		c.prioritizeSelection("refresh_ticket") // gets the kept lane
	}
	burst := func() int {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.interactiveBurst
	}
	var atDirtyFlip int
	c.prewarm = func(_ context.Context, generations []int64) {
		if len(generations) == 1 {
			// The cycle's own first turn is already counted.
			gate.mu.Lock()
			gate.interactiveBurst = maxInteractiveBuildBurst
			gate.mu.Unlock()
			return
		}
		atDirtyFlip = burst()
	}
	c.cycle(t.Context())
	out := semanticMotionReceive(t, outcomes)
	require.NoError(t, out.Err)
	require.Positive(t, f.route().DirtyGenerationID)
	require.Equal(t, want, atDirtyFlip, "turns counted for the working-tree build on the commit flip's grant")
}
