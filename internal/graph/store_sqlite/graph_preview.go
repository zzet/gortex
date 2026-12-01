package store_sqlite

import (
	"context"
	"database/sql"

	"github.com/zzet/gortex/internal/graph"
)

// ReadGraphPreview streams the display columns and edge endpoints from one
// SQLite snapshot. Callbacks do not retain SQL rows or call into the store.
func (s *Store) ReadGraphPreview(ctx context.Context, includeCalls bool, size func(int, int), node func(graph.Node), edge func(string, string, int)) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Use counts from the same snapshot to avoid repeatedly copying growing
	// slices of display rows. The counts don't affect selection or degree.
	var nodes, edges int
	if err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM nodes WHERE view_gen = ?1),
		(SELECT COUNT(*) FROM edges WHERE view_gen = ?1)`, s.viewGen).Scan(&nodes, &edges); err != nil {
		return err
	}
	size(nodes, edges)
	// Reuse scan destinations across rows. The callback receives a value copy.
	var n graph.Node
	if err := visitGraphPreviewRows(ctx, tx, s.viewGen,
		`SELECT id, kind, name, file_path, start_line, repo_prefix FROM nodes WHERE view_gen = ?`,
		func(rows *sql.Rows) error {
			if err := rows.Scan(&n.ID, &n.Kind, &n.Name, &n.FilePath, &n.StartLine, &n.RepoPrefix); err != nil {
				return err
			}
			node(n)
			return nil
		}); err != nil {
		return err
	}
	var from, to string
	var flags int
	query := `SELECT from_id, to_id, (cross_repo != 0) FROM edges WHERE view_gen = ?`
	if includeCalls {
		query = `SELECT from_id, to_id, (cross_repo != 0) + 2 * (kind = 'calls') FROM edges WHERE view_gen = ?`
	}
	if err := visitGraphPreviewRows(ctx, tx, s.viewGen, query,
		func(rows *sql.Rows) error {
			if err := rows.Scan(&from, &to, &flags); err != nil {
				return err
			}
			edge(from, to, flags)
			return nil
		}); err != nil {
		return err
	}
	return tx.Commit()
}

func visitGraphPreviewRows(ctx context.Context, tx *sql.Tx, generation int64, query string, visit func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, query, generation)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
