//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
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

func TestDeferredRetirementLoopPendingReclaimCadenceAndErrorBackoff(t *testing.T) {
	t.Run("rate-limited pending cadence while pending stays true", func(t *testing.T) {
		interval := testTimingSlack(25 * time.Millisecond)
		var committed atomic.Int64
		var sweeps atomic.Int32
		var pendingAdmits atomic.Int32
		var drains atomic.Int32
		var drainNow atomic.Bool
		admitTimes := make(chan time.Time, 8)
		done := make(chan struct{})
		go func() {
			defer close(done)
			DeferredRetirementLoop{
				Sweep: func(context.Context) (int, bool, error) {
					n := sweeps.Add(1)
					if drainNow.Load() {
						return 0, false, nil
					}
					committed.Add(1)
					if n%3 == 0 {
						return 1, true, nil
					}
					return 0, true, nil
				},
				Logger:                 zap.NewNop(),
				BasePause:              time.Millisecond,
				MaxBackoff:             10 * time.Millisecond,
				Progress:               committed.Load,
				PendingReclaimInterval: interval,
				OnPendingReclaim: func(context.Context) bool {
					if pendingAdmits.Add(1) <= 3 {
						admitTimes <- time.Now()
					}
					return true
				},
				OnDrain: func(context.Context) bool {
					drains.Add(1)
					return false
				},
			}.Run(t.Context())
		}()
		var at [3]time.Time
		for i := range at {
			select {
			case at[i] = <-admitTimes:
			case <-time.After(5 * time.Second):
				t.Fatalf("pending reclaim admission %d never fired", i+1)
			}
		}
		require.Zero(t, drains.Load(), "OnDrain must stay at 0 while pending stays true")
		require.Greater(t, sweeps.Load(), int32(3), "many productive bursts must run between rate-limited admissions")
		for i := 1; i < len(at); i++ {
			require.GreaterOrEqual(t, at[i].Sub(at[i-1]), interval, "pending reclaim admission %d violated cooldown", i+1)
		}
		drainNow.Store(true)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("one-shot loop did not finish after queue drained")
		}
		require.Equal(t, int32(1), drains.Load(), "OnDrain must still run once pending becomes false")
	})

	t.Run("three-step drain preservation", func(t *testing.T) {
		step := 0
		pendingCalls := 0
		drainCalls := 0
		DeferredRetirementLoop{
			Sweep: func(context.Context) (int, bool, error) {
				step++
				switch step {
				case 1:
					return 1, true, nil // productive pending burst
				case 2:
					return 0, true, nil // pending no-op after terminal pending reclaim
				default:
					return 0, false, nil // queue empties
				}
			},
			Logger:    zap.NewNop(),
			BasePause: time.Millisecond,
			OnPendingReclaim: func(context.Context) bool {
				pendingCalls++
				return false
			},
			OnDrain: func(context.Context) bool {
				drainCalls++
				return false
			},
		}.Run(t.Context())
		require.Equal(t, 1, pendingCalls, "terminal OnPendingReclaim must not re-probe on subsequent no-op pending sweep")
		require.Equal(t, 1, drainCalls, "workSinceDrain must still trigger OnDrain once the queue empties")
	})

	t.Run("boot pass owed work before sweep progress", func(t *testing.T) {
		var bootOwed atomic.Bool
		bootOwed.Store(true)
		step := 0
		pendingCalls := 0
		drainCalls := 0
		DeferredRetirementLoop{
			Sweep: func(context.Context) (int, bool, error) {
				step++
				if step <= 2 {
					return 0, true, nil // pending without sweep progress
				}
				return 0, false, nil
			},
			Logger:          zap.NewNop(),
			BasePause:       time.Millisecond,
			HasPendingDrain: bootOwed.Load,
			OnPendingReclaim: func(context.Context) bool {
				pendingCalls++
				bootOwed.Store(false)
				return false
			},
			OnDrain: func(context.Context) bool {
				drainCalls++
				return false
			},
		}.Run(t.Context())
		require.Equal(t, 1, pendingCalls, "externally owed boot work must trigger OnPendingReclaim before any sweep progress")
		require.Zero(t, drainCalls, "cleared boot work with no sweep commits must not re-run OnDrain")
	})

	t.Run("HasPendingReclaim suppresses pending probes while HasPendingDrain keeps OnDrain", func(t *testing.T) {
		step := 0
		pendingCalls := 0
		drainCalls := 0
		DeferredRetirementLoop{
			Sweep: func(context.Context) (int, bool, error) {
				step++
				if step <= 3 {
					return 0, true, nil // pending backlog with only drain-only work (e.g. Windows truncation) owed
				}
				return 0, false, nil
			},
			Logger:            zap.NewNop(),
			BasePause:         time.Millisecond,
			HasPendingDrain:   func() bool { return true },
			HasPendingReclaim: func() bool { return false },
			OnPendingReclaim: func(context.Context) bool {
				pendingCalls++
				return false
			},
			OnDrain: func(context.Context) bool {
				drainCalls++
				return false
			},
		}.Run(t.Context())
		require.Zero(t, pendingCalls, "HasPendingReclaim=false must suppress pending probes even when HasPendingDrain=true")
		require.Equal(t, 1, drainCalls, "HasPendingDrain=true must still run OnDrain once the queue empties")
	})

	t.Run("error backoff never invokes OnPendingReclaim and preserves owed work", func(t *testing.T) {
		step := 0
		pendingCalls := 0
		drainCalls := 0
		var pendingDuringError bool
		DeferredRetirementLoop{
			Sweep: func(context.Context) (int, bool, error) {
				step++
				switch step {
				case 1:
					return 1, true, errors.New("transient error after partial commit")
				case 2:
					return 0, true, errors.New("still failing")
				case 3:
					return 0, true, nil // first successful pending sweep
				default:
					return 0, false, nil
				}
			},
			Logger:     zap.NewNop(),
			BasePause:  time.Millisecond,
			MaxBackoff: 5 * time.Millisecond,
			OnPendingReclaim: func(context.Context) bool {
				if step <= 2 {
					pendingDuringError = true
				}
				pendingCalls++
				return false
			},
			OnDrain: func(context.Context) bool {
				drainCalls++
				return false
			},
		}.Run(t.Context())
		require.False(t, pendingDuringError, "error sweeps must never invoke OnPendingReclaim")
		require.Equal(t, 1, pendingCalls, "owed work must survive error backoff to the next successful pending sweep")
		require.Equal(t, 1, drainCalls, "workSinceDrain must survive error backoff to OnDrain")
	})
}

func BenchmarkDeferredRetirementLoopPendingNoOpBelowInterval(b *testing.B) {
	var committed atomic.Int64
	var admits atomic.Int64
	i := 0
	b.ReportAllocs()
	DeferredRetirementLoop{
		Sweep: func(context.Context) (int, bool, error) {
			if i == 0 {
				i++
				committed.Add(1)
				return 1, true, nil
			}
			if i == 1 {
				b.ResetTimer()
			}
			if i <= b.N {
				i++
				committed.Add(1)
				return 0, true, nil
			}
			b.StopTimer()
			return 0, false, nil
		},
		Logger:                 zap.NewNop(),
		BasePause:              time.Second,
		Progress:               committed.Load,
		PendingReclaimInterval: time.Hour,
		OnPendingReclaim: func(context.Context) bool {
			admits.Add(1)
			return true
		},
	}.Run(b.Context())
	if got := admits.Load(); got != 1 {
		b.Fatalf("pending reclaim admissions = %d, want 1", got)
	}
}
