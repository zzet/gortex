package store_sqlite

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.BindingCappedNameReader = (*Store)(nil)

// maxBindingPage bounds one filtered binding page read.
const maxBindingPage = 4096

// FindNodesByNameBindingCapped reads every declaration with this exact name
// and at most bindingLimit parameters and locals, lowest IDs first. The kind
// test, the scope, the path prefixes and the binding LIMIT all run on the
// name index, so bindings beyond the limit are never read as rows.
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
	queries := s.bindingCappedNameQueries(name, scope, filter.PathPrefixes)

	decls, err := s.scanNameRows(ctx, queries.decls)
	var out []*graph.Node
	for _, n := range decls {
		if accept(n) {
			out = append(out, n)
		}
	}
	if err != nil {
		return out, false, err
	}

	// Bindings are read in ID-ordered pages, the first of limit+1: one
	// sentinel row past the limit tells a capped name from one that fits.
	// Accept runs between pages, with no rows open; a page it thins out is
	// followed by the next, twice as large, so a filter that rejects most
	// bindings costs a few reads rather than one per limit+1 rows.
	page := bindingLimit + 1
	var bindings []*graph.Node
	after := ""
	for len(bindings) <= bindingLimit {
		rows, err := s.scanNameRows(ctx, queries.bindingPage(after, page))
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
		page = max(page, min(page*2, maxBindingPage))
	}
	truncated := len(bindings) > bindingLimit
	if truncated {
		bindings = bindings[:bindingLimit]
	}
	return append(out, bindings...), truncated, nil
}

// bindingCappedNameQueries are the capped read's statements: every
// declaration, and one ID-ordered page of bindings after a given ID.
type bindingCappedNameQueries struct {
	decls       outlineQuery
	bindingPage func(after string, limit int) outlineQuery
}

func (s *Store) bindingCappedNameQueries(name string, scope graph.NodeScope, pathPrefixes []string) bindingCappedNameQueries {
	// symbolPathPredicate names its table path_node.
	predicate, filterArgs := outlineScopePredicate(scope, "path_node")
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("path_node.repo_prefix")
		predicate += ` AND ` + notIn
		filterArgs = append(filterArgs, wArgs...)
	}
	if len(pathPrefixes) > 0 {
		pathPredicate, pathArgs := symbolPathPredicate(pathPrefixes)
		predicate += ` AND (` + pathPredicate + `)`
		filterArgs = append(filterArgs, pathArgs...)
	}
	// IDs are chosen on the covering name index and rows fetched by key: a
	// row-returning scan of the name index reads the table row of every
	// same-named entry, the thousands of skipped bindings included (30 ms
	// for err here, against 2 ms this way). The index carries every column
	// the scope and path predicates read, workspace_id and project_id
	// included, so a workspace- or project-scoped step stays index-only too.
	selectIDs := func(kind string) string {
		return `SELECT path_node.id FROM nodes path_node INDEXED BY nodes_by_name
WHERE path_node.name = ? AND path_node.view_gen = ? AND path_node.kind ` + kind + ` AND ` + predicate
	}
	fetch := func(ids string) string {
		return `SELECT ` + qualifiedNodeColumns("n", lookupNodeCols) + ` FROM nodes n
WHERE n.view_gen = ? AND n.id IN (` + ids + `) ORDER BY n.id`
	}
	kindArgs := []any{s.viewGen, name, s.viewGen, string(graph.KindParam), string(graph.KindLocal)}
	return bindingCappedNameQueries{
		decls: outlineQuery{
			sql:  fetch(selectIDs(`NOT IN (?, ?)`)),
			args: append(append([]any{}, kindArgs...), filterArgs...),
		},
		bindingPage: func(after string, limit int) outlineQuery {
			args := append(append([]any{}, kindArgs...), after)
			args = append(append(args, filterArgs...), limit)
			return outlineQuery{
				sql:  fetch(selectIDs(`IN (?, ?) AND path_node.id > ?`) + ` ORDER BY path_node.id LIMIT ?`),
				args: args,
			}
		},
	}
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
