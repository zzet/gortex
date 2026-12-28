package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// Each pass seeks by a globally unique docid. The high watermark makes a
// pass finite even while other repositories append documents.
type startupOrphanFTSCursor struct {
	after, through sql.NullInt64
}

// advanceStartupOrphanFTS runs under the caller's repository admission. It
// clears mapped documents atomically with their ownership rows, then scans for
// legacy documents with no ownership row. The terminal sweep owns the marker.
func (s *Store) advanceStartupOrphanFTS(ctx context.Context, prefix string, committed func(string, int)) error {
	if s.viewGen != baseViewGeneration || prefix == "" {
		return fmt.Errorf("store_sqlite: invalid startup orphan FTS prefix %q", prefix)
	}
	return s.resumeStartupOrphanFTS(ctx, prefix, &StartupOrphanResume{}, committed)
}

func (s *Store) resumeStartupOrphanFTS(ctx context.Context, prefix string, resume *StartupOrphanResume, committed func(string, int)) error {
	for resume.ftsPass < 2*len(generationFTSDocidMaps) {
		if err := s.awaitStartupOrphanWrite(ctx, resume); err != nil {
			return err
		}
		docids := generationFTSDocidMaps[resume.ftsPass/2]
		next, n, done, err := s.advanceStartupOrphanFTSChunk(ctx, prefix, docids, resume.ftsPass%2 == 0, resume.ftsScan)
		if err != nil {
			return err
		}
		resume.ftsScan = next
		if done {
			resume.ftsPass++
			resume.ftsScan = startupOrphanFTSCursor{}
		}
		if n > 0 && committed != nil {
			committed("fts", n)
		}
	}
	return nil
}

