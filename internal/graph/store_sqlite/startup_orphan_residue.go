package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var ErrStartupOrphanResidueLarge = errors.New("startup orphan final residue exceeds its row budget")

// The final cut needs the existing all-generation deletes and cross-prefix
// edge handling. Check a combined row ceiling in the same writer transaction
// before invoking any of them. A context budget separately bounds sparse
// scans, FTS work, and trigger work that a row count cannot predict.
func checkStartupOrphanResidue(ctx context.Context, tx *sql.Tx, prefix string) error {
	remaining := purgeEdgeChunkRows
	charge := func(query string, args ...any) error {
		var n int
		err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+query+" LIMIT ?)", append(args, remaining+1)...).Scan(&n)
		if err != nil {
			return err
		}
		if n > remaining {
			return fmt.Errorf("%w: %w (%d rows)", ErrStartupOrphanDeferred, ErrStartupOrphanResidueLarge, purgeEdgeChunkRows)
		}
		remaining -= n
		return nil
	}
	if err := charge("SELECT 1 FROM nodes WHERE repo_prefix = ?", prefix); err != nil {
		return err
	}
	if err := charge(`SELECT 1 FROM edges
		WHERE from_id IN (SELECT id FROM nodes WHERE repo_prefix = ?)
		OR to_id IN (SELECT id FROM nodes WHERE repo_prefix = ?)
		OR (from_id >= ? AND from_id < ? AND file_path >= ? AND file_path < ?
			AND kind IN ('arg_of', 'value_flow'))`,
		prefix, prefix, prefix+"/unresolved::", prefix+"/unresolved:;", prefix+"/", prefix+"0"); err != nil {
		return err
	}
	for _, table := range purgeSidecarTables {
		if err := charge("SELECT 1 FROM "+table+" WHERE repo_prefix = ?", prefix); err != nil {
			return err
		}
	}
	return nil
}
