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
	started   int64
	prefix    string
	graphDone bool
	edgeScan  startupOrphanFTSCursor
	edgesDone bool
	ftsPass   int
	ftsScan   startupOrphanFTSCursor
	sidecar   int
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
		if err := s.advanceStartupOrphanGraph(ctx, prefix, committed); err != nil {
			return err
		}
		resume.graphDone = true
	}
	for !resume.edgesDone {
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
		n, err := s.advanceStartupOrphanSidecar(ctx, prefix, table)
		if err != nil {
			return err
		}
		if n == 0 {
			resume.sidecar++
		} else {
			notify("sidecars", n)
		}
	}
	notify("finalizing", 0)
	return s.finishStartupOrphan(ctx, resume)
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

func (s *Store) advanceStartupOrphanSidecar(parent context.Context, prefix, table string) (n int, err error) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	defer func() {
		if errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w: sidecar step exceeded its time budget: %w", ErrStartupOrphanDeferred, err)
		}
	}()
	s.yieldToEditWriters(ctx)
	if err := s.writeMu.LockContext(ctx); err != nil {
		return 0, err
	}
	defer s.writeMu.Unlock()
	if s.bulkWindowOpen.Load() {
		return 0, fmt.Errorf("%w: bulk window active", ErrStartupOrphanDeferred)
	}
	if _, ok := s.repoWorkGet(prefix, graph.RepoWorkStartupOrphan); !ok {
		return 0, fmt.Errorf("store_sqlite: startup orphan claim disappeared for %q", prefix)
	}
	owner, err := s.beginOwnedWrite(ctx)
	if err != nil {
		return 0, err
	}
	defer owner.finish(&err)
	if _, err := startupOrphanClaimTx(ctx, owner.tx, prefix); err != nil {
		return 0, err
	}
	if err := rejectBareOwnerPrefixRemoval(ctx, owner.tx, prefix); err != nil {
		return 0, err
	}
	keys, err := startupOrphanSidecarKeys(ctx, owner.tx, table)
	if err != nil {
		return 0, err
	}
	list := strings.Join(keys, ", ")
	key := list
	if len(keys) > 1 {
		key = "(" + list + ")"
	}
	result, err := owner.tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE repo_prefix = ? AND `+key+
		` IN (SELECT `+list+` FROM `+table+` WHERE repo_prefix = ? LIMIT ?)`, prefix, prefix, basePurgeNodeChunkSize)
	noteTableRows(table, result, err)
	if err != nil {
		return 0, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected == 0 {
		return 0, err
	}
	if err := owner.commit(ctx); err != nil {
		return 0, err
	}
	s.noteRepositoryPurgeCommitLocked(prefix, false, true)
	return int(affected), nil
}

func startupOrphanSidecarKeys(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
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
	if len(keys) == 0 {
		keys = append(keys, "rowid")
	}
	return keys, rows.Err()
}
