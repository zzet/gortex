package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// FileReplacement is the new content of a set of files.
type FileReplacement struct {
	// Paths are the files. NodeIDs names further prior nodes to evict with
	// them, and LegacyPaths other spellings their edges were recorded under.
	Paths, NodeIDs, LegacyPaths []string
	// Nodes and Edges are what AddBatch would be given: the files' own rows
	// and every incoming edge that must survive.
	Nodes []*graph.Node
	Edges []*graph.Edge
	// Keep lists those of Edges that enter the files from outside and are
	// known unchanged. Each must target one of Nodes.
	Keep []*graph.Edge
	// Moves take references from other files off nodes that do not come back,
	// before the eviction would delete them.
	Moves []graph.EdgeReindex
	// ClearAliasFence clears FenceRepo's TS alias digest in the same
	// transaction. It is explicit because a single-repo prefix is "".
	ClearAliasFence bool
	FenceRepo       string
	// Target is a file whose committed node change the caller wants reported.
	Target string
}

// ReplaceFiles evicts files and writes their new rows in one transaction, so
// no reader, failed write or crash finds a file without its rows, or with part
// of them. Rows the new content only restates are left in place: an edit costs
// the rows it changed and not the whole file.
//
// A refused eviction that carries the alias fence returns its error; any other
// storage failure panics, as AddBatch does. Either way nothing was written.
func (s *Store) ReplaceFiles(next FileReplacement) (targetChanged bool, err error) {
	paths := uniqueEvictPaths(next.Paths)
	pathsJSON, ok := projectionJSON(paths)
	if len(paths) == 0 || !ok || !slices.ContainsFunc(next.Nodes, func(n *graph.Node) bool {
		return n != nil && n.ID != "" && !graph.IsProxyNode(n)
	}) {
		return false, errors.New("store_sqlite: a file replacement needs files and their nodes")
	}
	var (
		done    eviction
		moved   appliedMoves
		evicted bool
	)
	stats, err := s.addBatchAfterContext(context.Background(), next.Nodes, next.Edges, next.Target, &batchPrelude{
		write: func(ctx context.Context, tx *sql.Tx) error {
			var err error
			if moved, err = s.moveEdgesTx(ctx, tx, next.Moves); err != nil {
				return err
			}
			done, err = s.evictTx(ctx, tx, evictFilesPredicate, pathsJSON, evictThisGeneration, next.ClearAliasFence, next.FenceRepo, next)
			evicted = err == nil
			return err
		},
		committed: func() {
			s.finishMovesLocked(next.Moves, moved)
			s.finishEvictionLocked(done)
		},
	})
	if err != nil && (evicted || !next.ClearAliasFence) {
		panicOnFatal(err)
	}
	return stats.targetNodeChanged, err
}

// appliedMoves is what a committed set of edge moves still has to publish.
type appliedMoves struct {
	stats   sqliteReindexSetStats
	receipt *sqliteReindexReceipt
}

// moveEdgesTx is ReindexEdges inside a caller's transaction that itself
// changes nodes, and so invalidates the analysis on its own.
func (s *Store) moveEdgesTx(ctx context.Context, tx *sql.Tx, moves []graph.EdgeReindex) (done appliedMoves, err error) {
	mutations, err := sqliteReindexMutations(moves)
	if err != nil || len(mutations) == 0 {
		return done, err
	}
	limit := s.sqliteBatchVariableLimitLocked() // cached: the batch probed it before its transaction
	done.receipt = s.prepareSQLiteReindexReceiptTx(tx, moves)
	done.stats, err = s.applySQLiteReindexSetTx(ctx, tx, mutations, &limit, done.receipt, true)
	return done, err
}

func (s *Store) finishMovesLocked(moves []graph.EdgeReindex, done appliedMoves) {
	if done.stats.updatedRows+done.stats.deletedRows+done.stats.insertedRows == 0 {
		return
	}
	for _, m := range moves {
		if m.Edge != nil && graph.IsUnresolvedTarget(m.Edge.To) {
			s.unresolvedInserts.Add(1)
		}
	}
	noteReindexWrites(done.stats)
	s.noteEdgeEndpointRewriteLocked(true)
	s.publishSQLiteReindexReceiptLocked(done.receipt)
}

// replacedRows are the rows of the evicted files a replacement leaves in place.
type replacedRows struct {
	nodes map[string]*graph.Node
	edges []*graph.Edge

	edgesRemoved int
}

// sqliteEdgeSite is an edge's identity without its line.
type sqliteEdgeSite struct{ fromID, toID, kind, filePath string }

func (k sqliteReindexKey) site() sqliteEdgeSite {
	return sqliteEdgeSite{k.fromID, k.toID, k.kind, k.filePath}
}

