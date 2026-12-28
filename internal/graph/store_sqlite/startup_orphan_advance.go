package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// StartupOrphanResume holds bounded scan frontiers while one daemon owns a
// prefix. Restart starts fresh scans over rows left by committed work.
type StartupOrphanResume struct {
	started         int64
	prefix          string
	graphDone       bool
	graphGeneration sql.NullInt64
	graphRevision   uint64
	graphTarget     bool
	edgeScan        startupOrphanFTSCursor
	edgesDone       bool
	ftsPass         int
	ftsScan         startupOrphanFTSCursor
	sidecar         int
	sidecarScan     startupOrphanSidecarCursor
	walEpisode      retirementWALEpisode
}

func (s *Store) AdvanceStartupOrphan(ctx context.Context, prefix string, committed func(string, int)) error {
	return s.ResumeStartupOrphan(ctx, prefix, &StartupOrphanResume{}, committed)
}

// ResumeStartupOrphan retains physical scan frontiers across transient
// admission failures. The caller must hold the exact prefix reservation.
func (s *Store) ResumeStartupOrphan(ctx context.Context, prefix string, resume *StartupOrphanResume, committed func(string, int)) error {
	work, ok := s.repoWorkGet(prefix, graph.RepoWorkStartupOrphan)
	if s.viewGen != baseViewGeneration || prefix == "" || !ok {
		return fmt.Errorf("store_sqlite: no startup orphan claim for %q", prefix)
	}
	if resume.prefix != prefix || resume.started != work.StartedAt {
		*resume = StartupOrphanResume{prefix: prefix, started: work.StartedAt}
	}
	notify := func(phase string, n int) {
		if committed != nil {
			committed(phase, n)
		}
	}
	if !resume.graphDone {
		notify("draining", 0)
		if err := s.advanceStartupOrphanGraph(ctx, prefix, resume, committed); err != nil {
			return err
		}
		resume.graphDone = true
	}
	for !resume.edgesDone {
		if err := s.awaitStartupOrphanWrite(ctx, resume); err != nil {
			return err
		}
		next, n, done, err := s.advanceStartupOrphanPlaceholderChunk(ctx, prefix, resume.edgeScan)
		if err != nil {
			return err
		}
		resume.edgeScan, resume.edgesDone = next, done
		if n > 0 {
			notify("incident_edges", n)
		}
	}
	if err := s.resumeStartupOrphanFTS(ctx, prefix, resume, committed); err != nil {
		return err
	}
	for resume.sidecar < len(purgeSidecarTables) {
		table := purgeSidecarTables[resume.sidecar]
		switch table {
		case "repo_work_outstanding", "symbol_fts", "symbol_fts_rowid", "content_fts", "content_fts_rowid":
			resume.sidecar++
			continue
		}
		if err := s.awaitStartupOrphanWrite(ctx, resume); err != nil {
			return err
		}
		next, n, done, err := s.advanceStartupOrphanSidecar(ctx, prefix, table, resume.sidecarScan)
		if err != nil {
			return err
		}
		resume.sidecarScan = next
		if done {
			resume.sidecar++
			resume.sidecarScan = startupOrphanSidecarCursor{}
		}
		if n > 0 {
			notify("sidecars", n)
		}
	}
	if err := s.awaitStartupOrphanWrite(ctx, resume); err != nil {
		return err
	}
	notify("finalizing", 0)
	return s.finishStartupOrphan(ctx, resume)
}

