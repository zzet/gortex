package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// parkedLifecycle is idleLifecycle with the checkout's coordinator parked
// through the park primitive itself.
func parkedLifecycle(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator) *CheckoutLifecycle {
	t.Helper()
	l := idleLifecycle(t, f, c, time.Hour)
	if !l.parkCoordinator(context.Background(), f.checkoutID, c, viewmetrics.ParkReasonIdle) {
		t.Fatal("the park was refused")
	}
	if !l.checkoutParked(f.checkoutID) {
		t.Fatal("the checkout is not parked after a committed park")
	}
	return l
}
