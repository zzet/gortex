package indexer

import (
	"testing"
	"time"
)

func waitForIndexMemoryWaiters(t *testing.T, budget *indexMemoryAdmissionBudget, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if budget.snapshot().waiters == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("waiters = %d, want %d", budget.snapshot().waiters, want)
}
