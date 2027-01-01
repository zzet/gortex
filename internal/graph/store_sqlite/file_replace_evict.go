package store_sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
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
	// Retirements is RepoRetirements from before Edges were read. When a
	// repository was cleared since, Retired is called before anything is
	// written and takes the links in Edges off it.
	Retirements uint64
	Retired     func(cleared func(repo string) bool)
}

// ReplaceFiles evicts files and writes their new rows in one transaction, so
// no reader, failed write or crash finds a file without its rows, or with part
// of them. Rows the new content only restates are left in place: an edit costs
// the rows it changed and not the whole file. The links the git history gives a
// file (co_change) are about its path: they stay, in both directions, while the
// file itself comes back.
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
		locked: func() {
			if next.Retired == nil {
				return
			}
			if cleared := s.repoRetiredSinceLocked(next.Retirements); cleared != nil {
				next.Retired(cleared)
			}
		},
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
	// standing are the unresolved ones among edges that other files record and
	// that the replacement restates exactly as stored.
	standing map[*graph.Edge]struct{}

	edgesRemoved int
}

// replaceOutgoingEdgesTx brings the edges leaving scopedNodes to what the
// replacement states and leaves the equal ones alone (AddBatch ignores an edge
// already present, so a stale row has to change here). An edge whose call site
// only moved to another line has its line updated: that touches the indexes
// over line instead of every index of the table.
func (s *Store) replaceOutgoingEdgesTx(ctx context.Context, tx *sql.Tx, paths []string, scopedNodes string, edgeArgs []any, next FileReplacement, kept *replacedRows) error {
	var gone map[string]struct{} // built for the first co_change edge
	stays := func(id string) bool {
		if gone == nil {
			gone = make(map[string]struct{}, len(paths)+len(next.NodeIDs))
			for _, id := range slices.Concat(paths, next.NodeIDs) {
				gone[id] = struct{}{}
			}
			for _, id := range next.returningFiles() {
				delete(gone, id)
			}
		}
		_, is := gone[id]
		return !is
	}
	return s.replaceEdgesTx(ctx, tx, paths, outgoingEdges(scopedNodes), edgeArgs, func(key sqliteReindexKey) bool {
		return key.kind != string(graph.EdgeCoChange) || !stays(key.fromID) || !stays(key.toID)
	}, next.Edges, kept)
}

// outgoingEdges selects the edges whose source is one of scopedNodes.
func outgoingEdges(scopedNodes string) string {
	return edgesByFromHint + ` WHERE from_key IN (SELECT key FROM symbol_ids WHERE text IN (` + scopedNodes + `)) AND view_gen = ?`
}

// returningFiles names the files whose own nodes the replacement re-adds.
func (r FileReplacement) returningFiles() []string {
	var ids []string
	for _, n := range r.Nodes {
		if n != nil && n.Kind == graph.KindFile && n.ID != "" {
			ids = append(ids, n.ID)
		}
	}
	return ids
}

// replaceDetachedEdgesTx does the same for the edges recorded in the files
// whose source is no node of theirs: a dataflow edge that starts at a symbol of
// another file, or at a call's placeholder or the stub it was moved to. The
// eviction goes by node and so misses them. ownNodes selects the files' nodes;
// what leaves those is replaceOutgoingEdgesTx's. Any other edge recorded here
// can belong to a pass that would not write it again.
func (s *Store) replaceDetachedEdgesTx(ctx context.Context, tx *sql.Tx, paths []string, ownNodes string, ownArgs []any, next []*graph.Edge, kept *replacedRows) error {
	pathsJSON, ok := projectionJSON(paths)
	if !ok {
		return errors.New("store_sqlite: invalid replacement paths")
	}
	return s.replaceEdgesTx(ctx, tx, paths, detachedEdges(ownNodes),
		append([]any{pathsJSON, s.viewGen}, ownArgs...), func(key sqliteReindexKey) bool {
			return graph.IsDataflowKind(graph.EdgeKind(key.kind)) || graph.DetachedEdgeSource(key.fromID)
		}, next, kept)
}

// detachedEdges selects the edges recorded in files whose source is none of ownNodes.
func detachedEdges(ownNodes string) string {
	return edgesByFileHint + `
 WHERE file_key IN (SELECT key FROM edge_paths WHERE text IN (SELECT value FROM json_each(?))) AND view_gen = ?
   AND from_key NOT IN (SELECT key FROM symbol_ids WHERE text IN (` + ownNodes + `))`
}

