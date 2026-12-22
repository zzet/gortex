package mcp

import (
	"context"
	"sync/atomic"

	"github.com/zzet/gortex/internal/indexer"
)

type renameFrontierWatcher struct {
	mutationTestWatcher
	points, sets atomic.Int64
	announced    chan []string
}

func (w *renameFrontierWatcher) EnqueueToolMutation(ctx context.Context, path string) (*indexer.MutationTicket, error) {
	w.points.Add(1)
	select {
	case w.announced <- []string{path}:
	default:
	}
	return w.mutationTestWatcher.EnqueueToolMutation(ctx, path)
}
func (w *renameFrontierWatcher) EnqueueFileMutations(ctx context.Context, paths []string) (map[string]*indexer.MutationTicket, error) {
	w.sets.Add(1)
	tickets := make(map[string]*indexer.MutationTicket, len(paths))
	for _, path := range paths {
		ticket, err := w.mutationTestWatcher.EnqueueToolMutation(ctx, path)
		if err != nil {
			return nil, err
		}
		tickets[path] = ticket
	}
	select {
	case w.announced <- append([]string(nil), paths...):
	default:
	}
	return tickets, nil
}
