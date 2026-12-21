package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/indexer"
)

// Reuse the existing canonical-ticket adapter, but expose its actual enqueue
// boundary so the test can hold Done through reader admission and acceptance.
type readRepairHeldWatcher struct {
	canonicalPublicationWatcher
	enqueued chan struct{}
}

func (w *readRepairHeldWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	ticket, err := w.canonicalPublicationWatcher.EnqueueToolMutation(ctx, path)
	close(w.enqueued)
	return ticket, err
}
