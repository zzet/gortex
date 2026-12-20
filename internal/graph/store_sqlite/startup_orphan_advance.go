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

// AdvanceStartupOrphan resumes a durably claimed prefix. The regular final
// transaction stays capped. If larger residue is found, remove graph rows and
// sidecars in bounded turns before retrying the capped existing all-view final sweep.
func (s *Store) AdvanceStartupOrphan(ctx context.Context, prefix string, committed func(string, int)) error {
	if _, ok := s.repoWorkGet(prefix, graph.RepoWorkStartupOrphan); !ok {
		return fmt.Errorf("store_sqlite: no startup orphan claim for %q", prefix)
	}
	if err := s.advanceStartupOrphanGraph(ctx, prefix, committed); err != nil {
		return err
	}
	err := s.PurgeStartupOrphanContext(ctx, prefix)
	if !errors.Is(err, ErrStartupOrphanResidueLarge) {
		return err
	}
	for _, table := range purgeSidecarTables {
		// The terminal transaction owns work metadata. FTS tables and their
		// maps require paired cursor steps before they can be split safely.
		switch table {
		case "repo_work_outstanding", "symbol_fts", "symbol_fts_rowid", "content_fts", "content_fts_rowid":
			continue
		}
		for {
			n, err := s.advanceStartupOrphanSidecar(ctx, prefix, table)
			if err != nil {
				return err
			}
			if n == 0 {
				break
			}
			if committed != nil {
				committed("sidecars", n)
			}
		}
	}
	return s.PurgeStartupOrphanContext(ctx, prefix)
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