// replacedEdgesSQL reads the stored edges that which, the rest of the statement, selects.
func replacedEdgesSQL(which string) string {
	return `SELECT id, ` + edgeIdentityTexts + `, confidence, confidence_label, origin, tier, cross_repo,
       meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges` + which
}

func (s *Store) replaceEdgesTx(ctx context.Context, tx *sql.Tx, paths []string, which string, whichArgs []any, wanted func(sqliteReindexKey) bool, next []*graph.Edge, kept *replacedRows) error {
	rows, err := readIndexed(replacedEdgesSQL(which), func(query string) (*sql.Rows, error) {
		return tx.QueryContext(ctx, query, whichArgs...)
	})
	if err != nil {
		return err
	}
	defer rows.Close() //nolint:errcheck // closed explicitly below on success
	groups := make(map[edgeGroupKey]*edgeGroup)
	for rows.Next() {
		var (
			id int64
			r  sqliteReindexRow
		)
		if err := rows.Scan(&id, &r.key.fromID, &r.key.toID, &r.key.kind, &r.key.filePath, &r.key.line,
			&r.confidence, &r.confidenceLabel, &r.origin, &r.tier, &r.crossRepo,
			&r.meta, &r.resolveTerminal, &r.resolveTerminalReason, &r.semanticSource); err != nil {
			return err
		}
		if wanted != nil && !wanted(r.key) {
			continue
		}
		key := r.key.group()
		g := groups[key]
		if g == nil {
			g = &edgeGroup{}
			groups[key] = g
		}
		g.stored = append(g.stored, storedEdgeRow{id: id, row: r})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	stated := make(map[sqliteReindexKey]struct{}, len(next))
	for _, e := range next {
		if e == nil || e.FilePath == "" || graph.IsProxyID(e.From) || graph.IsProxyID(e.To) ||
			graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
			continue
		}
		key := sqliteReindexKey{fromID: e.From, toID: e.To, kind: string(e.Kind), filePath: e.FilePath, line: e.Line}
		g := groups[key.group()]
		if g == nil {
			continue // nothing stored to reuse: the batch adds it
		}
		// The first statement of an identity is the one INSERT OR IGNORE stores.
		if _, dup := stated[key]; dup {
			continue
		}
		stated[key] = struct{}{}
		row, err := sqliteReindexRowForEdge(e)
		if err != nil {
			return err
		}
		g.next = append(g.next, row)
	}

	var write edgeRowWrites
	for key, g := range groups {
		slices.SortFunc(g.stored, func(a, b storedEdgeRow) int { return cmp.Compare(a.id, b.id) })
		into := g.assign()
		foreign := !slices.Contains(paths, key.filePath)
		taken := make([]bool, len(g.stored))
		for i, at := range into {
			if at < 0 {
				continue
			}
			taken[at] = true
			kept.edges = append(kept.edges, g.next[i].receiptEdge)
			if foreign && graph.IsUnresolvedTarget(g.next[i].key.toID) &&
				slices.ContainsFunc(g.stored, func(r storedEdgeRow) bool { return equalSQLiteReindexRows(r.row, g.next[i]) }) {
				if kept.standing == nil {
					kept.standing = make(map[*graph.Edge]struct{})
				}
				kept.standing[g.next[i].receiptEdge] = struct{}{}
			}
			write.put(g.stored[at], g.next[i], stated)
		}
		for at, r := range g.stored {
			if !taken[at] {
				write.doomed = append(write.doomed, r.id)
				kept.edgesRemoved++
			}
		}
	}
	return write.apply(ctx, tx, s.viewGen)
}

// edgeGroupKey names the edges of one kind that one file records from one
// source. Many readers take edges in row id order and keep the first they see,
// so within a group the ids must follow the order the file states them in, as
// they do when a file's rows are all deleted and added again.
type edgeGroupKey struct{ fromID, kind, filePath string }

func (k sqliteReindexKey) group() edgeGroupKey {
	return edgeGroupKey{k.fromID, k.kind, k.filePath}
}

type storedEdgeRow struct {
	id  int64
	row sqliteReindexRow
}

type edgeGroup struct {
	stored []storedEdgeRow    // by id
	next   []sqliteReindexRow // as stated
}

