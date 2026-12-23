package indexer

import (
	"testing"
	"time"
)

// These controls exercise admission without starting the fsnotify loop.
func inertMutationSetWatcher(t *testing.T, name, content string) (string, *Indexer, *Watcher) {
	t.Helper()
	dir, idx, w := inertTestWatcher(t, name, content)
	w.degradedNoFsnotify = true
	return dir, idx, w
}

func awaitMutationSetTicket(t *testing.T, ticket *MutationTicket) MutationResult {
	t.Helper()
	select {
	case result := <-ticket.Done:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("mutation set ticket did not finish")
		return MutationResult{}
	}
}
