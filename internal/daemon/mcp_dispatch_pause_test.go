package daemon

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A handler that pauses gives its slot to the next call, and does no further
// work before it holds a slot of its own lane again.
func TestPausedDispatchFreesItsSlotAndQueuesForANewOne(t *testing.T) {
	slots := newMCPDispatchSlots(1)
	pool := mcpSchedulerFor(slots)
	ctx := scheduledContext(t, slots, MCPDispatchFast, "reader")
	paused, waitOver, resumed, finish := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := dispatchMCPWithContext(ctx, func() ([]byte, error) {
			resume := PauseMCPDispatch(ctx)
			close(paused)
			<-waitOver
			if err := resume(); err != nil {
				return nil, err
			}
			close(resumed)
			<-finish
			return []byte(`{"ok":true}`), nil
		})
		done <- err
	}()
	awaitMCPTestSignal(t, paused, "handler did not pause")
	other := takeScheduled(t, pool, MCPDispatchFast, "other")

	close(waitOver)
	awaitMCPDispatchQueueWaiters(t, slots, 1)
	select {
	case <-resumed:
		t.Fatal("the handler went on without a slot")
	default:
	}
	other.complete()
	awaitMCPTestSignal(t, resumed, "handler did not get a new slot")
	pool.owner.mu.Lock()
	if pool.active[MCPDispatchFast] != 1 {
		t.Errorf("active after resume = %v, want one fast call", pool.active)
	}
	pool.owner.mu.Unlock()
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(slots) != 0 {
		t.Fatalf("the paused call leaked %d slots", len(slots))
	}
}

// A handler that never resumes, and one whose resume is refused, leave no slot
// charged and no slot returned twice.
func TestPausedDispatchThatDoesNotResumeLeaksNoSlot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		resumes bool
	}{{"refuses its caller", false}, {"is refused a new slot", true}} {
		t.Run(tc.name, func(t *testing.T) {
			slots := newMCPDispatchSlots(1)
			pool := mcpSchedulerFor(slots)
			ctx := withMCPDispatchQueueWait(scheduledContext(t, slots, MCPDispatchFast, "reader"), 0)
			var other *mcpScheduledGrant
			_, err := dispatchMCPWithContext(ctx, func() ([]byte, error) {
				resume := PauseMCPDispatch(ctx)
				var err error
				if other, err = pool.acquire(ctx, MCPDispatchFast, "other"); err != nil {
					return nil, err
				}
				if tc.resumes {
					return nil, resume()
				}
				return nil, nil
			})
			if tc.resumes != errors.Is(err, errMCPDispatchSaturated) {
				t.Fatalf("resume error = %v", err)
			}
			if len(slots) != 1 {
				t.Fatalf("%d slots in use after the reply, want only the other call's", len(slots))
			}
			other.complete()
			if len(slots) != 0 {
				t.Fatalf("%d slots leaked", len(slots))
			}
		})
	}
}

// A cancelled caller stops waiting for its new slot.
func TestPausedDispatchStopsWaitingWhenItsCallerCancels(t *testing.T) {
	slots := newMCPDispatchSlots(1)
	pool := mcpSchedulerFor(slots)
	ctx, cancel := context.WithCancel(scheduledContext(t, slots, MCPDispatchFast, "reader"))
	defer cancel()
	resumed := make(chan error, 1)
	taken := make(chan *mcpScheduledGrant, 1)
	go func() {
		_, _ = dispatchMCPWithContext(ctx, func() ([]byte, error) {
			resume := PauseMCPDispatch(ctx)
			other, err := pool.acquire(context.Background(), MCPDispatchFast, "other")
			taken <- other
			if err == nil {
				err = resume()
			}
			resumed <- err
			return nil, err
		})
	}()
	other := <-taken
	awaitMCPDispatchQueueWaiters(t, slots, 1)
	cancel()
	select {
	case err := <-resumed:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("resume error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled call still waits for a slot")
	}
	other.complete()
	if len(slots) != 0 {
		t.Fatalf("%d slots leaked", len(slots))
	}
}

func TestPauseOutsideADispatchIsANoop(t *testing.T) {
	if err := PauseMCPDispatch(t.Context())(); err != nil {
		t.Fatal(err)
	}
}
