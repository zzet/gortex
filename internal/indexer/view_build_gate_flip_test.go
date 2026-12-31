//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// queuedBuild is one Acquire waiting in the gate. grant returns its release.
type queuedBuild struct {
	granted chan func()
	failed  chan error
	cancel  context.CancelFunc
}

// queueOnGate starts acquire and returns once the gate has queued it.
func queueOnGate(t *testing.T, g *ViewBuildGate, acquire func(context.Context) (func(), error)) queuedBuild {
	t.Helper()
	queued := func() int { stats := g.Stats(); return stats.InteractiveQueued + stats.BackgroundQueued }
	before := queued()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	build := queuedBuild{granted: make(chan func(), 1), failed: make(chan error, 1), cancel: cancel}
	go func() {
		release, err := acquire(ctx)
		if err != nil {
			build.failed <- err
			return
		}
		build.granted <- release
	}()
	require.Eventually(t, func() bool { return queued() == before+1 }, 10*time.Second, time.Millisecond)
	return build
}

func queueBuild(t *testing.T, g *ViewBuildGate, priority ViewBuildPriority) queuedBuild {
	t.Helper()
	return queueOnGate(t, g, func(ctx context.Context) (func(), error) { return g.Acquire(ctx, priority) })
}

func queueFlipFor(t *testing.T, g *ViewBuildGate, demand <-chan struct{}, family string) queuedBuild {
	t.Helper()
	return queueOnGate(t, g, func(ctx context.Context) (func(), error) {
		return g.AcquireFlipForFamily(ctx, demand, nil, family)
	})
}

func (b queuedBuild) waits(t *testing.T) {
	t.Helper()
	require.Empty(t, b.granted, "granted out of turn")
}

func flipsQueued(g *ViewBuildGate) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.flipsQueued
}

// Flips are granted before every queued build and in arrival order, and they
// leave the turn-taking between interactive and background builds as it was.
func TestViewBuildGateGrantsFlipsBeforeQueuedBuilds(t *testing.T) {
	g := openTestViewBuildGate()
	active, err := g.Acquire(t.Context(), ViewBuildInteractive)
	require.NoError(t, err)
	background := queueBuild(t, g, ViewBuildBackground)
	interactive := queueBuild(t, g, ViewBuildInteractive)
	first := queueFlipFor(t, g, nil, "")
	second := queueFlipFor(t, g, nil, "")
	g.mu.Lock()
	g.interactiveBurst = maxInteractiveBuildBurst - 1
	g.mu.Unlock()

	active()
	release := semanticMotionReceive(t, first.granted)
	second.waits(t)
	interactive.waits(t)
	background.waits(t)
	release()
	release = semanticMotionReceive(t, second.granted)
	interactive.waits(t)
	background.waits(t)
	g.mu.Lock()
	burst := g.interactiveBurst
	g.mu.Unlock()
	require.Equal(t, maxInteractiveBuildBurst-1, burst, "a flip must not count as either kind of turn")
	require.Zero(t, flipsQueued(g))
	release()
	release = semanticMotionReceive(t, interactive.granted)
	background.waits(t)
	release()
	semanticMotionReceive(t, background.granted)()
}

// Discarding another checkout's build to route a finished one would cost more
// than the flip's wait. Demand for the flip's own checkout still preempts, as
// it does for any other background waiter, and the promoted flip stays first.
func TestViewBuildGateFlipPreemptsOnlyOnDemand(t *testing.T) {
	g := openTestViewBuildGate()
	active, err := g.Acquire(t.Context(), ViewBuildBackground)
	require.NoError(t, err)
	yield, withdraw := g.NoteYieldable(0)
	defer withdraw()
	demand := make(chan struct{}, 1)
	flip := queueFlipFor(t, g, demand, "")
	require.False(t, yieldFired(yield), "a waiting flip asked a build to yield")

	// The gate samples demand whenever its queues change. A background arrival
	// asks for no yield itself, so only the promoted flip can have.
	demand <- struct{}{}
	background := queueBuild(t, g, ViewBuildBackground)
	require.Equal(t, 1, g.Stats().InteractiveQueued)
	require.True(t, yieldFired(yield), "the promoted flip did not ask the build to yield")
	interactive := queueBuild(t, g, ViewBuildInteractive)
	active()
	release := semanticMotionReceive(t, flip.granted)
	interactive.waits(t)
	require.Zero(t, flipsQueued(g))
	release()
	semanticMotionReceive(t, interactive.granted)()
	semanticMotionReceive(t, background.granted)()
}

