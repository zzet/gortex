package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// One generation and a stable bounded target node set define the incident
// census. A foreground graph commit invalidates previous empty probes before
// node deletion; ordinary non-graph commits do not rewind this frontier.
const startupOrphanGraphTargets = `target(id, view_gen) AS MATERIALIZED (
	SELECT id, view_gen FROM nodes INDEXED BY nodes_by_repo_kind
	WHERE repo_prefix = ? ORDER BY kind, id, view_gen LIMIT ?
)`

func startupOrphanIncidentDelete(index, endpoint string) string {
	return `WITH ` + startupOrphanGraphTargets + `
		DELETE FROM edges WHERE id IN (
			SELECT e.id FROM target AS n
			CROSS JOIN edges AS e INDEXED BY ` + index + `
			WHERE e.view_gen = ? AND e.` + endpoint + ` = n.id LIMIT ?
		)`
}

var startupOrphanIncidentDeletes = [...]string{
	startupOrphanIncidentDelete("edges_by_from", "from_id"),
	startupOrphanIncidentDelete("edges_by_to", "to_id"),
}

func (s *Store) advanceStartupOrphanGraph(ctx context.Context, prefix string, resume *StartupOrphanResume, committed func(string, int)) error {
	for {
		if err := s.awaitStartupOrphanWrite(ctx, resume); err != nil {
			return err
		}
		phase, n, done, err := s.advanceStartupOrphanGraphBatch(ctx, prefix, resume)
		if err != nil {
			return err
		}
		if n > 0 && committed != nil {
			committed(phase, n)
		}
		if done {
			return nil
		}
	}
}

func (s *Store) advanceStartupOrphanGraphBatch(parent context.Context, prefix string, resume *StartupOrphanResume) (phase string, n int, done bool, err error) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	defer func() {
		if err != nil && parent.Err() == nil && ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("%w: graph residue chunk: %w", ErrStartupOrphanDeferred, err)
		}
	}()
	if err := s.writeMu.LockContext(ctx); err != nil {
		return "", 0, false, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return "", 0, false, fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return "", 0, false, err
	}
	defer owner.finish(&err)
	tx := owner.tx
	started, err := startupOrphanClaimTx(ctx, tx, prefix)
	if err != nil {
		return "", 0, false, err
	}
	if started != resume.started {
		return "", 0, false, fmt.Errorf("store_sqlite: startup orphan claim changed for %q", prefix)
	}
	if err := rejectBareOwnerPrefixRemoval(ctx, tx, prefix); err != nil {
		return "", 0, false, err
	}
	hasIndexes, err := hasBasePurgeEdgeIndexesTx(ctx, tx)
	if err != nil {
		return "", 0, false, err
	}
	if !hasIndexes {
		return "", 0, false, fmt.Errorf("%w: edge indexes unavailable", ErrStartupOrphanDeferred)
	}
	current := s.edgeMutationRevision.Load()
	if resume.graphRevision != current || !resume.graphTarget {
		resume.graphGeneration = sql.NullInt64{}
		resume.graphRevision = current
		var found bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM nodes
			INDEXED BY nodes_by_repo_kind WHERE repo_prefix = ? LIMIT 1)`, prefix).Scan(&found); err != nil {
			return "", 0, false, err
		}
		if !found {
			return "", 0, true, nil
		}
		resume.graphTarget = true
	}

	next := sql.NullInt64{}
	query := `SELECT MIN(view_gen) FROM edges INDEXED BY edges_by_to`
	var args []any
	if resume.graphGeneration.Valid {
		query += " WHERE view_gen > ?"
		args = append(args, resume.graphGeneration.Int64)
	}
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&next); err != nil {
		return "", 0, false, err
	}
	if next.Valid {
		n, err = deleteStartupOrphanIncidentEdges(ctx, tx, prefix, next.Int64)
		if err != nil {
			return "", 0, false, err
		}
		if n == 0 {
			resume.graphGeneration = next
			return "", 0, false, nil
		}
		phase = "incident_edges"
	} else {
		result, err := countNodeWrite(tx.ExecContext(ctx, `WITH `+startupOrphanGraphTargets+`
			DELETE FROM nodes WHERE (id, view_gen) IN (SELECT id, view_gen FROM target)`,
			prefix, basePurgeNodeChunkSize))
		if err != nil {
			return "", 0, false, err
		}
		affected, err := result.RowsAffected()
		if err != nil || affected == 0 {
			return "", 0, false, fmt.Errorf("store_sqlite: startup orphan graph target vanished: %v", err)
		}
		n, phase = int(affected), "residual_nodes"
	}
	if s.analysisGenerationPresent {
		if err := invalidateAnalysisGenerationTxContext(ctx, tx); err != nil {
			return "", 0, false, err
		}
	}
	if err := owner.commit(ctx); err != nil {
		return "", 0, false, err
	}
	s.analysisGenerationPresent = false
	s.analysisLatchRemaining = false
	s.noteRepositoryPurgeCommitLocked(prefix, true, true)
	resume.graphRevision = s.edgeMutationRevision.Load()
	if phase == "residual_nodes" {
		resume.graphTarget = false
	}
	return phase, n, false, nil
}

func deleteStartupOrphanIncidentEdges(ctx context.Context, tx *sql.Tx, prefix string, gen int64) (int, error) {
	for _, query := range startupOrphanIncidentDeletes {
		result, err := tx.ExecContext(ctx, query, prefix, basePurgeNodeChunkSize, gen, purgeEdgeChunkRows)
		noteTableRows("edges", result, err)
		if err != nil {
			return 0, err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 0 {
			return int(n), err
		}
	}
	return 0, nil
}

func (s *Store) advanceStartupOrphanPlaceholderChunk(parent context.Context, prefix string, cursor startupOrphanFTSCursor) (next startupOrphanFTSCursor, n int, done bool, err error) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	defer func() {
		if err != nil && parent.Err() == nil && ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("%w: placeholder step: %w", ErrStartupOrphanDeferred, err)
		}
	}()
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
