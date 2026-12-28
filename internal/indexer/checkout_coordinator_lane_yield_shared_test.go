package indexer

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
)

func awaitLaneYieldOutcome(t *testing.T, outcomes <-chan CheckoutCycle) CheckoutCycle {
	t.Helper()
	select {
	case out := <-outcomes:
		return out
	case <-time.After(3 * time.Second):
		t.Fatal("background cycle reported no outcome")
		return CheckoutCycle{}
	}
}

// startLaneYieldCycle runs one background coordinator cycle through the real
// admission path. The cycle's work is the barrier: it stands in for a long
// background build (a commit-layer build, a working-tree build of another
// checkout's filesystem edit) and ends when its context does.
func startLaneYieldCycle(t *testing.T, gate *ViewBuildGate, laneYields int, work func(ctx context.Context)) (*CheckoutCoordinator, <-chan CheckoutCycle, context.CancelFunc) {
	t.Helper()
	lifetime, cancel := context.WithCancel(t.Context())
	outcomes := make(chan CheckoutCycle, 1)
	c := &CheckoutCoordinator{
		checkoutID:     "background",
		gate:           gate,
		logger:         zap.NewNop(),
		signal:         make(chan struct{}, 1),
		done:           make(chan struct{}),
		lifetime:       lifetime,
		cyclePreflight: func(context.Context) (CheckoutCycle, bool) { return CheckoutCycle{}, false },
		cycleBarrier:   work,
		cycleDone:      func(out CheckoutCycle) { outcomes <- out },
		laneYields:     laneYields,
	}
	// The work is that of uncommitted files: no commit layer is missing.
	c.commitLayerCurrent.Store(true)
	go func() {
		defer close(c.done)
		c.cycle(lifetime)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-c.done:
		case <-time.After(3 * time.Second):
			t.Error("background cycle did not stop")
		}
	})
	return c, outcomes, cancel
}
