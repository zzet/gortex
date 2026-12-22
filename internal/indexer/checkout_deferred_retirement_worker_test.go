//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A pending pass that committed work re-polls without pausing; one that
// committed nothing keeps the base pause.
func TestDeferredRetirementLoopRepollsAtOnceAfterProgress(t *testing.T) {
	basePause := 2 * testTimingSlack(100*time.Millisecond)
	var committed atomic.Int64
	calls := make(chan time.Time, 8)
	var n atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		DeferredRetirementLoop{
			Sweep: func(context.Context) (int, bool, error) {
				calls <- time.Now()
				switch call := n.Add(1); {
				case call <= 3:
					committed.Add(1) // a productive pending pass
					return 0, true, nil
				case call == 4:
					return 0, true, nil // pending, nothing committed
				default:
					return 0, false, nil
				}
			},
			Logger:    zap.NewNop(),
			BasePause: basePause, MaxBackoff: time.Second,
			Progress: committed.Load,
		}.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	var at [5]time.Time
	for i := range at {
		select {
		case at[i] = <-calls:
		case <-time.After(5 * time.Second):
			t.Fatalf("sweep call %d never came", i+1)
		}
	}
	// Twice the production budget for "at once": a goroutine hop, not a pause.
	for i := 1; i <= 3; i++ {
		require.Less(t, at[i].Sub(at[i-1]), testTimingSlack(100*time.Millisecond), "pass %d after progress waited", i+1)
	}
	require.GreaterOrEqual(t, at[4].Sub(at[3]), basePause, "a pass that committed nothing must keep the base pause")
}

// An idle worker wakes for new debt (deferRetire) and for a released
// reference instead of sleeping out its idle pause.
func TestDeferredRetirementWorkerWakesOnNewDebtAndReleases(t *testing.T) {
	calls := make(chan time.Time, 8)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		DeferredRetirementLoop{
			Sweep: func(context.Context) (int, bool, error) {
				calls <- time.Now()
				return 0, false, nil
			},
			Logger:    zap.NewNop(),
			BasePause: time.Second, MaxBackoff: time.Minute,
			IdlePause: time.Hour,
			Wake:      DeferredRetirementWake,
		}.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	await := func(what string) time.Time {
		t.Helper()
		select {
		case at := <-calls:
			return at
		case <-time.After(5 * time.Second):
			t.Fatalf("the idle worker did not wake for %s", what)
			return time.Time{}
		}
	}
	await("the first pass")
	// Let the worker reach its idle wait.
	time.Sleep(50 * time.Millisecond)
	c := &CheckoutCoordinator{checkoutID: "wake", backlog: map[int64]struct{}{}, logger: zap.NewNop()}
	owedAt := time.Now()
	c.deferRetire(42, "torn working-tree build")
	require.Less(t, await("new debt").Sub(owedAt), testTimingSlack(100*time.Millisecond))
	time.Sleep(50 * time.Millisecond)
	releasedAt := time.Now()
	noteRetirementReferencesReleased(41)
	require.Less(t, await("a released reference").Sub(releasedAt), testTimingSlack(100*time.Millisecond))
}

// OnDrain runs once a retirement burst drains after work was committed (a
// retired generation, slice progress, or externally owed drain work), never
// while work is pending or when nothing happened, on one-shot workers too, and
// again at each idle point while it reports more work.
func TestDeferredRetirementLoopOnDrainFiresOnRetireProgressOneShotAndContinuation(t *testing.T) {
	type pass struct {
		retired  int
		pending  bool
		progress bool
	}
	runOneShot := func(t *testing.T, passes []pass, hasPending func() bool) (drains int, pendingAtDrain []bool) {
		t.Helper()
		var committed atomic.Int64
		i := 0
		inFlight := false
		DeferredRetirementLoop{
			Sweep: func(context.Context) (int, bool, error) {
				p := passes[min(i, len(passes)-1)]
				i++
				if p.progress {
					committed.Add(1)
				}
				inFlight = p.pending
				return p.retired, p.pending, nil
			},
			Logger:          zap.NewNop(),
			BasePause:       time.Millisecond,
			Progress:        committed.Load,
			HasPendingDrain: hasPending,
			OnDrain: func(context.Context) bool {
				drains++
				pendingAtDrain = append(pendingAtDrain, inFlight)
				return false
			},
		}.Run(t.Context())
		return drains, pendingAtDrain
	}

	t.Run("after a multi-sweep burst", func(t *testing.T) {
		drains, pending := runOneShot(t, []pass{{retired: 1, pending: true, progress: true}, {retired: 2, pending: true, progress: true}, {}}, nil)
		require.Equal(t, 1, drains, "one drain per burst")
		require.Equal(t, []bool{false}, pending, "OnDrain must not run while work is pending")
	})
	t.Run("progress without a retired generation", func(t *testing.T) {
		drains, _ := runOneShot(t, []pass{{pending: true, progress: true}, {}}, nil)
		require.Equal(t, 1, drains)
	})
	t.Run("no work", func(t *testing.T) {
		drains, _ := runOneShot(t, []pass{{}}, nil)
		require.Zero(t, drains)
	})
	t.Run("externally owed drain", func(t *testing.T) {
		drains, _ := runOneShot(t, []pass{{}}, func() bool { return true })
		require.Equal(t, 1, drains)
	})

	t.Run("continues across idle ticks while more work remains", func(t *testing.T) {
		var drains atomic.Int32
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		sweeps := 0
		go func() {
			defer close(done)
			DeferredRetirementLoop{
				Sweep: func(context.Context) (int, bool, error) {
					sweeps++
					if sweeps == 1 {
						return 1, false, nil
					}
					return 0, false, nil
				},
				Logger:    zap.NewNop(),
				BasePause: time.Millisecond,
				IdlePause: time.Millisecond,
				OnDrain: func(context.Context) bool {
					return drains.Add(1) < 3
				},
			}.Run(ctx)
		}()
		require.Eventually(t, func() bool { return drains.Load() >= 3 }, 5*time.Second, time.Millisecond)
		time.Sleep(50 * time.Millisecond)
		cancel()
		<-done
		require.Equal(t, int32(3), drains.Load(), "OnDrain must stop once it reports no more work")
	})
}