// assign picks the stored row each stated edge goes into, or -1 for one the
// batch appends. An edge keeps its own row, or takes the row of one that stood
// in its place; the rest of the group moves over only when an edge was put in
// front of others or edges changed places.
func (g *edgeGroup) assign() []int {
	into := make([]int, len(g.next))
	taken := make([]bool, len(g.stored))
	byKey := make(map[sqliteReindexKey]int, len(g.stored))
	for at, r := range g.stored {
		byKey[r.row.key] = at
	}
	missing := 0
	for i, n := range g.next {
		into[i] = -1
		if at, ok := byKey[n.key]; ok {
			into[i], taken[at] = at, true
		} else {
			missing++
		}
	}
	bySite := make([]int, 0, len(g.stored)-len(g.next)+missing)
	for at := range g.stored {
		if !taken[at] {
			bySite = append(bySite, at)
		}
	}
	slices.SortStableFunc(bySite, func(a, b int) int { return g.stored[a].row.key.line - g.stored[b].row.key.line })
	take := func(i int, fits func(at int) bool) {
		for k, at := range bySite {
			if fits(at) {
				into[i] = at
				bySite = slices.Delete(bySite, k, k+1)
				missing--
				return
			}
		}
	}
	if missing > 0 && len(bySite) > 0 { // the same edge on another line
		for i, n := range g.next {
			if into[i] < 0 {
				take(i, func(at int) bool { return g.stored[at].row.key.toID == n.key.toID })
			}
		}
	}
	if missing > 0 && len(bySite) > 0 { // another edge in the same place
		var lines []int // stored lines of the edges settled so far
		for i := range g.next {
			if into[i] >= 0 {
				lines = append(lines, g.stored[into[i]].row.key.line)
			}
		}
		slices.Sort(lines)
		before := 0
		for i := range g.next {
			if into[i] >= 0 {
				before++
				continue
			}
			take(i, func(at int) bool {
				line := g.stored[at].row.key.line
				least, _ := slices.BinarySearch(lines, line)
				most, _ := slices.BinarySearch(lines, line+1)
				return least <= before && before <= most
			})
		}
	}
	if g.ordered(into) {
		return into
	}

	// Lay the edges out again from the front, leaving each where it is while
	// the rows ahead of it can hold the edges that belong there.
	first, waiting := 0, 0
	place := func(i int) {
		for ; waiting > 0 && first < len(g.stored); waiting-- {
			into[i-waiting] = first
			first++
		}
	}
	for i, at := range into {
		into[i] = -1
		if at < first+waiting {
			waiting++
			continue
		}
		place(i)
		into[i], first = at, at+1
	}
	place(len(into))
	return into
}

// ordered reports whether the rows read in id order as the edges are stated.
// The stored rows may not have done so before this edit: a whole index, or a
// resolver pass that binds an edge again, can append a row after its
// neighbours. The first save lays such a group out as the file states it.
func (g *edgeGroup) ordered(into []int) bool {
	for i := 1; i < len(into); i++ {
		a, b := into[i-1], into[i]
		if b < 0 {
			continue
		}
		if a < 0 || a > b {
			return false
		}
	}
	return true
}

// edgeRowWrites collects the statements that bring stored rows to stated
// edges. Deletes run first, so no write meets a key another row still holds.
type edgeRowWrites struct {
	doomed  []int64
	moved   [][2]int64 // id, line
	updated []storedEdgeRow
	stale   []sqliteReindexRow // what updated rows hold now
	added   []storedEdgeRow
}

func (w *edgeRowWrites) put(old storedEdgeRow, next sqliteReindexRow, stated map[sqliteReindexKey]struct{}) {
	if equalSQLiteReindexRows(old.row, next) {
		return
	}
	if old.row.key != next.key {
		if _, elsewhere := stated[old.row.key]; elsewhere {
			w.doomed = append(w.doomed, old.id)
			w.added = append(w.added, storedEdgeRow{old.id, next})
			return
		}
		atLine := old.row
		atLine.key.line = next.key.line
		if equalSQLiteReindexRows(atLine, next) {
			w.moved = append(w.moved, [2]int64{old.id, int64(next.key.line)})
			return
		}
	}
	w.updated = append(w.updated, storedEdgeRow{old.id, next})
	w.stale = append(w.stale, old.row)
}

// moveEdgeLineSQL runs once per moved row. Joined with a list of the moved rows,
// the update left the order to SQLite, and statistics measured while the store
// held only a few edges made it read the whole list once for every edge there is.
const moveEdgeLineSQL = `UPDATE edges SET line = ? WHERE id = ?`

