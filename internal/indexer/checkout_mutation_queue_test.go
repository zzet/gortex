//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"testing"
)

func TestMutationQueueYieldGrantBoundary(t *testing.T) {
	for _, arriveBeforeFinish := range []bool{true, false} {
		name := "after_queue_finish"
		if arriveBeforeFinish {
			name = "after_grant_before_finish"
		}
		t.Run(name, func(t *testing.T) {
			gate := NewViewBuildGate()
			gate.Open()
			c := &CheckoutCoordinator{}
			queued, finish := c.mutationYieldableQueue(t.Context(), ViewBuildBackground)
			release, err := gate.Acquire(queued, ViewBuildBackground)
			if err != nil {
				t.Fatal(err)
			}
			if arriveBeforeFinish && !c.admitSourceMutation() {
				t.Fatal("source admission refused")
			}
			yielded := finish()
			if yielded != arriveBeforeFinish {
				t.Fatalf("yielded=%t want=%t", yielded, arriveBeforeFinish)
			}
			if !arriveBeforeFinish && !c.admitSourceMutation() {
				t.Fatal("source admission refused")
			}
			if t.Context().Err() != nil {
				t.Fatal("queue cancellation escaped into build context")
			}
			release()
			c.releaseSourceMutation()
			next, err := gate.Acquire(t.Context(), ViewBuildInteractive)
			if err != nil {
				t.Fatal(err)
			}
			next()
			stats := gate.Stats()
			if stats.Active || stats.BackgroundQueued != 0 || stats.InteractiveQueued != 0 {
				t.Fatalf("permit or waiter leaked: %+v", stats)
			}
		})
	}
}

func TestMutationQueueYieldIsCheckoutLocalAndBackgroundOnly(t *testing.T) {
	c, other := &CheckoutCoordinator{}, &CheckoutCoordinator{}
	queued, finish := c.mutationYieldableQueue(t.Context(), ViewBuildBackground)
	if !other.admitSourceMutation() {
		t.Fatal("other source admission refused")
	}
	if queued.Err() != nil {
		t.Fatal("another checkout canceled this build")
	}
	other.releaseSourceMutation()
	if finish() {
		t.Fatal("another checkout caused yield")
	}
	// Source mutation demand must not cancel a refresh ticket's foreground work.
	if !c.admitSourceMutation() {
		t.Fatal("source admission refused")
	}
	defer c.releaseSourceMutation()
	interactive, done := c.mutationYieldableQueue(context.Background(), ViewBuildInteractive)
	if interactive.Err() != nil || done() {
		t.Fatal("interactive build yielded to source demand")
	}
}
