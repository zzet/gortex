package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/indexer"
)

type pathReleaseWatcher struct {
	mutationTestWatcher
	admitted chan struct{}
}

func (w pathReleaseWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	ticket, err := w.mutationTestWatcher.EnqueueToolMutation(ctx, path)
	close(w.admitted)
	return ticket, err
}