// The lane that is kept for a cycle with a finished layer still takes another
// checkout's flip, which is no whole build: that checkout's edits wait behind it.
func TestViewBuildGateKeptLaneTakesAnotherFlip(t *testing.T) {
	g := openTestViewBuildGate()
	finished := g.withAttempt(t.Context(), "poll", "finished", nil)
	release, err := g.Acquire(finished, ViewBuildBackground)
	require.NoError(t, err)
	g.keepLaneFor(attemptFrom(finished))
	other := queueBuild(t, g, ViewBuildBackground)
	flip := queueFlipFor(t, g, nil, "")
	release()
	release = semanticMotionReceive(t, flip.granted)
	release()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release, err = g.AcquireFlipForFamily(ctx, nil, nil, "")
	require.NoError(t, err, "a flip waited for a lane that is only kept")
	release()
	other.waits(t)
	g.letLaneGo(attemptFrom(finished))
	semanticMotionReceive(t, other.granted)()
}

// Between its two layers a checkout gives the lane back for a moment. Rebuilds of
// edits already on disk took it then, while the build another edit waited for was
// refused, so the last of several cold checkouts waited out most of the rebuilds.
func TestViewBuildGateKeptLaneServesWaitingEditsFirst(t *testing.T) {
	for _, tc := range []struct {
		name        string
		keptAwaited bool
		ticketWaits bool
	}{
		{name: "no edit waits for the finished layer"},
		{name: "an edit waits for the finished layer", keptAwaited: true, ticketWaits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := openTestViewBuildGate()
			build := func(kind, name string, awaited bool) context.Context {
				ctx := g.withAttempt(t.Context(), kind, name, nil)
				attemptFrom(ctx).editWaiting = func() bool { return awaited }
				return ctx
			}
			queue := func(ctx context.Context) queuedBuild {
				return queueOnGate(t, g, func(wait context.Context) (func(), error) {
					return g.Acquire(context.WithValue(wait, buildAttemptKey{}, attemptFrom(ctx)), ViewBuildInteractive)
				})
			}
			finished := build("selection", "finished", tc.keptAwaited)
			release, err := g.Acquire(finished, ViewBuildInteractive)
			require.NoError(t, err)
			g.keepLaneFor(attemptFrom(finished))
			selected := queue(build("selection", "selected", false))
			awaited := queue(build("selection", "awaited", true))
			ticket := queue(build("refresh_ticket", "acknowledged", false))

			release()
			release = semanticMotionReceive(t, awaited.granted)
			ticket.waits(t)
			release()
			if !tc.ticketWaits {
				semanticMotionReceive(t, ticket.granted)()
			}
			g.mu.Lock()
			idle := !g.active
			g.mu.Unlock()
			require.True(t, idle)
			ticket.waits(t)
			selected.waits(t)
			g.letLaneGo(attemptFrom(finished))
			semanticMotionReceive(t, selected.granted)()
			if tc.ticketWaits {
				semanticMotionReceive(t, ticket.granted)()
			}
		})
	}
}

