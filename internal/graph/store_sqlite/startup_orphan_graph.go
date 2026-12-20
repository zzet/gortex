package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// Use the generation-leading indexes to find incident physical rows without
// a full edges scan on each chunk. A logical node ID can have edge rows in
// several generations. Match every generation, as in the final legacy purge.
const startupOrphanGraphTargets = `target(id, view_gen) AS MATERIALIZED (
	SELECT id, view_gen FROM nodes INDEXED BY nodes_by_repo_kind
	WHERE repo_prefix = ? ORDER BY kind, id, view_gen LIMIT ?
)`

func startupOrphanIncidentDelete(index, endpoint string) string {
	return `WITH RECURSIVE ` + startupOrphanGraphTargets + `,
		generations(gen) AS (
			SELECT MIN(view_gen) FROM edges INDEXED BY ` + index + `
			UNION ALL
			SELECT (SELECT MIN(view_gen) FROM edges INDEXED BY ` + index + ` WHERE view_gen > gen)
			FROM generations WHERE gen IS NOT NULL
		)
		DELETE FROM edges WHERE id IN (
			SELECT e.id FROM generations AS g
			CROSS JOIN target AS n
			CROSS JOIN edges AS e INDEXED BY ` + index + `
			WHERE g.gen IS NOT NULL AND e.view_gen = g.gen AND e.` + endpoint + ` = n.id
			LIMIT ?
		)`
}

var startupOrphanIncidentDeletes = [...]string{
	startupOrphanIncidentDelete("edges_by_from", "from_id"),
	startupOrphanIncidentDelete("edges_by_to", "to_id"),
}

func (s *Store) advanceStartupOrphanGraph(ctx context.Context, prefix string, committed func(string, int)) error {
	for {
		phase, n, err := s.advanceStartupOrphanGraphBatch(ctx, prefix)
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if committed != nil {
			committed(phase, n)
		}
	}
}

func (s *Store) advanceStartupOrphanGraphBatch(parent context.Context, prefix string) (phase string, n int, err error) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	defer func() {
		if err != nil && parent.Err() == nil && ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("%w: graph residue chunk: %w", ErrStartupOrphanDeferred, err)
		}
	}()
	s.yieldToEditWriters(ctx)
	if err := s.writeMu.LockContext(ctx); err != nil {
		return "", 0, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return "", 0, fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	if _, ok := s.repoWorkGet(prefix, graph.RepoWorkStartupOrphan); !ok {
		return "", 0, fmt.Errorf("store_sqlite: startup orphan claim disappeared for %q", prefix)
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return "", 0, err
	}
	defer owner.finish(&err)
	if _, err := startupOrphanClaimTx(ctx, owner.tx, prefix); err != nil {
		return "", 0, err
	}
	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
		return "", 0, err
	}
	hasIndexes, err := hasBasePurgeEdgeIndexesTx(ctx, owner.tx)
	if err != nil {
		return "", 0, err
	}
	if !hasIndexes {
		return "", 0, fmt.Errorf("%w: edge indexes unavailable", ErrStartupOrphanDeferred)
	}
	// The covering target query is identical for both probes and the node
	// delete. No node is removed unless both directions are empty in this
	// writer transaction. The next batch may start at the first remaining key
	// after any cancellation or restart.
	phase, n, err = deleteStartupOrphanGraphRows(ctx, owner.tx, prefix)
	if err != nil || n == 0 {
		return phase, n, err
	}
	if s.analysisGenerationPresent {
		if err := invalidateAnalysisGenerationTxContext(ctx, owner.tx); err != nil {
			return "", 0, err
		}
	}
	if err := owner.commit(ctx); err != nil {
		return "", 0, err
	}
	s.analysisGenerationPresent = false
	s.analysisLatchRemaining = false
	s.noteRepositoryPurgeCommitLocked(prefix, true, true)
	return phase, n, nil
}

