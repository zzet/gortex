package indexer

import (
	"context"
	"testing"
	"time"
)

// pacedLifecycle is a lifecycle over one failed generation whose foreground
// activity and log size the test sets, counting the slices it starts.
func pacedLifecycle(t *testing.T) (*CheckoutLifecycle, *int, *string, *time.Time, *int64) {
	store, _, started := failedRetirementFixture(t)
	lifecycle := newGenerationRetirementLifecycle(store, started)
	lifecycle.interactiveDemand = func() bool { return false }
	busy, last, wal := new(string), new(time.Time), new(int64)
	lifecycle.foregroundWork = func() (string, time.Time) { return *busy, *last }
	lifecycle.walBytes = func() int64 { return *wal }
	slices := new(int)
	lifecycle.retireOwedSlice = func(context.Context, int64) error {
		*slices++
		return nil
	}
	return lifecycle, slices, busy, last, wal
}