type storedEdgeRow struct {
	id  int64
	row sqliteReindexRow
}

// replaceOutgoingEdgesTx deletes the edges leaving scopedNodes that the
// replacement does not state, or states with other attributes (AddBatch
// ignores an edge already present, so a stale row has to go first). An edge
// whose call site only moved to another line has its line updated: that
// touches the indexes over line instead of every index of the table.
func (s *Store) replaceOutgoingEdgesTx(ctx context.Context, tx *sql.Tx, scopedNodes string, edgeArgs []any, next []*graph.Edge, kept *replacedRows) error {
	return s.replaceEdgesTx(ctx, tx, `from_id IN (`+scopedNodes+`) AND view_gen = ?`, edgeArgs, nil, next, kept)
}

// replaceDetachedEdgesTx does the same for the edges recorded in the files
// whose source is no node of theirs: a dataflow edge keyed from a call's
// placeholder, or from the stub the placeholder was moved to. The eviction
// goes by node and so misses them.
func (s *Store) replaceDetachedEdgesTx(ctx context.Context, tx *sql.Tx, paths []string, next []*graph.Edge, kept *replacedRows) error {
	pathsJSON, ok := projectionJSON(paths)
	if !ok {
		return errors.New("store_sqlite: invalid replacement paths")
	}
	return s.replaceEdgesTx(ctx, tx, `file_path IN (SELECT value FROM json_each(?)) AND +view_gen = ?`, []any{pathsJSON, s.viewGen},
		func(from string) bool { return strings.Contains(from, graph.UnresolvedMarker) || graph.IsStub(from) }, next, kept)
}

