package indexer

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func waitForEvent(t *testing.T, w *Watcher, timeout time.Duration) GraphChangeEvent {
	t.Helper()
	select {
	case ev := <-w.Events():
		return ev
	case <-time.After(timeout):
		w.mu.Lock()
		nextGeneration := w.nextGeneration
		pending := len(w.pending)
		pendingGenerations := len(w.pendingGeneration)
		waiters := len(w.mutationWaiters)
		w.mu.Unlock()
		t.Fatalf("timeout waiting for watcher event: next_generation=%d pending=%d pending_generations=%d waiters=%d history=%d",
			nextGeneration, pending, pendingGenerations, waiters, len(w.History()))
		return GraphChangeEvent{}
	}
}
