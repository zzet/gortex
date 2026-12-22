//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A watcher can queue a build for a save which is undone before the shared
// lane becomes available. The route is exact again, so an edit must not inherit
// that obsolete cycle's wait behind an unrelated checkout.
func TestCheckoutMutationRevertedSaveDoesNotWaitForQueuedCycle(t *testing.T) {
	f, c, lifecycle := newCheckoutMutationFixture(t)
	path := filepath.Join(f.worktree, "helper.go")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	release, err := c.gate.Acquire(t.Context(), ViewBuildBackground)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before := f.route()
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc TemporarySave() {}\n")
	cycleCtx, cancelCycle := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancelCycle(); <-done }()
	go func() { defer close(done); c.cycle(cycleCtx) }()
	// Observe the queue under the gate mutex: no timed sleep creates the race.
	deadline := time.Now().Add(5 * time.Second)
	for c.gate.Stats().BackgroundQueued == 0 {
		select {
		case <-done:
			t.Fatal("cycle completed before queuing")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("cycle did not queue")
		}
		runtime.Gosched()
	}
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	editCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	lease, err := lifecycle.BeginCheckoutMutation(editCtx, f.checkoutID, f.worktree, before.RouteEpoch)
	if err != nil {
		t.Fatalf("ready reverted checkout waited behind obsolete queued cycle: %v", err)
	}
	lease.Close()
	if !c.gate.Stats().Active {
		t.Fatal("edit released unrelated holder")
	}
}