// Keep the retirement mark and wait policy outside the per-transaction clock
// and writer gate. Check cancellation again because the wait can return nil
// when the caller's lifetime ends.
func (s *Store) awaitStartupOrphanWrite(ctx context.Context, resume *StartupOrphanResume) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.yieldToEditWriters(ctx)
	if err := s.awaitWALUnderCeiling(ctx, baseViewGeneration, &resume.walEpisode); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *Store) finishStartupOrphan(parent context.Context, resume *StartupOrphanResume) (err error) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	defer func() {
		if err != nil && parent.Err() == nil && ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("%w: startup orphan finish: %w", ErrStartupOrphanDeferred, err)
		}
	}()
	if resume.prefix == "" || !resume.graphDone || !resume.edgesDone ||
		resume.ftsPass != 2*len(generationFTSDocidMaps) || resume.sidecar != len(purgeSidecarTables) {
		return fmt.Errorf("store_sqlite: startup orphan walkers are incomplete")
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return err
	}
	defer owner.finish(&err)
	started, err := startupOrphanClaimTx(ctx, owner.tx, resume.prefix)
	if err != nil {
		return err
	}
	if started != resume.started {
		return fmt.Errorf("store_sqlite: startup orphan claim changed for %q", resume.prefix)
	}
	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, resume.prefix); err != nil {
		return err
	}
	if _, err := owner.tx.ExecContext(ctx, `DELETE FROM repo_work_outstanding
		WHERE view_gen = ? AND repo_prefix = ? COLLATE BINARY`, baseViewGeneration, resume.prefix); err != nil {
		return err
	}
	if err := owner.commit(ctx); err != nil {
		return err
	}
	s.noteRepositoryPurgeCommitLocked(resume.prefix, false, true)
	s.repoWorkDelete(resume.prefix, graph.RepoWorkStartupOrphan)
	return nil
}

type startupOrphanSidecarCursor struct {
	after, through []any
}

func (s *Store) advanceStartupOrphanSidecar(parent context.Context, prefix, table string, cursor startupOrphanSidecarCursor) (next startupOrphanSidecarCursor, n int, done bool, err error) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	defer func() {
		if err != nil && parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w: sidecar step exceeded its time budget: %w", ErrStartupOrphanDeferred, err)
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
	keys, err := startupOrphanSidecarKeys(ctx, tx, table)
	if err != nil {
		return cursor, 0, false, err
	}
	list := strings.Join(keys, ", ")
	key, bind := list, "?"
	if len(keys) > 1 {
		key = "(" + list + ")"
		bind = "(" + strings.Repeat("?, ", len(keys)-1) + "?)"
	}
	if len(cursor.through) == 0 {
		values, dest := startupOrphanKeyDestination(len(keys))
		err := tx.QueryRowContext(ctx, `SELECT `+list+` FROM `+table+` NOT INDEXED ORDER BY `+
			strings.Join(keys, " DESC, ")+` DESC LIMIT 1`).Scan(dest...)
		if errors.Is(err, sql.ErrNoRows) {
			return cursor, 0, true, nil
		}
		if err != nil {
			return cursor, 0, false, err
		}
		cursor.through = values
	}

	where := key + " <= " + bind
	args := append([]any(nil), cursor.through...)
	if len(cursor.after) > 0 {
		where += " AND " + key + " > " + bind
		args = append(args, cursor.after...)
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+list+` FROM `+table+` NOT INDEXED WHERE `+where+
		` ORDER BY `+list+` LIMIT ?`, append(args, basePurgeNodeChunkSize)...)
	if err != nil {
		return cursor, 0, false, err
	}
	last, dest := startupOrphanKeyDestination(len(keys))
	var visited int
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			_ = rows.Close()
			return cursor, 0, false, err
		}
		visited++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return cursor, 0, false, err
	}
	if visited == 0 {
		return cursor, 0, true, nil
	}
	args = append([]any(nil), last...)
	if len(cursor.after) > 0 {
		args = append(args, cursor.after...)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM `+table+` NOT INDEXED WHERE `+where+
		` AND repo_prefix = ? COLLATE BINARY`, append(args, prefix)...)
	noteTableRows(table, result, err)
	if err != nil {
		return cursor, 0, false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return cursor, 0, false, err
	}
	if affected > 0 {
		if err := owner.commit(ctx); err != nil {
			return cursor, 0, false, err
		}
		s.noteRepositoryPurgeCommitLocked(prefix, false, true)
	}
	cursor.after = last
	return cursor, int(affected), visited < basePurgeNodeChunkSize, nil
}

func startupOrphanKeyDestination(size int) ([]any, []any) {
	values, dest := make([]any, size), make([]any, size)
	for i := range values {
		dest[i] = &values[i]
	}
	return values, dest
}

func startupOrphanSidecarKeys(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	var withoutRowID bool
	err := tx.QueryRowContext(ctx, `SELECT wr FROM pragma_table_list(?) WHERE schema = 'main' AND name = ?`, table, table).Scan(&withoutRowID)
	if err != nil {
		return nil, err
	}
	if !withoutRowID {
		return []string{"rowid"}, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
