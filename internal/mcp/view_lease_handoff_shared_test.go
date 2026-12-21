package mcp

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// handoffCounter reads one series of the process-wide view registry.
func handoffCounter(t *testing.T, series, consumer, outcome string) int64 {
	t.Helper()
	key := series + "{consumer=" + consumer + "}"
	if outcome != "" {
		key = fmt.Sprintf("%s{consumer=%s,outcome=%s}", series, consumer, outcome)
	}
	snapshot := viewmetrics.Read()
	if series == viewmetrics.HandoffsOutstanding {
		return snapshot.Gauges[key]
	}
	return snapshot.Counters[key]
}

func assertOutstandingHandoffs(t *testing.T, consumer string, want int64) {
	t.Helper()
	if got := handoffCounter(t, viewmetrics.HandoffsOutstanding, consumer, ""); got != want {
		t.Fatalf("outstanding %s handoffs = %d, want %d", consumer, got, want)
	}
}

func waitOutstandingHandoffs(t *testing.T, consumer string, want int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if handoffCounter(t, viewmetrics.HandoffsOutstanding, consumer, "") == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("outstanding %s handoffs = %d, want %d",
		consumer, handoffCounter(t, viewmetrics.HandoffsOutstanding, consumer, ""), want)
}

// dropRoute removes the route so retirement is deciding on the lease alone:
// a generation a live route still names is refused for that reason instead.
func (v *viewStack) dropRoute(t *testing.T) {
	t.Helper()
	if err := v.store.Catalog().DeleteCheckoutRoute(context.Background(), viewTestWorktree); err != nil {
		t.Fatalf("DeleteCheckoutRoute: %v", err)
	}
}

func (v *viewStack) retireDirty(t *testing.T) error {
	t.Helper()
	return v.store.RetirePayloadGeneration(context.Background(), v.dirty, v.leases.InUse)
}

// waitDrainBounded asks the lease manager to drain the stack's generations
// with a short budget, the way a retirement sweep does.
func (v *viewStack) waitDrainBounded(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	return v.leases.WaitDrain(ctx, v.commit, v.dirty)
}
