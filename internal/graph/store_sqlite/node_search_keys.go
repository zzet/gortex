package store_sqlite

import (
	"context"
	"database/sql"

	"github.com/zzet/gortex/internal/graph"
)

// ScanNodeSearchKeys reads the compact search projection in bounded ID-keyset
// pages. Each page cursor is fully consumed and closed before yield runs, so a
// callback may safely re-enter Store and no long-lived read snapshot pins WAL
// checkpoints while ranking candidates. Storage failures remain errors even
// when legacy teardown policy is benign: partial scans cannot prove absence.
func (s *Store) ScanNodeSearchKeys(ctx context.Context, pageSize int, yield func([]graph.NodeSearchKey) bool) error {
	if s.coreless() || yield == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if pageSize <= 0 {
		pageSize = graph.DefaultNodeSearchKeyPageSize
	}

	// Freeze the upper boundary so inserts with larger IDs cannot extend an
	// in-progress scan indefinitely. This paged stream is not a cross-page
	// snapshot; cache revision equality cannot certify its completeness.
	// FindFoldedNameCandidatesContext keeps selection and hydration in one view.
	w := s.effectiveWithdrawn()
	var highWater string
	var err error
	if w == nil {
		err = s.db.QueryRowContext(ctx,
			`SELECT id FROM nodes WHERE view_gen = ? ORDER BY id DESC LIMIT 1`, s.viewGen).Scan(&highWater)
	} else {
		notIn, wArgs := w.notInSQL("repo_prefix")
		args := append([]any{s.viewGen}, wArgs...)
		err = s.db.QueryRowContext(ctx,
			`SELECT id FROM nodes WHERE view_gen = ? AND `+notIn+` ORDER BY id DESC LIMIT 1`, args...).Scan(&highWater)
	}
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return s.symbolSearchKeyReadError(ctx, err)
	}

	after := ""
	firstPage := true
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		var rows *sql.Rows
		if w == nil {
			if firstPage {
				rows, err = s.db.QueryContext(ctx, `
SELECT id, kind, name, file_path, repo_prefix, workspace_id, project_id
FROM nodes
WHERE id <= ? AND view_gen = ?
ORDER BY id
LIMIT ?`, highWater, s.viewGen, pageSize)
			} else {
				rows, err = s.db.QueryContext(ctx, `
SELECT id, kind, name, file_path, repo_prefix, workspace_id, project_id
FROM nodes
WHERE id > ? AND id <= ? AND view_gen = ?
ORDER BY id
LIMIT ?`, after, highWater, s.viewGen, pageSize)
			}
		} else {
			notIn, wArgs := w.notInSQL("repo_prefix")
			if firstPage {
				args := append([]any{highWater, s.viewGen}, wArgs...)
				args = append(args, pageSize)
				rows, err = s.db.QueryContext(ctx, `
SELECT id, kind, name, file_path, repo_prefix, workspace_id, project_id
FROM nodes
WHERE id <= ? AND view_gen = ? AND `+notIn+`
ORDER BY id
LIMIT ?`, args...)
			} else {
				args := append([]any{after, highWater, s.viewGen}, wArgs...)
				args = append(args, pageSize)
				rows, err = s.db.QueryContext(ctx, `
SELECT id, kind, name, file_path, repo_prefix, workspace_id, project_id
FROM nodes
WHERE id > ? AND id <= ? AND view_gen = ? AND `+notIn+`
ORDER BY id
LIMIT ?`, args...)
			}
		}
		if err != nil {
			return s.symbolSearchKeyReadError(ctx, err)
		}

		page := make([]graph.NodeSearchKey, 0, pageSize)
		for rows.Next() {
			var key graph.NodeSearchKey
			if scanErr := rows.Scan(&key.ID, &key.Kind, &key.Name, &key.FilePath, &key.RepoPrefix, &key.WorkspaceID, &key.ProjectID); scanErr != nil {
				_ = rows.Close()
				return s.symbolSearchKeyReadError(ctx, scanErr)
			}
			page = append(page, key)
		}
		rowsErr := rows.Err()
		closeErr := rows.Close()
		if rowsErr != nil {
			return s.symbolSearchKeyReadError(ctx, rowsErr)
		}
		if closeErr != nil {
			return s.symbolSearchKeyReadError(ctx, closeErr)
		}
		if len(page) == 0 {
			return nil
		}

		after = page[len(page)-1].ID
		if err := ctx.Err(); err != nil {
			return err
		}
		if !yield(page) {
			return nil
		}
		if len(page) < pageSize {
			return nil
		}
		firstPage = false
	}
}

func (s *Store) symbolSearchKeyReadError(ctx context.Context, err error) error {
	if graph.IsSymbolSearchRead(ctx) {
		if classified := s.symbolSearchReadError(ctx, err); classified != nil {
			return classified
		}
		// A scan that already yielded keys cannot certify an empty prefix
		// after teardown. Keep its failure visible to the caller.
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	panicOnFatal(err)
	return err
}

var _ graph.NodeSearchKeyScanner = (*Store)(nil)
