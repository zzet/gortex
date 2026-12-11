package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// basePurgeNodeChunkSize bounds one yielding base-purge transaction to a
// single SQLite IN-list batch (under SQLITE_MAX_VARIABLE_NUMBER=999). Each
// chunk removes at most this many view_gen=0 nodes and their indexed
// view_gen=0 incident edges, then releases writeMu so waiting edit writes do
// not sit behind a multi-second whole-repo delete.
const basePurgeNodeChunkSize = 900

// basePurgeChunkCommittedHook is a test-only observer invoked outside writeMu
// after each committed base-purge chunk. Production leaves it nil.
var basePurgeChunkCommittedHook func(prefix string, deletedNodes int)

// PurgeRepoWithRestubsContext is the storage cut for an owned repository
// removal. The witness comes from before checked inbound-edge planning. A
// true committed result is definitive even if releasing the connection fails.
func (s *Store) PurgeRepoWithRestubsContext(ctx context.Context, prefix string, witness PayloadInputRevision, batches [][]graph.EdgeReindex) (committed bool, err error) {
	return s.purgeRepoWithRestubsContext(ctx, prefix, witness, batches, false, nil)
}

// PurgeUncatalogedRepoWithRestubsContext requires the prefix to have no
// dedicated binding at writer admission, in the same commit as the removal.
func (s *Store) PurgeUncatalogedRepoWithRestubsContext(ctx context.Context, prefix string, witness PayloadInputRevision, batches [][]graph.EdgeReindex) (bool, error) {
	return s.purgeRepoWithRestubsContext(ctx, prefix, witness, batches, true, nil)
}

func (s *Store) purgeRepoWithRestubsContext(ctx context.Context, prefix string, witness PayloadInputRevision, batches [][]graph.EdgeReindex, uncataloged bool, transfer *BareOwnerTransition) (committed bool, err error) {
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
	committed, chunked, err := s.purgeRepoWithRestubsFirstTx(ctx, prefix, witness, prepared, unresolved, uncataloged, transfer)
	if err != nil || !chunked {
		return committed, err
	}
	if hook := basePurgeChunkCommittedHook; hook != nil {
		hook(prefix, basePurgeNodeChunkSize)
	}
	return s.finishChunkedBaseRepoPurge(ctx, prefix)
}

