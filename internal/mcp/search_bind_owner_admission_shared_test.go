package mcp

import (
	"context"
	"sync/atomic"

	"github.com/zzet/gortex/internal/indexer"
)

// Read-built publication already calls this production watcher admission
// boundary before returning its new owner to initial search binding.
type searchBindAdmissionWatcher struct {
	mutationTestWatcher
	armed   atomic.Bool
	observe func(context.Context, string)
}

func (w *searchBindAdmissionWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	if w.armed.CompareAndSwap(true, false) {
		w.observe(ctx, path)
	}
	return w.mutationTestWatcher.EnqueueToolMutation(ctx, path)
}
