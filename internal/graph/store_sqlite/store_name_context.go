package store_sqlite

import (
	"context"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// FindNodesByNameContext is the cancellable form of FindNodesByName.
func (s *Store) FindNodesByNameContext(ctx context.Context, name string) ([]*graph.Node, error) {
	result, err := s.findNodesByNameContext(ctx, name)
	return checkedSymbolRead(s, ctx, result, err)
}

func (s *Store) findNodesByNameContext(ctx context.Context, name string) ([]*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := s.effectiveWithdrawn()
	rows, err := s.stmtFindByName.QueryContext(ctx, name, s.viewGen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*graph.Node
	for rows.Next() {
		node, scanErr := scanNodeCursor(rows)
		if scanErr != nil {
			return out, scanErr
		}
		if w != nil && w.nodeExcluded(node) {
			continue
		}
		out = append(out, node)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return out, nil
}

// FindNodesByNameContainingContext is the cancellable form of
// FindNodesByNameContaining. It preserves the same LIKE, ordering,
// literal wildcard escaping, generation scope, and result limit.
func (s *Store) FindNodesByNameContainingContext(ctx context.Context, substr string, limit int) ([]*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if substr == "" {
		return nil, nil
	}
	if !graph.IsSymbolSearchRead(ctx) {
		if index, ok := s.sealedNameIndex(ctx); ok {
			return s.findNodesByNameContainingIndexed(ctx, index, substr, limit)
		}
	}
	return s.FindNodesByNameContainingFilteredContext(ctx, substr, limit, graph.NameSearchFilter{})
}

// VisitNodesByNameContainingFoldedContext is the cancellable form of
// VisitNodesByNameContainingFolded. Returning false from yield stops iteration
// successfully.
func (s *Store) VisitNodesByNameContainingFoldedContext(ctx context.Context, substr string, yield func(*graph.Node) bool) error {
	err := s.visitNodesByNameContainingFoldedContext(ctx, substr, yield)
	if err != nil && graph.IsSymbolSearchRead(ctx) {
		return s.symbolSearchReadError(ctx, err)
	}
	return err
}

func (s *Store) visitNodesByNameContainingFoldedContext(ctx context.Context, substr string, yield func(*graph.Node) bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if substr == "" || yield == nil {
		return nil
	}
	index, available, err := s.sealedNameIndexForRead(ctx)
	if err != nil {
		return err
	}
	if available {
		return s.visitNodesByNameContainingFoldedIndexed(ctx, index, substr, yield)
	}
	return s.visitNodesByNameContainingFoldedSQL(ctx, substr, yield)
}

// visitNodesByNameContainingFoldedSQL is the scan without a name index.
func (s *Store) visitNodesByNameContainingFoldedSQL(ctx context.Context, substr string, yield func(*graph.Node) bool) error {
	needle := strings.ToLower(substr)
	nonASCII := false
	for i := 0; i < len(needle); i++ {
		if needle[i] >= 0x80 {
			nonASCII = true
			break
		}
	}

	w := s.effectiveWithdrawn()
	q := `SELECT ` + lookupNodeCols + ` FROM nodes WHERE view_gen = ? AND length(name) != length(CAST(name AS BLOB))`
	args := []any{s.viewGen}
	if !nonASCII {
		q = `SELECT ` + lookupNodeCols + ` FROM nodes WHERE view_gen = ? AND (name LIKE ? ESCAPE '\' OR length(name) != length(CAST(name AS BLOB)))`
		args = append(args, "%"+escapeLikePattern(needle)+"%")
	}
	if w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		q += ` AND ` + notIn
		args = append(args, wArgs...)
	}
	q += ` ORDER BY id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		node, scanErr := scanNodeCursor(rows)
		if scanErr != nil {
			return scanErr
		}
		if node == nil || node.Name == "" || !strings.Contains(strings.ToLower(node.Name), needle) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !yield(node) {
			return ctx.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *Store) queryNodesSQLContext(ctx context.Context, q string, args ...any) ([]*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := s.effectiveWithdrawn()
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*graph.Node
	for rows.Next() {
		node, scanErr := scanNodeCursor(rows)
		if scanErr != nil {
			return out, scanErr
		}
		if node == nil || (w != nil && w.nodeExcluded(node)) {
			continue
		}
		out = append(out, node)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return out, nil
}
