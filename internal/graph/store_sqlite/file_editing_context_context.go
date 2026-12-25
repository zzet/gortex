package store_sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

type editingContextScopeKey struct{}
type editingContextTransaction struct {
	core   *storeCore
	tx     *sql.Tx
	read   *edgeReader
	parent *editingContextTransaction
	budget int
	err    error
}

// WithFileEditingContextReader keeps all full-row bundle reads in one read
// transaction. Selected generations on the same core reuse that transaction,
// avoiding a nested acquisition of SQLite's sole reader connection.
func (s *Store) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	if ctx == nil || s == nil || s.coreless() {
		return graph.ErrFileEditingContextUnsupported
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.db == nil {
		return sql.ErrConnDone
	}
	revision, err := s.PayloadInputRevisionContext(ctx)
	if err != nil {
		return err
	}
	head, _ := ctx.Value(editingContextScopeKey{}).(*editingContextTransaction)
	scope := head
	for scope != nil && scope.core != s.storeCore {
		scope = scope.parent
	}
	owned := scope == nil
	if owned {
		read := s.newEdgeReader()
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		scope = &editingContextTransaction{core: s.storeCore, tx: tx, read: read, parent: head, budget: graph.ContractProjectionRowLimit}
		ctx = context.WithValue(ctx, editingContextScopeKey{}, scope)
	}
	reader := &editingContextSQLReader{ctx: ctx, store: s, scope: scope, nodesByID: make(map[string]*graph.Node), knownIDs: make(map[string]bool)}
	if err := fn(ctx, reader); err != nil {
		return err
	}
	if scope.err != nil {
		return scope.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	after, err := s.PayloadInputRevisionContext(ctx)
	if err != nil {
		return err
	}
	if after != revision {
		return graph.ErrContractProjectionStale
	}
	if owned {
		return scope.tx.Commit()
	}
	return nil
}

// Only the synchronous editing-context reads are exposed; no live store reader
// is embedded, so a new operation cannot silently bypass this transaction.
type editingContextSQLReader struct {
	ctx       context.Context
	store     *Store
	scope     *editingContextTransaction
	nodesByID map[string]*graph.Node
	knownIDs  map[string]bool
}

func (r *editingContextSQLReader) nodes(column string, keys []string) []*graph.Node {
	if r.scope.err != nil {
		return nil
	}
	w := r.store.effectiveWithdrawn()
	var result []*graph.Node
	keys = dedupeNonEmpty(keys)
	for start := 0; start < len(keys); start += lookupChunkSize {
		chunk := keys[start:min(start+lookupChunkSize, len(keys))]
		args := append(toAnyArgs(chunk), r.store.viewGen)
		query := `SELECT ` + lookupNodeCols + ` FROM nodes WHERE ` + column + ` IN (` + inPlaceholders(len(chunk)) + `) AND view_gen=?`
		if w != nil {
			notIn, wArgs := w.notInSQL("repo_prefix")
			query += ` AND ` + notIn
			args = append(args, wArgs...)
		}
		query += ` LIMIT ?`
		args = append(args, r.scope.budget+1)
		rows, err := r.store.contractProjectionNodes(r.ctx, r.scope.tx, query, args, &r.scope.budget)
		if err != nil {
			r.scope.err = err
			return nil
		}
		for _, node := range rows {
			r.nodesByID[node.ID] = node
			r.knownIDs[node.ID] = true
		}
		result = append(result, rows...)
	}
	return result
}
func (r *editingContextSQLReader) GetFileNodes(path string) []*graph.Node {
	return r.nodes("file_path", []string{path})
}
func (r *editingContextSQLReader) GetNodesByIDs(ids []string) map[string]*graph.Node {
	out := make(map[string]*graph.Node)
	var missing []string
	for _, id := range dedupeNonEmpty(ids) {
		if !r.knownIDs[id] {
			missing = append(missing, id)
		}
	}
	rows := r.nodes("id", missing)
	if r.scope.err != nil {
		return nil
	}
	for _, id := range missing {
		r.knownIDs[id] = true
	}
	for _, n := range rows {
		r.nodesByID[n.ID] = n
	}
	for _, id := range ids {
		if n := r.nodesByID[id]; n != nil {
			out[id] = n
		}
	}
	return out
}

func (r *editingContextSQLReader) GetNode(id string) *graph.Node {
	return r.GetNodesByIDs([]string{id})[id]
}

// edges reads the edges of ids at one end, each node's in a fixed order: a caller
// that shows only the first ones must show the same ones whatever index gives
// them. The order is made here, because an ORDER BY takes part in SQLite's choice
// of the index and carries whole rows through a sorter.
func (r *editingContextSQLReader) edges(end edgeEnd, ids []string, order func(a, b editingContextEdge) int) map[string][]*graph.Edge {
	if r.scope.err != nil {
		return nil
	}
	out := make(map[string][]*graph.Edge)
	ids = dedupeNonEmpty(ids)
	for start := 0; start < len(ids); start += lookupChunkSize {
		found, err := r.edgesOf(end, ids[start:min(start+lookupChunkSize, len(ids))])
		if err != nil {
			r.scope.err = err
			return nil
		}
		for id, rows := range found {
			slices.SortFunc(rows, order)
			edges := make([]*graph.Edge, len(rows))
			for i := range rows {
				edges[i] = rows[i].Edge
			}
			out[id] = edges
		}
	}
	return out
}

// editingContextEdge is an edge and its row id, the last part of its order.
type editingContextEdge struct {
	*graph.Edge
	row int64
}

func (r *editingContextSQLReader) edgesOf(end edgeEnd, ids []string) (map[string][]editingContextEdge, error) {
	more := ` LIMIT ?`
	args := []any{r.store.viewGen}
	if w := r.store.effectiveWithdrawn(); w != nil {
		edgeCond, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		more = ` AND ` + edgeCond + more
		args = append(args, wArgs...)
	}
	args = append(args, r.scope.budget+1)
	rows, err := queryEdgesOf(r.ctx, r.scope.tx, r.scope.read, `id, `+lookupEdgeCols, end, ids, more, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	found := make(map[string][]editingContextEdge, len(ids))
	scanner := analysisEdgePageScanner{rows: rows}
	for rows.Next() {
		edge, err := r.scope.read.scan(&scanner)
		if err != nil {
			return nil, err
		}
		if r.scope.budget == 0 {
			return nil, graph.ErrContractProjectionLimit
		}
		r.scope.budget--
		if edge == nil {
			continue
		}
		id := edge.From
		if end == edgesOfTarget {
			id = edge.To
		}
		found[id] = append(found[id], editingContextEdge{edge, scanner.id})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return found, rows.Close()
}
func (r *editingContextSQLReader) GetOutEdges(id string) []*graph.Edge {
	return r.GetOutEdgesByNodeIDs([]string{id})[id]
}
func (r *editingContextSQLReader) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return r.edges(edgesOfSource, ids, func(a, b editingContextEdge) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.row, b.row))
	})
}
func (r *editingContextSQLReader) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return r.edges(edgesOfTarget, ids, func(a, b editingContextEdge) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.row, b.row))
	})
}