// A cycle that builds under its flip's grant has taken a build turn after all,
// so the next background turn goes to retirement and interactive builds get
// their full burst back.
func TestViewBuildGateCountsABuildUnderAFlipGrant(t *testing.T) {
	g := openTestViewBuildGate()
	turns := func() (burst int, retirement bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.interactiveBurst, g.lastBackgroundRetirement
	}
	setTurns := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.interactiveBurst, g.lastBackgroundRetirement = maxInteractiveBuildBurst, true
	}
	requireTurns := func(wantBurst int, wantRetirement bool, message string) {
		t.Helper()
		burst, retirement := turns()
		require.Equal(t, wantBurst, burst, message)
		require.Equal(t, wantRetirement, retirement, message)
	}
	for _, queued := range []bool{false, true} {
		var release func()
		if queued {
			active, err := g.Acquire(t.Context(), ViewBuildBackground)
			require.NoError(t, err)
			flip := queueFlipFor(t, g, nil, "")
			setTurns()
			active()
			release = semanticMotionReceive(t, flip.granted)
		} else {
			setTurns()
			var err error
			release, err = g.AcquireFlipForFamily(t.Context(), nil, nil, "")
			require.NoError(t, err)
		}
		requireTurns(maxInteractiveBuildBurst, true, "the flip alone counted as a turn")
		g.noteFlipBuild()
		requireTurns(0, false, "the build under the flip's grant was not counted")
		setTurns()
		g.noteFlipBuild()
		requireTurns(maxInteractiveBuildBurst, true, "one grant counted as two turns")
		release()
	}

	release, err := g.Acquire(t.Context(), ViewBuildBackground)
	require.NoError(t, err)
	setTurns()
	g.noteFlipBuild()
	requireTurns(maxInteractiveBuildBurst, true, "an ordinary grant was counted again")
	release()
}

func TestViewBuildGateRefusesRepairForKeptLaneOrQueuedFlip(t *testing.T) {
	g := openTestViewBuildGate()
	refused := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, err := g.acquireRepair(ctx, "")
		require.ErrorIs(t, err, errRepairNotAllowed)
	}

	kept := &buildAttempt{}
	g.keepLaneFor(kept)
	refused()
	g.letLaneGo(kept)

	release, err := g.Acquire(t.Context(), ViewBuildBackground)
	require.NoError(t, err)
	flip := queueFlipFor(t, g, nil, "")
	refused()
	require.Equal(t, 1, flipsQueued(g))
	release()
	semanticMotionReceive(t, flip.granted)()

	release, err = g.acquireRepair(t.Context(), "")
	require.NoError(t, err)
	release()
}

// A flip that is cancelled or loses its family's admission leaves the queue
// without a stale claim on the next grant.
func TestViewBuildGateDropsAbandonedFlips(t *testing.T) {
	g := NewViewBuildGate()
	require.True(t, g.MarkFamilyReady("ready", g.FamilyReadinessEpoch("ready")))
	require.True(t, g.MarkFamilyReady("revoked", g.FamilyReadinessEpoch("revoked")))
	active, err := g.AcquireForFamily(t.Context(), ViewBuildInteractive, "ready")
	require.NoError(t, err)
	cancelled := queueFlipFor(t, g, nil, "ready")
	revoked := queueFlipFor(t, g, nil, "revoked")
	build := queueOnGate(t, g, func(ctx context.Context) (func(), error) {
		return g.AcquireForFamily(ctx, ViewBuildBackground, "ready")
	})
	require.Equal(t, 2, flipsQueued(g))

	cancelled.cancel()
	require.ErrorIs(t, semanticMotionReceive(t, cancelled.failed), context.Canceled)
	g.ResetFamilyReadiness("revoked")
	require.ErrorIs(t, semanticMotionReceive(t, revoked.failed), ErrFamilyNotAdmitted)
	require.Zero(t, flipsQueued(g))
	active()
	semanticMotionReceive(t, build.granted)()

	_, err = g.AcquireFlipForFamily(t.Context(), nil, nil, "revoked")
	require.ErrorIs(t, err, ErrFamilyNotAdmitted)
}