func (s *Store) advanceStartupOrphanFTSChunk(
	ctx context.Context, prefix string, docids ftsDocidMap, mapped bool, cursor startupOrphanFTSCursor,
) (next startupOrphanFTSCursor, deleted int, done bool, err error) {
	step, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	defer func() {
		if err != nil && ctx.Err() == nil && step.Err() != nil {
			err = fmt.Errorf("%w: FTS step exceeded its time budget: %w", ErrStartupOrphanDeferred, err)
		}
	}()

	if err = s.writeMu.LockContext(step); err != nil {
		return cursor, 0, false, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return cursor, 0, false, fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	if _, ok := s.repoWorkGet(prefix, graph.RepoWorkStartupOrphan); !ok {
		return cursor, 0, false, fmt.Errorf("store_sqlite: startup orphan claim disappeared for %q", prefix)
	}
	owner, err := s.beginOwnedWrite(step)
	if err != nil {
		return cursor, 0, false, err
	}
	defer owner.finish(&err)
	tx := owner.tx

	var claimed bool
	err = tx.QueryRowContext(step, `SELECT EXISTS (SELECT 1 FROM repo_work_outstanding
		WHERE view_gen = ? AND repo_prefix = ? COLLATE BINARY AND kind = ?)`,
		baseViewGeneration, prefix, string(graph.RepoWorkStartupOrphan)).Scan(&claimed)
	if err != nil {
		return cursor, 0, false, err
	}
	if !claimed {
		return cursor, 0, false, fmt.Errorf("store_sqlite: durable startup orphan claim disappeared for %q", prefix)
	}
	if err = rejectBareOwnerPrefixRemoval(step, tx, prefix); err != nil {
		return cursor, 0, false, err
	}
	next, ids, done, err := startupOrphanFTSDocids(step, tx, prefix, docids, mapped, cursor)
	if err != nil || len(ids) == 0 {
		return next, 0, done, err
	}
	deleted, err = deleteStartupOrphanFTSDocids(step, tx, prefix, docids, mapped, ids)
	if err != nil {
		return cursor, 0, false, err
	}
	if err = owner.commit(step); err != nil {
		return cursor, 0, false, err
	}
	s.noteRepositoryPurgeCommitLocked(prefix, false, deleted > 0)
	return next, deleted, done, nil
}

func startupOrphanFTSDocids(
	ctx context.Context, tx *sql.Tx, prefix string, docids ftsDocidMap, mapped bool, cursor startupOrphanFTSCursor,
) (startupOrphanFTSCursor, []int64, bool, error) {
	table, key := docids.fts, "rowid"
	if mapped {
		table, key = docids.ids, "fts_rowid"
		if docids.ids == "symbol_fts_rowid" {
			// Its physical WITHOUT ROWID key starts with view_gen/node_id.
			// Seek across views through the globally unique docid index.
			table += " INDEXED BY symbol_fts_rowid_by_rowid"
		}
	}
	if !cursor.through.Valid {
		err := tx.QueryRowContext(ctx, `SELECT `+key+` FROM `+table+` ORDER BY `+key+` DESC LIMIT 1`).Scan(&cursor.through)
		if err == sql.ErrNoRows {
			return cursor, nil, true, nil
		}
		if err != nil {
			return cursor, nil, false, err
		}
	}
	query := `SELECT ` + key + `, repo_prefix FROM ` + table + ` WHERE ` + key + ` <= ?`
	args := []any{cursor.through.Int64}
	if cursor.after.Valid {
		query += ` AND ` + key + ` > ?`
		args = append(args, cursor.after.Int64)
	}
	// The limit applies before prefix filtering. Even a sparse window with
	// no matching prefix advances by at most one bounded set of physical rows.
	rows, err := tx.QueryContext(ctx, query+` ORDER BY `+key+` LIMIT ?`, append(args, basePurgeNodeChunkSize)...)
	if err != nil {
		return cursor, nil, false, err
	}
	defer rows.Close()
	var ids []int64
	visited := 0
	for rows.Next() {
		var id int64
		var repo sql.NullString
		if err := rows.Scan(&id, &repo); err != nil {
			return cursor, nil, false, err
		}
		cursor.after = sql.NullInt64{Int64: id, Valid: true}
		visited++
		if repo.Valid && repo.String == prefix {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return cursor, nil, false, err
	}
	return cursor, ids, visited < basePurgeNodeChunkSize || cursor.after == cursor.through, nil
}

func deleteStartupOrphanFTSDocids(
	ctx context.Context, tx *sql.Tx, prefix string, docids ftsDocidMap, mapped bool, ids []int64,
) (int, error) {
	list := sqlInt64List(ids)
	// A mismatched map must never authorize removal of a foreign document.
	// Conversely, after the mapped pass a legacy document must be unmapped.
	conflictQuery := `SELECT EXISTS (SELECT 1 FROM ` + docids.ids + ` WHERE fts_rowid IN (` + list + `))`
	var args []any
	if mapped {
		conflictQuery = `SELECT EXISTS (SELECT 1 FROM ` + docids.fts +
			` WHERE rowid IN (` + list + `) AND (repo_prefix IS NULL OR repo_prefix <> ? COLLATE BINARY))`
		args = append(args, prefix)
	}
	var conflict bool
	if err := tx.QueryRowContext(ctx, conflictQuery, args...).Scan(&conflict); err != nil {
		return 0, err
	}
	if conflict {
		return 0, fmt.Errorf("store_sqlite: startup orphan %s docid ownership conflict for %q", docids.fts, prefix)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM `+docids.fts+` WHERE rowid IN (`+list+`) AND repo_prefix = ? COLLATE BINARY`, prefix)
	noteTableRows(docids.fts, result, err)
	if err != nil {
		return 0, err
	}
	documents, err := result.RowsAffected()
	if err != nil || !mapped {
		return int(documents), err
	}
	result, err = tx.ExecContext(ctx, `DELETE FROM `+docids.ids+` WHERE fts_rowid IN (`+list+`) AND repo_prefix = ? COLLATE BINARY`, prefix)
	if err != nil {
		return 0, err
	}
	mappings, err := result.RowsAffected()
	return int(documents + mappings), err
}
