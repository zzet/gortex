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

	demand <- struct{}{}
	interactive := queueBuild(t, g, ViewBuildInteractive)
	require.True(t, yieldFired(yield))
	g.mu.Lock()
	g.promoteDemandedLocked()
	g.mu.Unlock()
	require.Equal(t, 2, g.Stats().InteractiveQueued)
	active()
	release := semanticMotionReceive(t, flip.granted)
	interactive.waits(t)
	require.Zero(t, flipsQueued(g))
	release()
	semanticMotionReceive(t, interactive.granted)()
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
