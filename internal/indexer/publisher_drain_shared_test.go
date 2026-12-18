package indexer

import (
	"context"
	"testing"
	"time"
)

// finishRepositoryCleanup drives the same pair the two production retry drivers
// pair — the cleanup runtime loop (repository_cleanup.go:339-341) and public
// Untrack (applyUntrack, checkout_lifecycle.go:1115) — until the prefix stops
// being pending.
// The background loop may win any given round; both are idempotent.
func finishRepositoryCleanup(t testing.TB, l *CheckoutLifecycle, prefix string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		_ = l.rec.Resume(context.Background())
		pending, err := l.finalizeRepositoryCleanups(context.Background(), prefix)
		if err == nil && !pending {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("repository cleanup for %s never finalized: pending=%v err=%v", prefix, pending, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
