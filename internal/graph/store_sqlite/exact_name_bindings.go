package store_sqlite

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.BindingCappedNameReader = (*Store)(nil)

// FindNodesByNameBindingCapped reads every declaration with this exact name
// and at most bindingLimit parameters and locals, lowest IDs first. The kind
// test and the binding LIMIT run on the name index, so the bindings beyond
// the limit are never read as rows.
func (s *Store) FindNodesByNameBindingCapped(ctx context.Context, name string, scope graph.NodeScope, bindingLimit int) ([]*graph.Node, bool, error) {
	nodes, truncated, err := s.findNodesByNameBindingCapped(ctx, name, scope, bindingLimit)
	nodes, err = checkedSymbolRead(s, ctx, nodes, err)
	return nodes, truncated, err
}

func (s *Store) findNodesByNameBindingCapped(ctx context.Context, name string, scope graph.NodeScope, bindingLimit int) ([]*graph.Node, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	predicate, scopeArgs := outlineScopePredicate(scope, "n")
	base := `SELECT ` + qualifiedNodeColumns("n", lookupNodeCols) + ` FROM nodes n INDEXED BY nodes_by_name
WHERE n.name = ? AND n.view_gen = ? AND `
	args := func(extra ...any) []any {
		out := append([]any{name, s.viewGen, string(graph.KindParam), string(graph.KindLocal)}, scopeArgs...)
		return append(out, extra...)
	}
	out, err := s.scanNameRows(ctx, outlineQuery{
		sql:  base + `n.kind NOT IN (?, ?) AND ` + predicate + ` ORDER BY n.id`,
		args: args(),
	})
	if err != nil {
		return out, false, err
	}
	if bindingLimit < 0 {
		bindingLimit = 0
	}
	// One sentinel row past the limit tells a capped name from one that fits.
	bindings, err := s.scanNameRows(ctx, outlineQuery{
		sql:  base + `n.kind IN (?, ?) AND ` + predicate + ` ORDER BY n.id LIMIT ?`,
		args: args(bindingLimit + 1),
	})
	truncated := len(bindings) > bindingLimit
	if truncated {
		bindings = bindings[:bindingLimit]
	}
	return append(out, bindings...), truncated, err
}

func (s *Store) scanNameRows(ctx context.Context, query outlineQuery) ([]*graph.Node, error) {
	rows, err := outlineRows(ctx, s.db, query)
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
		out = append(out, node)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, ctx.Err()
}