func (w *edgeRowWrites) apply(ctx context.Context, tx *sql.Tx, viewGen int64) error {
	if len(w.doomed) > 0 {
		slices.Sort(w.doomed)
		if _, err := countEdgeWrite(execJSON(ctx, tx, `DELETE FROM edges WHERE id IN (SELECT value FROM json_each(?))`, w.doomed)); err != nil {
			return err
		}
	}
	if len(w.moved) > 0 {
		slices.SortFunc(w.moved, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
		stmt, err := tx.PrepareContext(ctx, moveEdgeLineSQL)
		if err != nil {
			return err
		}
		defer stmt.Close() //nolint:errcheck // the transaction reports what matters
		for _, m := range w.moved {
			if _, err := countEdgeWrite(stmt.ExecContext(ctx, m[1], m[0])); err != nil {
				return err
			}
		}
	}
	texts := newEdgeTexts()
	for i, u := range w.updated {
		texts.symbols.add(w.stale[i].key.toID)
		texts.symbols.add(u.row.key.toID)
	}
	for _, a := range w.added {
		texts.add(a.row.key.fromID, a.row.key.toID, a.row.key.filePath)
	}
	keys, err := texts.intern(ctx, tx, false)
	if err != nil {
		return err
	}
	for i, u := range w.updated {
		// SQLite rewrites the indexes over every column a statement names, so
		// it names only those that changed.
		var set []string
		var args []any
		was, err := edgeRowColumns(w.stale[i], keys)
		if err != nil {
			return err
		}
		now, err := edgeRowColumns(u.row, keys)
		if err != nil {
			return err
		}
		for c, column := range edgeReplaceColumns {
			if !reflect.DeepEqual(was[c], now[c]) {
				set = append(set, column+" = ?")
				args = append(args, now[c])
			}
		}
		if _, err := countEdgeWrite(tx.ExecContext(ctx, `UPDATE edges SET `+strings.Join(set, ", ")+` WHERE id = ?`, append(args, u.id)...)); err != nil {
			return err
		}
	}
	for _, a := range w.added {
		from, _, file, err := keys.ofTexts(a.row.key.fromID, a.row.key.toID, a.row.key.filePath)
		if err != nil {
			return err
		}
		columns, err := edgeRowColumns(a.row, keys)
		if err != nil {
			return err
		}
		args := append([]any{a.id, viewGen, from, a.row.key.kind, file}, columns...)
		if _, err := countEdgeWrite(tx.ExecContext(ctx, `INSERT INTO edges (id, `+viewGenColumnName+`, from_key, kind, file_key, `+
			strings.Join(edgeReplaceColumns, ", ")+`) VALUES (`+inPlaceholders(len(args))+`)`, args...)); err != nil {
			return err
		}
	}
	return nil
}

// edgeReplaceColumns are the columns that can differ within an edgeGroup.
var edgeReplaceColumns = []string{
	"to_key", "is_unresolved", "line", "confidence", "confidence_label", "origin", "tier", "cross_repo",
	"meta", "resolve_terminal", "resolve_terminal_reason", "semantic_source",
}

func edgeRowColumns(r sqliteReindexRow, keys edgeKeys) ([]any, error) {
	to, err := keys.symbols.of(r.key.toID)
	return []any{
		to, unresolvedFlag(r.key.toID), r.key.line, r.confidence, r.confidenceLabel, r.origin, r.tier, r.crossRepo,
		r.meta, r.resolveTerminal, r.resolveTerminalReason, r.semanticSource,
	}, err
}

// moveNodeLinesSQL runs once per moved node, for the reason moveEdgeLineSQL does.
const moveNodeLinesSQL = `UPDATE nodes SET start_line = ?, end_line = ?, start_column = ?, end_column = ? WHERE id = ? AND view_gen = ?`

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
	var moved []*graph.Node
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
			moved = append(moved, n)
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
		stmt, err := tx.PrepareContext(ctx, moveNodeLinesSQL)
		if err != nil {
			return err
		}
		defer stmt.Close() //nolint:errcheck // the transaction reports what matters
		for _, n := range moved {
			if _, err := countNodeWrite(stmt.ExecContext(ctx, n.StartLine, n.EndLine, n.StartColumn, n.EndColumn, n.ID, s.viewGen)); err != nil {
				return err
			}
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
// every reader of a receipt treats a re-derived file as rewritten. A standing
// edge is the exception: its file was not re-derived, so an unresolved target
// it had before is no reason to resolve that whole file again. A definition
// the replacement adds binds it by name.
func (k replacedRows) recordReceipt(delta *sqliteMutationReceiptAccumulator) {
	for _, n := range k.nodes {
		recordSQLiteAddedNode(delta, n)
	}
	for _, e := range k.edges {
		if _, ok := k.standing[e]; ok {
			describeSQLiteEdge(delta, e, e.FilePath)
			continue
		}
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