func (s *Store) replaceEdgesTx(ctx context.Context, tx *sql.Tx, where string, whereArgs []any, from func(string) bool, next []*graph.Edge, kept *replacedRows) error {
	// The first statement of an identity is the one INSERT OR IGNORE stores.
	fresh := make(map[sqliteReindexKey]*graph.Edge, len(next))
	for _, e := range next {
		if e == nil || e.FilePath == "" || graph.IsProxyID(e.From) || graph.IsProxyID(e.To) ||
			graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
			continue
		}
		key := sqliteReindexKey{fromID: e.From, toID: e.To, kind: string(e.Kind), filePath: e.FilePath, line: e.Line}
		if _, dup := fresh[key]; !dup {
			fresh[key] = e
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, `+lookupEdgeCols+` FROM edges WHERE `+where, whereArgs...)
	if err != nil {
		return err
	}
	defer rows.Close() //nolint:errcheck // closed explicitly below on success
	var doomed []int64
	gone := make(map[sqliteEdgeSite][]storedEdgeRow)
	for rows.Next() {
		var r storedEdgeRow
		if err := rows.Scan(&r.id, &r.row.key.fromID, &r.row.key.toID, &r.row.key.kind, &r.row.key.filePath, &r.row.key.line,
			&r.row.confidence, &r.row.confidenceLabel, &r.row.origin, &r.row.tier, &r.row.crossRepo,
			&r.row.meta, &r.row.resolveTerminal, &r.row.resolveTerminalReason, &r.row.semanticSource); err != nil {
			return err
		}
		if from != nil && !from(r.row.key.fromID) {
			continue
		}
		e, stated := fresh[r.row.key]
		if !stated {
			gone[r.row.key.site()] = append(gone[r.row.key.site()], r)
			continue
		}
		delete(fresh, r.row.key)
		want, err := sqliteReindexRowForEdge(e)
		if err != nil {
			return err
		}
		if equalSQLiteReindexRows(r.row, want) {
			kept.edges = append(kept.edges, e)
		} else {
			doomed = append(doomed, r.id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	// What is left in fresh has no stored row, so moving a gone row onto its
	// line cannot collide with another.
	added := make(map[sqliteEdgeSite][]*graph.Edge)
	for key, e := range fresh {
		if len(gone[key.site()]) > 0 {
			added[key.site()] = append(added[key.site()], e)
		}
	}
	var moved [][2]int64
	for site, stored := range gone {
		candidates := added[site]
		slices.SortFunc(candidates, func(a, b *graph.Edge) int { return a.Line - b.Line })
		slices.SortFunc(stored, func(a, b storedEdgeRow) int { return a.row.key.line - b.row.key.line })
		for i, r := range stored {
			if i < len(candidates) {
				want, err := sqliteReindexRowForEdge(candidates[i])
				if err != nil {
					return err
				}
				r.row.key.line = want.key.line
				if equalSQLiteReindexRows(r.row, want) {
					moved = append(moved, [2]int64{r.id, int64(want.key.line)})
					kept.edges = append(kept.edges, candidates[i])
					continue
				}
			}
			doomed = append(doomed, r.id)
		}
	}
	if len(doomed) > 0 {
		result, err := execJSON(ctx, tx, `DELETE FROM edges WHERE id IN (SELECT value FROM json_each(?))`, doomed)
		if err != nil {
			return err
		}
		removed, err := countedRows(countEdgeWrite(result, nil))
		if err != nil {
			return err
		}
		kept.edgesRemoved = removed
	}
	if len(moved) > 0 {
		slices.SortFunc(moved, func(a, b [2]int64) int { return int(a[0] - b[0]) })
		if _, err := countEdgeWrite(execJSON(ctx, tx, `UPDATE edges SET line = json_extract(moved.value, '$[1]')
FROM json_each(?) AS moved WHERE edges.id = json_extract(moved.value, '$[0]')`, moved)); err != nil {
			return err
		}
	}
	return nil
}

// keepReplacedNodesTx picks the nodes the replacement re-adds under the same
// identity; the batch's upsert then writes only those that changed. A node
// whose lines alone moved is updated here, which touches no index: the
// upsert states every column and so rewrites every index entry.
//
// The file node always goes, so a replacement always changes its file: that
// change is what an observed point publication reports. Contracts can be
// shared between files and have their own eviction plan.
func (s *Store) keepReplacedNodesTx(ctx context.Context, tx *sql.Tx, nodeScoped string, nodeArgs []any, next []*graph.Node, kept *replacedRows) error {
	fresh := make(map[string]*graph.Node, len(next))
	signed := make(map[string]bool)
	for _, n := range next {
		if n == nil || n.ID == "" || n.Kind == graph.KindFile || n.Kind == graph.KindContract || graph.IsProxyNode(n) {
			continue
		}
		fresh[n.ID] = n
		if promoted, _ := extractPromotedMeta(n.Meta); promoted.cloneSig.Valid {
			signed[n.ID] = true
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, kind, name, qual_name, file_path, repo_prefix, start_line, end_line, start_column, end_column, clone_sig IS NOT NULL
FROM nodes WHERE `+nodeScoped, nodeArgs...)
	if err != nil {
		return err
	}
	defer rows.Close() //nolint:errcheck // closed explicitly below on success
	kept.nodes = make(map[string]*graph.Node)
	var moved [][5]any
	var unsigned []string
	for rows.Next() {
		var (
			id     string
			old    sqliteMutationNodeIdentity
			at     [4]int
			hadSig bool
		)
		if err := rows.Scan(&id, &old.kind, &old.name, &old.qualName, &old.filePath, &old.repoPrefix, &at[0], &at[1], &at[2], &at[3], &hadSig); err != nil {
			return err
		}
		n := fresh[id]
		if n == nil || !old.equalsNode(n) {
			continue
		}
		kept.nodes[id] = n
		if at != [4]int{n.StartLine, n.EndLine, n.StartColumn, n.EndColumn} {
			moved = append(moved, [5]any{id, n.StartLine, n.EndLine, n.StartColumn, n.EndColumn})
		}
		// The upsert keeps a stored signature the fresh node does not state.
		if hadSig && !signed[id] {
			unsigned = append(unsigned, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(moved) > 0 {
		if _, err := countNodeWrite(execJSON(ctx, tx, `UPDATE nodes SET start_line = json_extract(moved.value, '$[1]'),
  end_line = json_extract(moved.value, '$[2]'), start_column = json_extract(moved.value, '$[3]'), end_column = json_extract(moved.value, '$[4]')
FROM json_each(?) AS moved WHERE nodes.id = json_extract(moved.value, '$[0]') AND nodes.view_gen = ?`, moved, s.viewGen)); err != nil {
			return err
		}
	}
	if len(unsigned) > 0 {
		if _, err := countNodeWrite(execJSON(ctx, tx, `UPDATE nodes SET clone_sig = NULL
WHERE id IN (SELECT value FROM json_each(?)) AND view_gen = ?`, unsigned, s.viewGen)); err != nil {
			return err
		}
	}
	return nil
}

// recordReceipt describes the rows left in place as the batch would have
// described writing them: it finds them present and records nothing, but
// every reader of a receipt treats a re-derived file as rewritten.
func (k replacedRows) recordReceipt(delta *sqliteMutationReceiptAccumulator) {
	for _, n := range k.nodes {
		recordSQLiteAddedNode(delta, n)
	}
	for _, e := range k.edges {
		recordSQLiteAddedEdge(delta, e, e.FilePath)
	}
}

func execJSON(ctx context.Context, tx *sql.Tx, query string, payload any, args ...any) (sql.Result, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return tx.ExecContext(ctx, query, append([]any{string(raw)}, args...)...)
}

func countedRows(result sql.Result, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}
