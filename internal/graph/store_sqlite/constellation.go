package store_sqlite

import (
	"context"
	"database/sql"

	"github.com/zzet/gortex/internal/graph"
)

// ReadConstellation streams the display columns and edge endpoints from one
// SQLite snapshot. Callbacks do not retain SQL rows or call into the store.
func (s *Store) ReadConstellation(ctx context.Context, node func(graph.Node), edge func(string, string, bool)) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Reuse scan destinations across rows. The callback receives a value copy.
	var n graph.Node
	if err := visitConstellationRows(ctx, tx, s.viewGen,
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
	var cross bool
	if err := visitConstellationRows(ctx, tx, s.viewGen,
		`SELECT from_id, to_id, cross_repo FROM edges WHERE view_gen = ?`,
		func(rows *sql.Rows) error {
			if err := rows.Scan(&from, &to, &cross); err != nil {
				return err
			}
			edge(from, to, cross)
			return nil
		}); err != nil {
		return err
	}
	return tx.Commit()
}

func visitConstellationRows(ctx context.Context, tx *sql.Tx, generation int64, query string, visit func(*sql.Rows) error) error {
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