func (s *Store) purgeRepoWithRestubsFirstTx(
	ctx context.Context,
	prefix string,
	witness PayloadInputRevision,
	prepared [][]sqliteReindexMutation,
	unresolved uint64,
	uncataloged bool,
	transfer *BareOwnerTransition,
) (committed bool, chunked bool, err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, false, err
	}
	defer s.writeMu.Unlock()

	current, err := s.PayloadInputRevisionContext(ctx)
	if err != nil {
		return false, false, err
	}
	if current != witness {
		return false, false, ErrPayloadInputChanged
	}
	var variableLimit int
	if len(prepared) > 0 {
		variableLimit, err = s.sqliteBatchVariableLimitLockedContext(ctx)
		if err != nil {
			return false, false, err
		}
		defer func() { s.batchVariableLimit = variableLimit }()
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return false, false, err
	}
	defer owner.finish(&err)

	if uncataloged {
		var cataloged bool
		err := owner.tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM dedicated_graphs WHERE repo_prefix=?)", prefix).Scan(&cataloged)
		if err != nil {
			return false, false, err
		}
		if cataloged {
			return false, false, fmt.Errorf("%w: repository now has a dedicated graph; preview the untrack again", ErrCatalogStaleGuard)
		}
	}

	// For a large cataloged repository cleanup, commit the witnessed restubs
	// and the first bounded base-node chunk here, then release writeMu and
	// drain the remaining base nodes/edges in yielding chunks so concurrent
	// writes to healthy repositories do not sit behind a multi-second delete.
	// Uncataloged purges and bare-owner transfers keep single-tx atomicity.
	if !uncataloged && transfer == nil && !s.bulkWindowOpen.Load() {
		if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
			return false, false, err
		}
		hasIndexes, err := hasBasePurgeEdgeIndexesTx(ctx, owner.tx)
		if err != nil {
			return false, false, err
		}
		if hasIndexes {
			firstChunk, err := baseRepoNodeIDsChunkTx(ctx, owner.tx, prefix, basePurgeNodeChunkSize+1)
			if err != nil {
				return false, false, err
			}
			if len(firstChunk) > basePurgeNodeChunkSize {
				invalidating := s.analysisGenerationPresent
				if invalidating {
					if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
						return false, false, fmt.Errorf("store_sqlite: invalidate analysis for repository removal: %w", err)
					}
				}
				var stats sqliteReindexSetStats
				for _, mutations := range prepared {
					chunkStats, err := s.applySQLiteReindexSetTx(ctx, owner.tx, mutations, &variableLimit, nil, false)
					if err != nil {
						return false, false, fmt.Errorf("store_sqlite: restub incoming repository edges: %w", err)
					}
					stats.add(chunkStats)
				}
				if err := deleteBaseRepoNodeChunkTx(ctx, owner.tx, firstChunk[:basePurgeNodeChunkSize]); err != nil {
					return false, false, err
				}
				if err := owner.commit(ctx); err != nil {
					return false, false, err
				}
				if invalidating {
					s.analysisGenerationPresent = false
					s.analysisLatchRemaining = false
				}
				restubbed := stats.deletedRows > 0 || stats.insertedRows > 0
				s.unresolvedInserts.Add(unresolved)
				noteReindexWrites(stats)
				s.noteEdgeEndpointRewriteLocked(restubbed)
				s.noteRepositoryPurgeCommitLocked(prefix, true, true)
				return false, true, nil
			}
		}
	}

	var ids []string
	if transfer != nil {
		if err := verifyBareOwnerRecord(ctx, owner.tx, *transfer); err != nil {
			return false, false, err
		}
		if err := validateBareOwnerBinding(ctx, owner.tx, transfer.BareOwnerObservation, true); err != nil {
			return false, false, err
		}
	} else {
		ids, err = repoNodeIDsTxContext(ctx, owner.tx, prefix)
		if err != nil {
			return false, false, err
		}
	}
	invalidating := s.analysisGenerationPresent && (transfer != nil || len(ids) > 0)
	if invalidating {
		if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
			return false, false, fmt.Errorf("store_sqlite: invalidate analysis for repository removal: %w", err)
		}
	}
	var stats sqliteReindexSetStats
	for _, mutations := range prepared {
		chunkStats, err := s.applySQLiteReindexSetTx(ctx, owner.tx, mutations, &variableLimit, nil, false)
		if err != nil {
			return false, false, fmt.Errorf("store_sqlite: restub incoming repository edges: %w", err)
		}
		stats.add(chunkStats)
	}
	var changed bool
	if transfer != nil {
		err = clearBareOwnerMutableRows(ctx, owner.tx, *transfer)
		changed = true
	} else {
		changed, err = purgeRepositoryRowsTx(ctx, owner.tx, prefix, ids)
	}
	if err != nil {
		return false, false, err
	}
	if err := owner.commit(ctx); err != nil {
		return false, false, err
	}
	if invalidating {
		s.analysisGenerationPresent = false
		s.analysisLatchRemaining = false
	}
	restubbed := stats.deletedRows > 0 || stats.insertedRows > 0
	s.unresolvedInserts.Add(unresolved)
	noteReindexWrites(stats)
	s.noteEdgeEndpointRewriteLocked(restubbed)
	if transfer == nil {
		s.noteRepositoryPurgeCommitLocked(prefix, len(ids) > 0 || restubbed, changed || restubbed)
	} else {
		s.firstIndexDrainsMu.Lock()
		delete(s.firstIndexDrains, prefix)
		s.firstIndexDrainsMu.Unlock()
		s.finishAnalysisMutationLocked(true)
		s.constantInputCounter(s.viewGen).Add(1)
		s.noteContractUnknownSemanticBindingsLocked()
		s.markMutationReceiptsIncompleteLocked()
	}
	return true, false, nil
}

func (s *Store) finishChunkedBaseRepoPurge(ctx context.Context, prefix string) (bool, error) {
	var walEpisode retirementWALEpisode
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		s.yieldToEditWriters(ctx)
		if err := s.awaitWALUnderCeiling(ctx, baseViewGeneration, &walEpisode); err != nil {
			return false, err
		}
		deleted, doneAll, err := s.purgeBaseRepoChunkStep(ctx, prefix)
		if err != nil {
			return false, err
		}
		if doneAll {
			return true, nil
		}
		if deleted == 0 {
			break
		}
		if hook := basePurgeChunkCommittedHook; hook != nil {
			hook(prefix, deleted)
		}
	}
	for sidecarIdx := 0; ; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		s.yieldToEditWriters(ctx)
		if err := s.awaitWALUnderCeiling(ctx, baseViewGeneration, &walEpisode); err != nil {
			return false, err
		}
		nextIdx, doneAll, err := s.purgeBaseRepoSidecarAndFinalStep(ctx, prefix, sidecarIdx)
		if err != nil {
			return false, err
		}
		if doneAll {
			return true, nil
		}
		sidecarIdx = nextIdx
	}
}

