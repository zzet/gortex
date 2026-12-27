package indexer

import (
	"context"
	"errors"
	"sync"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"go.uber.org/zap"
)

// contractCommitSource serves the files of the commit a view shows from its
// Git tree. The tree is listed when the first file is asked for, and one Git
// process then reads them all: a capture that finds its text elsewhere starts
// none.
type contractCommitSource struct {
	catalog    *store_sqlite.Catalog
	generation int64
	root       string
	logger     *zap.Logger

	mu     sync.Mutex
	tree   *source.GitTreeSource
	err    error
	closed bool
}

// newContractCommitSource returns the commit source of a prepared view, or
// nil for the main checkout and for a view of a checkout, which have their
// files on disk. checkout is the one the contracts are selected for: it is
// empty for a commit, and a checkout's first route has the epoch 0 as well.
// root is the repository the commit is read from.
func newContractCommitSource(catalog *store_sqlite.Catalog, prepared *ContractCaptureSource, checkout, root string, logger *zap.Logger) *contractCommitSource {
	if prepared == nil || checkout != "" || prepared.handoff.CheckoutRouteEpoch != 0 || len(prepared.sources) == 0 {
		return nil
	}
	return &contractCommitSource{catalog: catalog, generation: prepared.sources[len(prepared.sources)-1].Generation, root: root, logger: logger}
}

// open returns the commit's tree. A tree that cannot be opened is not tried
// again for the next file, unless the caller gave up on it.
func (s *contractCommitSource) open(ctx context.Context) (*source.GitTreeSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("contract capture: commit source is closed")
	}
	if s.tree != nil || s.err != nil {
		return s.tree, s.err
	}
	row, found, err := s.catalog.GetViewGeneration(ctx, s.generation)
	if err == nil && !found {
		err = graph.ErrContractProjectionStale
	}
	var tree *source.GitTreeSource
	if err == nil {
		tree, err = source.NewGitTreeSource(ctx, s.root, row.TreeOID)
	}
	if err != nil {
		if ctx.Err() == nil {
			s.err = err
			if s.logger != nil {
				s.logger.Warn("contract capture cannot read the files of a commit", zap.Int64("generation", s.generation), zap.Error(err))
			}
		}
		return nil, err
	}
	s.tree = tree
	return tree, nil
}

// close ends the Git process. A read after it is refused.
func (s *contractCommitSource) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.tree != nil {
		_ = s.tree.Close()
	}
}
