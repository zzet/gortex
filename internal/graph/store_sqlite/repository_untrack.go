package store_sqlite

import (
	"context"
	"fmt"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// PurgeRepoWithRestubsContext is the storage cut for an owned repository
// removal. The witness comes from before checked inbound-edge planning. A
// true committed result is definitive even if releasing the connection fails.
func (s *Store) PurgeRepoWithRestubsContext(ctx context.Context, prefix string, witness PayloadInputRevision, batches [][]graph.EdgeReindex) (committed bool, err error) {
	return s.purgeRepoWithRestubsContext(ctx, prefix, witness, batches, false)
}

// PurgeUncatalogedRepoWithRestubsContext requires the prefix to have no
// dedicated binding at writer admission, in the same commit as the removal.
func (s *Store) PurgeUncatalogedRepoWithRestubsContext(ctx context.Context, prefix string, witness PayloadInputRevision, batches [][]graph.EdgeReindex) (bool, error) {
	return s.purgeRepoWithRestubsContext(ctx, prefix, witness, batches, true)
}

func (s *Store) purgeRepoWithRestubsContext(ctx context.Context, prefix string, witness PayloadInputRevision, batches [][]graph.EdgeReindex, uncataloged bool) (committed bool, err error) {
	if prefix == "" || s.viewGen != baseViewGeneration {
		return false, fmt.Errorf("store_sqlite: repository removal requires a nonempty prefix and the base payload")
	}
	// Prepare bounded reindex chunks before writer admission. The captured
	// witness still has to match after the writer gate is acquired.
	var prepared [][]sqliteReindexMutation
	var unresolved uint64
	for _, batch := range batches {
		for chunk := range slices.Chunk(batch, reindexChunkSize) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			mutations, err := sqliteReindexMutations(chunk)
			if err != nil {
				return false, err
			}
			if len(mutations) == 0 {
				continue
			}
			prepared = append(prepared, mutations)
			for _, reindex := range chunk {
				if reindex.Edge != nil && graph.IsUnresolvedTarget(reindex.Edge.To) {
					unresolved++
				}
			}
		}
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()

	current, err := s.PayloadInputRevisionContext(ctx)
	if err != nil {
		return false, err
	}
	if current != witness {
		return false, ErrPayloadInputChanged
	}
	var variableLimit int
	if len(prepared) > 0 {
		variableLimit, err = s.sqliteBatchVariableLimitLockedContext(ctx)
		if err != nil {
			return false, err
		}
		defer func() { s.batchVariableLimit = variableLimit }()
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return false, err
	}
	defer owner.finish(&err)

	if uncataloged {
		var cataloged bool
		err := owner.tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM dedicated_graphs WHERE repo_prefix=?)", prefix).Scan(&cataloged)
		if err != nil {
			return false, err
		}
		if cataloged {
			return false, fmt.Errorf("%w: repository now has a dedicated graph; preview the untrack again", ErrCatalogStaleGuard)
		}
	}
	ids, err := repoNodeIDsTxContext(ctx, owner.tx, prefix)
	if err != nil {
		return false, err
	}
	invalidating := s.analysisGenerationPresent && len(ids) > 0
	if invalidating {
		if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
			return false, fmt.Errorf("store_sqlite: invalidate analysis for repository removal: %w", err)
		}
	}
	var stats sqliteReindexSetStats
	for _, mutations := range prepared {
		chunkStats, err := s.applySQLiteReindexSetTx(ctx, owner.tx, mutations, &variableLimit, nil, false)
		if err != nil {
			return false, fmt.Errorf("store_sqlite: restub incoming repository edges: %w", err)
		}
		stats.add(chunkStats)
	}
	changed, err := purgeRepositoryRowsTx(ctx, owner.tx, prefix, ids)
	if err != nil {
		return false, err
	}
	if err := owner.commit(ctx); err != nil {
		return false, err
	}
	if invalidating {
		s.analysisGenerationPresent = false
		s.analysisLatchRemaining = false
	}
	restubbed := stats.deletedRows > 0 || stats.insertedRows > 0
	s.unresolvedInserts.Add(unresolved)
	noteReindexWrites(stats)
	s.noteEdgeEndpointRewriteLocked(restubbed)
	s.noteRepositoryPurgeCommitLocked(prefix, len(ids) > 0 || restubbed, changed || restubbed)
	return true, nil
}