func deleteStartupOrphanGraphRows(ctx context.Context, tx *sql.Tx, prefix string) (string, int, error) {
	for _, query := range startupOrphanIncidentDeletes {
		result, err := tx.ExecContext(ctx, query, prefix, basePurgeNodeChunkSize, purgeEdgeChunkRows)
		noteTableRows("edges", result, err)
		if err != nil {
			return "", 0, err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 0 {
			return "incident_edges", int(n), err
		}
	}
	result, err := countNodeWrite(tx.ExecContext(ctx, `WITH `+startupOrphanGraphTargets+`
		DELETE FROM nodes WHERE (id, view_gen) IN (SELECT id, view_gen FROM target)`,
		prefix, basePurgeNodeChunkSize))
	if err != nil {
		return "", 0, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 0 {
		return "residual_nodes", int(n), err
	}
	return "residual_nodes", 0, nil
}

func (s *Store) advanceStartupOrphanPlaceholderChunk(parent context.Context, prefix string, cursor startupOrphanFTSCursor) (next startupOrphanFTSCursor, n int, done bool, err error) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	defer func() {
		if err != nil && parent.Err() == nil && ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("%w: placeholder step: %w", ErrStartupOrphanDeferred, err)
		}
	}()
	s.yieldToEditWriters(ctx)
	if err := s.writeMu.LockContext(ctx); err != nil {
		return cursor, 0, false, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return cursor, 0, false, fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return cursor, 0, false, err
	}
	defer owner.finish(&err)
	tx := owner.tx
	if _, err := startupOrphanClaimTx(ctx, tx, prefix); err != nil {
		return cursor, 0, false, err
	}
	if err := rejectBareOwnerPrefixRemoval(ctx, tx, prefix); err != nil {
		return cursor, 0, false, err
	}
	if !cursor.through.Valid {
		if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM edges`).Scan(&cursor.through); err != nil {
			return cursor, 0, false, err
		}
		if !cursor.through.Valid {
			return cursor, 0, true, nil
		}
	}
	query := `SELECT id FROM edges NOT INDEXED WHERE id <= ?`
	args := []any{cursor.through.Int64}
	if cursor.after.Valid {
		query += ` AND id > ?`
		args = append(args, cursor.after.Int64)
	}
	var last sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT MAX(id) FROM (`+query+` ORDER BY id LIMIT ?)`,
		append(args, basePurgeNodeChunkSize)...).Scan(&last)
	if err != nil || !last.Valid {
		return cursor, 0, err == nil, err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM edges NOT INDEXED WHERE id <= ?
		AND from_id >= ? AND from_id < ? AND file_path >= ? AND file_path < ?
		AND kind IN ('arg_of', 'value_flow')`+startupOrphanAfterEdgeID(cursor),
		startupOrphanPlaceholderArgs(prefix, cursor, last.Int64)...)
	noteTableRows("edges", result, err)
	if err != nil {
		return cursor, 0, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return cursor, 0, false, err
	}
	if affected > 0 {
		if s.analysisGenerationPresent {
			if err := invalidateAnalysisGenerationTxContext(ctx, tx); err != nil {
				return cursor, 0, false, err
			}
		}
		if err := owner.commit(ctx); err != nil {
			return cursor, 0, false, err
		}
		s.analysisGenerationPresent = false
		s.analysisLatchRemaining = false
		s.noteRepositoryPurgeCommitLocked(prefix, true, true)
	}
	cursor.after = last
	return cursor, int(affected), last == cursor.through, nil
}

func startupOrphanAfterEdgeID(cursor startupOrphanFTSCursor) string {
	if cursor.after.Valid {
		return " AND id > ?"
	}
	return ""
}

func startupOrphanPlaceholderArgs(prefix string, cursor startupOrphanFTSCursor, last int64) []any {
	args := []any{last, prefix + "/unresolved::", prefix + "/unresolved:;", prefix + "/", prefix + "0"}
	if cursor.after.Valid {
		args = append(args, cursor.after.Int64)
	}
	return args
}
