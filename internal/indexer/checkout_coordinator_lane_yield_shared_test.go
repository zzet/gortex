package indexer

import (
	"testing"
	"time"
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