func (s *Store) purgeBaseRepoChunkStep(ctx context.Context, prefix string) (deleted int, doneAll bool, err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return 0, false, err
	}
	defer s.writeMu.Unlock()

	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return 0, false, err
	}
	defer owner.finish(&err)

	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
		return 0, false, err
	}
	hasIndexes := !s.bulkWindowOpen.Load()
	if hasIndexes {
		hasIndexes, err = hasBasePurgeEdgeIndexesTx(ctx, owner.tx)
		if err != nil {
			return 0, false, err
		}
	}
	if !hasIndexes {
		ids, err := repoNodeIDsTxContext(ctx, owner.tx, prefix)
		if err != nil {
			return 0, false, err
		}
		invalidating := s.analysisGenerationPresent && len(ids) > 0
		if invalidating {
			if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
				return 0, false, fmt.Errorf("store_sqlite: invalidate analysis for repository removal: %w", err)
			}
		}
		changed, err := purgeRepositoryRowsTx(ctx, owner.tx, prefix, ids)
		if err != nil {
			return 0, false, err
		}
		if err := owner.commit(ctx); err != nil {
			return 0, false, err
		}
		if invalidating {
			s.analysisGenerationPresent = false
			s.analysisLatchRemaining = false
		}
		s.noteRepositoryPurgeCommitLocked(prefix, len(ids) > 0, changed)
		return 0, true, nil
	}

	chunk, err := baseRepoNodeIDsChunkTx(ctx, owner.tx, prefix, basePurgeNodeChunkSize)
	if err != nil {
		return 0, false, err
	}
	if len(chunk) == 0 {
		return 0, false, nil
	}
	invalidating := s.analysisGenerationPresent
	if invalidating {
		if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
			return 0, false, fmt.Errorf("store_sqlite: invalidate analysis for repository removal: %w", err)
		}
	}
	if err := deleteBaseRepoNodeChunkTx(ctx, owner.tx, chunk); err != nil {
		return 0, false, err
	}
	if err := owner.commit(ctx); err != nil {
		return 0, false, err
	}
	if invalidating {
		s.analysisGenerationPresent = false
		s.analysisLatchRemaining = false
	}
	s.noteRepositoryPurgeCommitLocked(prefix, true, true)
	return len(chunk), false, nil
}

func (s *Store) purgeBaseRepoSidecarAndFinalStep(ctx context.Context, prefix string, startIdx int) (nextIdx int, doneAll bool, err error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return startIdx, false, err
	}
	defer s.writeMu.Unlock()

	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return startIdx, false, err
	}
	defer owner.finish(&err)

	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
		return startIdx, false, err
	}
	changed := false
	idx := startIdx
	for idx < len(purgeSidecarTables) {
		table := purgeSidecarTables[idx]
		res, err := owner.tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE repo_prefix = ?`, prefix)
		noteTableRows(table, res, err)
		if err != nil {
			return startIdx, false, fmt.Errorf("store_sqlite: PurgeRepo %s: %w", table, err)
		}
		idx++
		if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
			changed = true
			if idx < len(purgeSidecarTables) && s.writeWanted() {
				if err := owner.commit(ctx); err != nil {
					return startIdx, false, err
				}
				s.noteRepositoryPurgeCommitLocked(prefix, false, true)
				return idx, false, nil
			}
		}
	}

	// Final sweep catches any non-base (view_gen != 0) orphan rows that survived
	// positive-generation retirement, plus any base rows that appeared late.
	ids, err := repoNodeIDsTxContext(ctx, owner.tx, prefix)
	if err != nil {
		return idx, false, err
	}
	invalidating := s.analysisGenerationPresent && len(ids) > 0
	if invalidating {
		if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
			return idx, false, fmt.Errorf("store_sqlite: invalidate analysis for repository removal: %w", err)
		}
	}
	if len(ids) > 0 {
		residualChanged, err := purgeRepositoryRowsTx(ctx, owner.tx, prefix, ids)
		if err != nil {
			return idx, false, err
		}
		if residualChanged {
			changed = true
		}
	}
	if err := owner.commit(ctx); err != nil {
		return idx, false, err
	}
	if invalidating {
		s.analysisGenerationPresent = false
		s.analysisLatchRemaining = false
	}
	s.noteRepositoryPurgeCommitLocked(prefix, len(ids) > 0, changed)
	return idx, true, nil
}

func hasBasePurgeEdgeIndexesTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN ('edges_by_from', 'edges_by_to')`,
	).Scan(&count)
	return count == 2, err
}

func baseRepoNodeIDsChunkTx(ctx context.Context, tx *sql.Tx, prefix string, limit int) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM nodes WHERE repo_prefix = ? AND view_gen = 0 ORDER BY id LIMIT ?`,
		prefix, limit,
	)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, minInt(limit, basePurgeNodeChunkSize))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	return ids, nil
}

func deleteBaseRepoNodeChunkTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM edges WHERE view_gen = 0 AND from_id IN (`+placeholders+`)`, args...)
	noteTableRows("edges", res, err)
	if err != nil {
		return fmt.Errorf("store_sqlite: PurgeRepo chunk outgoing edges: %w", err)
	}
	res, err = tx.ExecContext(ctx, `DELETE FROM edges WHERE view_gen = 0 AND to_id IN (`+placeholders+`)`, args...)
	noteTableRows("edges", res, err)
	if err != nil {
		return fmt.Errorf("store_sqlite: PurgeRepo chunk incoming edges: %w", err)
	}
	if _, err := countNodeWrite(tx.ExecContext(ctx, `DELETE FROM nodes WHERE view_gen = 0 AND id IN (`+placeholders+`)`, args...)); err != nil {
		return fmt.Errorf("store_sqlite: PurgeRepo chunk nodes: %w", err)
	}
	return nil
}
