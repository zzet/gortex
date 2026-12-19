package mcp

import (
	"context"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type sameOwnerReadCOWStore struct {
	*store_sqlite.Store
	armed     atomic.Bool
	arrivals  atomic.Int32
	gateReads int32
	captured  chan *projectionEntry
	release   chan struct{}
	path      string
}

func (s *sameOwnerReadCOWStore) FileMetasByPaths(prefix string, paths []string) (map[string]graph.FileMetaRow, error) {
	return s.FileMetasByPathsContext(context.Background(), prefix, paths)
}

func (s *sameOwnerReadCOWStore) FileMetasByPathsContext(ctx context.Context, prefix string, paths []string) (map[string]graph.FileMetaRow, error) {
	rows, err := s.Store.FileMetasByPathsContext(ctx, prefix, paths)
	if err == nil && s.armed.Load() && s.arrivals.Add(1) <= s.gateReads {
		s.captured <- liveEntry(pendingFileProjections, s.path)
		<-s.release
	}
	return rows, err
}

type checkedReadObservation struct {
	tool  string
	ctx   context.Context
	entry *projectionEntry
}

type registeredReadCOWActorKey struct{}
type registeredBorrowObservation struct {
	tool string
	ctx  context.Context
}
