package store_sqlite

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.BindingCappedNameReader = (*Store)(nil)

// FindNodesByNameBindingCapped reads every declaration with this exact name
// and at most bindingLimit parameters and locals, lowest IDs first. The kind
// test and the binding LIMIT run on the name index, and path prefixes are
// applied in SQL, so bindings beyond the limit are never read as rows.
func (s *Store) FindNodesByNameBindingCapped(ctx context.Context, name string, scope graph.NodeScope, filter graph.NameBindingFilter, bindingLimit int) ([]*graph.Node, bool, error) {
	nodes, truncated, err := s.findNodesByNameBindingCapped(ctx, name, scope, filter, bindingLimit)
	nodes, err = checkedSymbolRead(s, ctx, nodes, err)
	return nodes, truncated, err
}

func (s *Store) findNodesByNameBindingCapped(ctx context.Context, name string, scope graph.NodeScope, filter graph.NameBindingFilter, bindingLimit int) ([]*graph.Node, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if bindingLimit < 0 {
		bindingLimit = 0
	}
	accept := func(n *graph.Node) bool { return n != nil && (filter.Accept == nil || filter.Accept(n)) }
	// symbolPathPredicate names its table path_node.
	predicate, filterArgs := outlineScopePredicate(scope, "path_node")
	if len(filter.PathPrefixes) > 0 {
		pathPredicate, pathArgs := symbolPathPredicate(filter.PathPrefixes)
		predicate += ` AND (` + pathPredicate + `)`
		filterArgs = append(filterArgs, pathArgs...)
	}
	base := `SELECT ` + qualifiedNodeColumns("path_node", lookupNodeCols) + ` FROM nodes path_node INDEXED BY nodes_by_name
WHERE path_node.name = ? AND path_node.view_gen = ? AND `
	kindArgs := []any{name, s.viewGen, string(graph.KindParam), string(graph.KindLocal)}

	decls, err := s.scanNameRows(ctx, outlineQuery{
		sql:  base + `path_node.kind NOT IN (?, ?) AND ` + predicate + ` ORDER BY path_node.id`,
		args: append(append([]any{}, kindArgs...), filterArgs...),
	})
	var out []*graph.Node
	for _, n := range decls {
		if accept(n) {
			out = append(out, n)
		}
	}
	if err != nil {
		return out, false, err
	}

	// Bindings are read in ID-ordered pages of limit+1: one sentinel row past
	// the limit tells a capped name from one that fits. Accept runs between
	// pages, with no rows open; a page it thins out is followed by the next.
	page := bindingLimit + 1
	var bindings []*graph.Node
	after := ""
	for len(bindings) <= bindingLimit {
		args := append(append([]any{}, kindArgs...), after)
		args = append(append(args, filterArgs...), page)
		rows, err := s.scanNameRows(ctx, outlineQuery{
			sql:  base + `path_node.kind IN (?, ?) AND path_node.id > ? AND ` + predicate + ` ORDER BY path_node.id LIMIT ?`,
			args: args,
		})
		for _, n := range rows {
			if accept(n) {
				bindings = append(bindings, n)
			}
		}
		if err != nil {
			return append(out, bindings...), false, err
		}
		if len(rows) < page || filter.Accept == nil || rows[len(rows)-1] == nil {
			break
		}
		after = rows[len(rows)-1].ID
	}
	truncated := len(bindings) > bindingLimit
	if truncated {
		bindings = bindings[:bindingLimit]
	}
	return append(out, bindings...), truncated, nil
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
