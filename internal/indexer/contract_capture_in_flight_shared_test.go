package indexer

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// contractInFlightWait is a job's Published wait for a fixture without a
// Published source: its first call ends the in-flight apply of path (its
// window closes) and reports an event; later calls wait out their deadline.
func contractInFlightWait(store *store_sqlite.Store, repo, path string, closed *bool) func(context.Context, uint64, time.Time) bool {
	return func(ctx context.Context, _ uint64, until time.Time) bool {
		if !*closed {
			*closed = true
			store.EndContractCoreWrites(repo, "", store.ContractReceiptWriteSeqs(repo, "", []string{path}))
			return true
		}
		timer := time.NewTimer(time.Until(until))
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		return false
	}
}
