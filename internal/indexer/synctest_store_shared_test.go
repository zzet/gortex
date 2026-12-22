package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// reopenStoreInBubble opens the store at path from inside a testing/synctest
// bubble and closes it in the bubble's own cleanup. Call it first in the
// bubble, after the setup store on the same file has been closed.
//
// A store opened outside the bubble must not be used inside it. Its pool and
// background goroutines run on the real clock: a bubble goroutine waiting for
// a pooled connection an outside goroutine holds is blocked on a bubbled
// channel, so synctest reports a deadlock, and closing that pool from the
// outer cleanup then closes a bubbled channel, which aborts the test binary.
//
// Registered before the body's cleanups, the close runs after them (LIFO):
// coordinators close before the store they write to.
func reopenStoreInBubble(t *testing.T, path string) *store_sqlite.Store {
	t.Helper()
	store := builderOpenStoreAt(t, path)
	t.Cleanup(func() { _ = store.Close() })
	return store
}
