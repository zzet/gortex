package indexer

import (
	"testing"
	"time"

	"github.com/zzet/gortex/internal/config"
	"go.uber.org/zap"
)

func newMutationRetryTestWatcher(t testing.TB) *Watcher {
	t.Helper()
	w, err := NewWatcher(nil, config.WatchConfig{
		DebounceMs:         1,
		StormThreshold:     -1,
		StormQuietPeriodMs: 1,
	}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	w.degradedNoFsnotify = true
	t.Cleanup(func() {
		if !w.mutationAdmissionStopped() {
			if err := w.Stop(); err != nil {
				t.Errorf("Stop: %v", err)
			}
		}
	})
	return w
}

func awaitMutationRetryResult(t *testing.T, ticket *MutationTicket) MutationResult {
	t.Helper()
	select {
	case result := <-ticket.Done:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mutation result")
		return MutationResult{}
	}
}

func installBlockedMutationAdmission(w *Watcher) chan struct{} {
	slots := make(chan struct{}, 1)
	w.mutationSlotsOnce.Do(func() {
		w.mutationSlotsCh = slots
	})
	slots <- struct{}{}
	return slots
}
