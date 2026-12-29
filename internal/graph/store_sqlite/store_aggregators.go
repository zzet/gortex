package store_sqlite

import (
	"context"
	"database/sql"
	"iter"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
)

// This file implements the trivial SQL aggregator / scanner optional
// capability interfaces from graph.Store. Each method pushes its
// GROUP BY / WHERE / COUNT into SQLite so the planner drives it through
// the schema's secondary indexes, returning only the aggregate rows
// instead of materialising the whole node / edge table Go-side.
//
// Conventions shared across these methods:
//   - Empty / nil input returns nil (parity with the in-memory store).
//   - Input id / kind slices are deduped before they reach the IN-list.
//   - Large IN-lists are chunked by lookupChunkSize.
//   - agg-prefixed helpers are local to this file.
//   - Every query binds the handle's payload view generation. Correlated
//     subqueries bind it INSIDE the subquery, because that is where the rows
//     they count come from; endpoint JOINs pair the two sides' generations so
//     a node from another generation can neither attribute nor authorise an
//     edge here.

var (
	_ graph.InEdgeCounter            = (*Store)(nil)
	_ graph.NodeIDsByKinds           = (*Store)(nil)
	_ graph.EdgeKindCounter          = (*Store)(nil)
	_ graph.NodeDegreeByKinds        = (*Store)(nil)
	_ graph.NodesInFilesByKindFinder = (*Store)(nil)
	_ graph.FileImportAggregator     = (*Store)(nil)
	_ graph.InDegreeForNodes         = (*Store)(nil)
	_ graph.CrossRepoEdgeAggregator  = (*Store)(nil)
	_ graph.FileImporters            = (*Store)(nil)
	_ graph.FileSymbolNamesByPaths   = (*Store)(nil)
	_ graph.EdgesByKindsScanner      = (*Store)(nil)
	_ graph.NodesByKindsScanner      = (*Store)(nil)
	_ graph.EdgeAdjacencyForKinds    = (*Store)(nil)
	_ graph.NodeDegreeAggregator     = (*Store)(nil)
	_ graph.NodeFanAggregator        = (*Store)(nil)
)

// aggDedupeEdgeKinds drops empties and duplicates from an edge-kind
// slice, preserving first-seen order; returns the kinds widened to the
// []any an IN-list binds.
func aggDedupeEdgeKinds(kinds []graph.EdgeKind) (uniq []graph.EdgeKind, args []any) {
	seen := make(map[graph.EdgeKind]struct{}, len(kinds))
	for _, k := range kinds {
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		uniq = append(uniq, k)
		args = append(args, string(k))
	}
	return uniq, args
}

// aggDedupeNodeKinds is the node-kind twin of aggDedupeEdgeKinds.
func aggDedupeNodeKinds(kinds []graph.NodeKind) (uniq []graph.NodeKind, args []any) {
	seen := make(map[graph.NodeKind]struct{}, len(kinds))
	for _, k := range kinds {
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		uniq = append(uniq, k)
		args = append(args, string(k))
	}
	return uniq, args
}

// InEdgeCountsByKind returns per-target incoming-edge counts for the
// supplied edge kinds, grouped server-side via edges_by_to.
func (s *Store) InEdgeCountsByKind(kinds []graph.EdgeKind) map[string]int {
	_, args := aggDedupeEdgeKinds(kinds)
	if len(args) == 0 {
		return nil
	}
	q := `SELECT ` + edgeToText + `, COUNT(*) FROM edges WHERE kind IN (` + inPlaceholders(len(args)) + `) AND view_gen = ?`
	qArgs := append(args, s.viewGen)
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		q += ` AND ` + edgePred
		qArgs = append(qArgs, wArgs...)
	}
	q += ` GROUP BY to_key`
	rows, err := s.db.Query(q, qArgs...)
	panicOnFatal(err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return nil
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var id string
		var n int
		panicOnFatal(rows.Scan(&id, &n))
		out[id] = n
	}
	panicOnFatal(rows.Err())
	return out
}

// NodeIDsByKinds returns the deduplicated IDs of every node whose kind
// is in the supplied set.
func (s *Store) NodeIDsByKinds(kinds []graph.NodeKind) []string {
	ctx := s.readContext()
	_, args := aggDedupeNodeKinds(kinds)
	if len(args) == 0 {
		return nil
	}
	q := `SELECT id FROM nodes WHERE kind IN (` + inPlaceholders(len(args)) + `) AND view_gen = ?`
	qArgs := append(args, s.viewGen)
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		q += ` AND ` + notIn
		qArgs = append(qArgs, wArgs...)
	}
	q += ` ORDER BY id`
	rows, err := s.db.QueryContext(ctx, q, qArgs...)
	analysisProjectionReadError(ctx, err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		analysisProjectionReadError(ctx, rows.Scan(&id))
		out = append(out, id)
	}
	analysisProjectionReadError(ctx, rows.Err())
	return out
}

// EdgeKindCounts returns one entry per distinct edge kind with its
// occurrence count across the whole graph.
func (s *Store) EdgeKindCounts() map[graph.EdgeKind]int {
	q := `SELECT kind, COUNT(*) FROM edges WHERE view_gen = ?`
	qArgs := []any{s.viewGen}
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		q += ` AND ` + edgePred
		qArgs = append(qArgs, wArgs...)
	}
	q += ` GROUP BY kind`
	rows, err := s.db.Query(q, qArgs...)
	panicOnFatal(err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return nil
	}
	defer rows.Close()
	out := make(map[graph.EdgeKind]int)
	for rows.Next() {
		var kind string
		var n int
		panicOnFatal(rows.Scan(&kind, &n))
		out[graph.EdgeKind(kind)] = n
	}
	panicOnFatal(rows.Err())
	return out
}

// NodeDegreeByKinds returns total in/out degree for every node whose
// kind is in the set (optionally under pathPrefix); UsageInCount is
// always 0 for this capability.
func (s *Store) NodeDegreeByKinds(kinds []graph.NodeKind, pathPrefix string) []graph.NodeDegreeRow {
	_, kindArgs := aggDedupeNodeKinds(kinds)
	if len(kindArgs) == 0 {
		return nil
	}
	w := s.effectiveWithdrawn()
	var inPred, outPred string
	var inWArgs, outWArgs []any
	if w != nil {
		inPred, inWArgs = w.edgeEndpointKeyNotWithdrawnSQL("e.from_key")
		inPred = " AND " + inPred
		outPred, outWArgs = w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		outPred = " AND " + outPred
	}
	// Bind order follows placeholder order: the two degree subqueries, then
	// the kind IN-list, then the node-side generation, then the path prefix.
	args := []any{s.viewGen}
	args = append(args, inWArgs...)
	args = append(args, s.viewGen)
	args = append(args, outWArgs...)
	args = append(args, kindArgs...)
	args = append(args, s.viewGen)
	q := `SELECT n.id,
		(SELECT COUNT(*) FROM edges e WHERE e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = ?` + inPred + `) AS in_count,
		(SELECT COUNT(*) FROM edges e WHERE e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = ?` + outPred + `) AS out_count
	FROM nodes n
	WHERE n.kind IN (` + inPlaceholders(len(kindArgs)) + `) AND n.view_gen = ?`
	if w != nil {
		notIn, wArgs := w.notInSQL("n.repo_prefix")
		q += ` AND ` + notIn
		args = append(args, wArgs...)
	}
	if pathPrefix != "" {
		pred, pargs := pathPrefixPredicate("n.file_path", pathPrefix)
		q += ` AND ` + pred
		args = append(args, pargs...)
	}
	q += ` ORDER BY n.id`
	rows, err := s.db.Query(q, args...)
	panicOnFatal(err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return nil
	}
	defer rows.Close()
	var out []graph.NodeDegreeRow
	for rows.Next() {
		var r graph.NodeDegreeRow
		panicOnFatal(rows.Scan(&r.NodeID, &r.InCount, &r.OutCount))
		out = append(out, r)
	}
	panicOnFatal(rows.Err())
	return out
}

// pathPrefixPredicate returns a WHERE predicate (and its args) matching
// column against every store spelling of a path prefix — the '/'-joined
// form and the repo-prefixed native form (see graphpath.PrefixForms).
// The column itself cannot be normalized without defeating its index.
func pathPrefixPredicate(column, pathPrefix string) (string, []any) {
	forms := graphpath.PrefixForms(pathPrefix)
	ors := make([]string, len(forms))
	args := make([]any, len(forms))
	for i, form := range forms {
		ors[i] = column + ` LIKE ? ESCAPE '\'`
		args[i] = escapeLikePattern(form) + "%"
	}
	return "(" + strings.Join(ors, " OR ") + ")", args
}

// nodesInFilesByKindQuery builds the per-chunk projection SQL. Pure string
// assembly (no I/O) so the plan-lock test can EXPLAIN the exact query the
// store executes (store_bfs.go precedent).
//
// The kind predicate is written +kind to disqualify nodes_by_kind. A
// stats-blind planner (any store before its first ANALYZE) costs the two
// candidate indexes by IN-probe count alone, and the kind list is always
// shorter than the file list — measured on a 480k-node workspace it served
// this projection by walking whole kind ranges (~117k index entries, one
// main-table B-tree seek each) per call instead of ~50-row file probes. The
// unary + keeps nodes_by_file the only eligible index without INDEXED BY's
// hard error while a bulk-load window has the droppable indexes off. The
// former ORDER BY id forced a temp B-tree per chunk; callers get a Go-side
// sort instead.
func nodesInFilesByKindQuery(files, kinds int) string {
	return `SELECT ` + lookupNodeCols + ` FROM nodes WHERE file_path IN (` +
		inPlaceholders(files) + `) AND +kind IN (` + inPlaceholders(kinds) + `) AND view_gen = ?`
}

// NodesInFilesByKind returns every node living in one of the supplied
// files whose kind is in the supplied set, ID-sorted.
func (s *Store) NodesInFilesByKind(files []string, kinds []graph.NodeKind) []*graph.Node {
	var out []*graph.Node
	for _, nodes := range s.NodesInFilesByKindSeq(files, kinds) {
		out = append(out, nodes...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// NodesInFilesByKindSeq streams the same projection grouped per file, in
// the caller's (deduped) file order, without materialising the cross-file
// slice. Each yielded group is ID-sorted; files with no matching node yield
// nothing, so callers that cache negative results track the yielded set
// against their request themselves.
func (s *Store) NodesInFilesByKindSeq(files []string, kinds []graph.NodeKind) iter.Seq2[string, []*graph.Node] {
	uniqFiles := dedupeNonEmpty(files)
	_, kindArgs := aggDedupeNodeKinds(kinds)
	return func(yield func(string, []*graph.Node) bool) {
		if len(uniqFiles) == 0 || len(kindArgs) == 0 {
			return
		}
		for i := 0; i < len(uniqFiles); i += lookupChunkSize {
			end := minInt(i+lookupChunkSize, len(uniqFiles))
			chunk := uniqFiles[i:end]
			args := append(toAnyArgs(chunk), kindArgs...)
			args = append(args, s.viewGen)
			byFile := make(map[string][]*graph.Node, len(chunk))
			for _, n := range s.queryNodesSQL(nodesInFilesByKindQuery(len(chunk), len(kindArgs)), args...) {
				byFile[n.FilePath] = append(byFile[n.FilePath], n)
			}
			for _, file := range chunk {
				nodes := byFile[file]
				if len(nodes) == 0 {
					continue
				}
				sort.Slice(nodes, func(a, b int) bool { return nodes[a].ID < nodes[b].ID })
				if !yield(file, nodes) {
					return
				}
			}
		}
	}
}

// FileImportCounts returns per-target-file incoming-import counts. A
// nil scope counts every import edge; a non-nil scope bounds counts to
// edges whose target node ID lies in the slice (empty non-nil => nil).
func (s *Store) FileImportCounts(scope []string) []graph.FileImportCountRow {
	if scope != nil && len(scope) == 0 {
		return nil
	}
	base := `SELECT COALESCE(NULLIF(n.file_path, ''), n.id) AS path, COUNT(*) AS cnt
		FROM edges e CROSS JOIN nodes n ON n.id = (SELECT text FROM symbol_ids WHERE key = e.to_key) AND n.view_gen = e.view_gen
		WHERE e.kind = ? AND e.view_gen = ?`
	args := []any{string(graph.EdgeImports), s.viewGen}
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, nArgs := w.notInSQL("n.repo_prefix")
		fromPred, fArgs := w.edgeEndpointKeyNotWithdrawnSQL("e.from_key")
		base += ` AND ` + notIn + ` AND ` + fromPred
		args = append(args, nArgs...)
		args = append(args, fArgs...)
	}
	fileToCount := make(map[string]int)
	if scope == nil {
		q := base + ` GROUP BY path`
		aggScanImportCounts(s, q, args, fileToCount)
	} else {
		uniq := dedupeNonEmpty(scope)
		if len(uniq) == 0 {
			return nil
		}
		for i := 0; i < len(uniq); i += lookupChunkSize {
			end := minInt(i+lookupChunkSize, len(uniq))
			chunk := uniq[i:end]
			q := base + ` AND e.to_key IN ` + symbolKeysSQL(len(chunk)) + ` GROUP BY path`
			aggScanImportCounts(s, q, append(append([]any(nil), args...), toAnyArgs(chunk)...), fileToCount)
		}
	}
	if len(fileToCount) == 0 {
		return nil
	}
	out := make([]graph.FileImportCountRow, 0, len(fileToCount))
	for path, cnt := range fileToCount {
		out = append(out, graph.FileImportCountRow{FilePath: path, Count: cnt})
	}
	return out
}

// aggScanImportCounts runs an import-count query and folds the (path,
// count) rows into the accumulator (chunked scopes can revisit a path).
func aggScanImportCounts(s *Store, q string, args []any, acc map[string]int) {
	rows, err := s.db.Query(q, args...)
	panicOnFatal(err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		var cnt int
		panicOnFatal(rows.Scan(&path, &cnt))
		acc[path] += cnt
	}
	panicOnFatal(rows.Err())
}

// InDegreeForNodes returns total incoming-edge counts (any kind) for
// the supplied node id set.
func (s *Store) InDegreeForNodes(ids []string) map[string]int {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	w := s.effectiveWithdrawn()
	out := make(map[string]int)
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		q := `SELECT ` + edgeToText + `, COUNT(*) FROM edges WHERE to_key IN ` +
			symbolKeysSQL(len(chunk)) + ` AND view_gen = ?`
		args := append(toAnyArgs(chunk), s.viewGen)
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
			q += ` AND ` + edgePred
			args = append(args, wArgs...)
		}
		q += ` GROUP BY to_key`
		rows, err := s.db.Query(q, args...)
		panicOnFatal(err)
		if rows == nil {
			// swallowed teardown-race error: read returns empty (see panicOnFatal)
			return out
		}
		for rows.Next() {
			var id string
			var n int
			panicOnFatal(rows.Scan(&id, &n))
			out[id] = n
		}
		panicOnFatal(rows.Err())
		_ = rows.Close()
	}
	return out
}

// CrossRepoEdgeCounts returns pre-grouped cross-repo edge counts keyed
// by (base kind, from-repo, to-repo). Cross-repo kinds are those
// graph.BaseKindForCrossRepo recognises; the count is reported under
// the base kind.
func (s *Store) CrossRepoEdgeCounts() []graph.CrossRepoEdgeRow {
	w := s.effectiveWithdrawn()
	q := `SELECT e.kind, nf.repo_prefix, nt.repo_prefix, COUNT(*)
		FROM edges e
		CROSS JOIN nodes nf ON nf.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND nf.view_gen = e.view_gen
		CROSS JOIN nodes nt ON nt.id = (SELECT text FROM symbol_ids WHERE key = e.to_key) AND nt.view_gen = e.view_gen
		WHERE nf.repo_prefix <> nt.repo_prefix AND e.view_gen = ?
		GROUP BY e.kind, nf.repo_prefix, nt.repo_prefix`
	rows, err := s.db.Query(q, s.viewGen)
	panicOnFatal(err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return nil
	}
	defer rows.Close()
	// Aggregate keyed by the edge's OWN kind (cross_repo_*), NOT the base.
	// BaseKindForCrossRepo is used only as the recogniser that decides
	// whether an edge participates — parity with the in-memory store.
	type key struct {
		kind graph.EdgeKind
		from string
		to   string
	}
	acc := make(map[key]int)
	for rows.Next() {
		var kind, from, to string
		var n int
		panicOnFatal(rows.Scan(&kind, &from, &to, &n))
		if w != nil && (w.has(from) || w.has(to)) {
			continue
		}
		ek := graph.EdgeKind(kind)
		if _, ok := graph.BaseKindForCrossRepo(ek); !ok {
			continue
		}
		acc[key{kind: ek, from: from, to: to}] += n
	}
	panicOnFatal(rows.Err())
	if len(acc) == 0 {
		return nil
	}
	out := make([]graph.CrossRepoEdgeRow, 0, len(acc))
	for k, n := range acc {
		out = append(out, graph.CrossRepoEdgeRow{Kind: k.kind, FromRepo: k.from, ToRepo: k.to, Count: n})
	}
	return out
}

// fileImportersSQL finds the edges by their target. With the statistics of a few
// edges the planner read the generation once per node of the file.
const fileImportersSQL = `SELECT nf.file_path, nf.id, nf.name, nf.kind
		FROM nodes nt
		CROSS JOIN edges e` + edgesByToHint + ` ON e.to_key = (SELECT key FROM symbol_ids WHERE text = nt.id) AND e.view_gen = nt.view_gen
		CROSS JOIN nodes nf ON nf.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND nf.view_gen = e.view_gen
		WHERE e.kind = ? AND (nt.file_path = ? OR nt.id = ?) AND nt.view_gen = ?
		ORDER BY nf.file_path`

// FileImporters returns the importing-node rows for every EdgeImports
// edge whose target's FilePath OR ID equals filePath.
func (s *Store) FileImporters(filePath string) []graph.FileImporterRow {
	if filePath == "" {
		return nil
	}
	q := fileImportersSQL
	args := []any{string(graph.EdgeImports), filePath, filePath, s.viewGen}
	if w := s.effectiveWithdrawn(); w != nil {
		nfPred, nfArgs := w.notInSQL("nf.repo_prefix")
		ntPred, ntArgs := w.notInSQL("nt.repo_prefix")
		q = spliceWithdrawnSQL(q, "\n\t\tORDER BY nf.file_path", " AND "+nfPred+" AND "+ntPred+"\n\t\tORDER BY nf.file_path")
		args = append(args, nfArgs...)
		args = append(args, ntArgs...)
	}
	rows, err := readIndexed(q, func(query string) (*sql.Rows, error) {
		return s.db.Query(query, args...)
	})
	panicOnFatal(err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return nil
	}
	defer rows.Close()
	var out []graph.FileImporterRow
	for rows.Next() {
		var r graph.FileImporterRow
		var kind string
		panicOnFatal(rows.Scan(&r.FromFile, &r.FromID, &r.FromName, &kind))
		r.FromKind = graph.NodeKind(kind)
		out = append(out, r)
	}
	panicOnFatal(rows.Err())
	return out
}

// FileSymbolNamesByPaths returns the distinct (file, name) pairs for
// nodes in the supplied paths whose kind is in the set, sorted by
// (file, name).
func (s *Store) FileSymbolNamesByPaths(paths []string, kinds []graph.NodeKind) []graph.FileSymbolNameRow {
	uniqPaths := dedupeNonEmpty(paths)
	_, kindArgs := aggDedupeNodeKinds(kinds)
	if len(uniqPaths) == 0 || len(kindArgs) == 0 {
		return nil
	}
	var out []graph.FileSymbolNameRow
	for i := 0; i < len(uniqPaths); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniqPaths))
		chunk := uniqPaths[i:end]
		pathsJSON, ok := projectionJSON(chunk)
		if !ok {
			continue
		}
		args := append([]any{pathsJSON, s.viewGen}, kindArgs...)
		// Driven from the paths: one (file_path, view_gen) seek each. The
		// IN-list form let the planner, under the store's sampled
		// statistics, range over (kind, view_gen) from about 30 paths: every
		// node of those kinds in the generation, 8 s on the base generation.
		// The kind is written +n.kind so the choice does not rest on the
		// statistics: without any, nodes_by_kind (kind, view_gen) keys as many
		// columns as nodes_by_file and was taken, a range per path.
		q := `SELECT DISTINCT n.file_path, n.name FROM json_each(?) AS p CROSS JOIN nodes AS n
 WHERE n.file_path = p.value AND n.view_gen = ? AND +n.kind IN (` + inPlaceholders(len(kindArgs)) + `)`
		if w := s.effectiveWithdrawn(); w != nil {
			notIn, wArgs := w.notInSQL("n.repo_prefix")
			q += ` AND ` + notIn
			args = append(args, wArgs...)
		}
		if observe := nameLookupSQLObserver; observe != nil {
			observe(q)
		}
		rows, err := s.db.Query(q, args...)
		panicOnFatal(err)
		if rows == nil {
			// swallowed teardown-race error: read returns empty (see panicOnFatal)
			return out
		}
		for rows.Next() {
			var r graph.FileSymbolNameRow
			panicOnFatal(rows.Scan(&r.FilePath, &r.Name))
			out = append(out, r)
		}
		panicOnFatal(rows.Err())
		_ = rows.Close()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FilePath != out[j].FilePath {
			return out[i].FilePath < out[j].FilePath
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// EdgesByKinds streams every edge whose kind is in the supplied set;
// honours early-stop. Empty kinds yields nothing.
func (s *Store) EdgesByKinds(kinds []graph.EdgeKind) iter.Seq[*graph.Edge] {
	_, args := aggDedupeEdgeKinds(kinds)
	return func(yield func(*graph.Edge) bool) {
		if len(args) == 0 {
			return
		}
		q := `SELECT ` + lookupEdgeCols + ` FROM edges WHERE kind IN (` +
			inPlaceholders(len(args)) + `) AND view_gen = ?`
		qArgs := append(args, s.viewGen)
		if w := s.effectiveWithdrawn(); w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
			q += ` AND ` + edgePred
			qArgs = append(qArgs, wArgs...)
		}
		q += ` ORDER BY id`
		for _, e := range s.queryEdgesSQL(q, qArgs...) {
			if e == nil {
				continue
			}
			if !yield(e) {
				return
			}
		}
	}
}

// externalEdgesSQL selects from the edges, aliased e, of the given number of kinds
// whose target is an external-package terminal (dep:: / stdlib:: / external::,
// including the per-repo-prefixed stdlib form) or an already-materialised
// external-call:: node. It binds the generation, then the kinds.
//
// symbol_ids_external holds those targets of every generation, so reading from it
// costs a seek per external target of the whole store. A generation with few edges
// of the kinds is read from its edges instead.
func (s *Store) externalEdgesSQL(selected string, args []any) string {
	source := externalEdgesByKind
	if s.manyEdgesOfKinds(args) {
		source = externalEdgesByTarget
	}
	return `SELECT ` + selected + ` FROM ` + source + ` WHERE e.view_gen = ? AND e.kind IN (` + inPlaceholders(len(args)-1) + `) AND ` + symbolExternalPredicate
}

const (
	externalEdgesByTarget = `symbol_ids AS target INDEXED BY ` + symbolExternalIndexName + ` CROSS JOIN edges AS e INDEXED BY edges_by_to ON e.to_key = target.key`
	externalEdgesByKind   = `edges AS e` + edgesByKindHint + ` CROSS JOIN symbol_ids AS target ON target.key = e.to_key`
)

// manyEdgesOfKinds reports whether a generation has so many edges of some kinds
// that finding the external ones by their targets pays. args are the generation
// and the kinds.
func (s *Store) manyEdgesOfKinds(args []any) bool {
	const many = 4096
	edges, err := readIndexed(`SELECT COUNT(*) FROM (SELECT 1 FROM edges AS e`+edgesByKindHint+` WHERE e.view_gen = ? AND e.kind IN (`+inPlaceholders(len(args)-1)+`) LIMIT `+strconv.Itoa(many)+`)`,
		func(query string) (edges int, err error) {
			err = s.db.QueryRow(query, args...).Scan(&edges)
			return edges, err
		})
	panicOnFatal(err)
	return edges == many
}

// ExternalCallCandidateEdges implements graph.ExternalCallCandidates: it
// returns only the call / reference edges the external-call synthesizer
// might act on, selected server-side so the whole call-edge table never
// crosses into Go just to be prefix-filtered.
func (s *Store) ExternalCallCandidateEdges() []*graph.Edge {
	args := []any{s.viewGen, string(graph.EdgeCalls), string(graph.EdgeReferences)}
	q := s.externalEdgesSQL(lookupQualifiedEdgeCols, args)
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("e.from_key", "e.to_key")
		q += ` AND ` + edgePred
		args = append(args, wArgs...)
	}
	return s.queryEdgesSQL(q+` ORDER BY e.id`, args...)
}

// externalCallPageRows and externalCallPageBytes bound one decoded page.
const (
	externalCallPageRows  = 512
	externalCallPageBytes = 4 << 20
)

// ExternalCallCandidateEdgesSeq is the slice projection in bounded pages, calls
// before references and each by target. A callback may write between pages. Edges
// and targets that were added since the walk began are not visited, but an edge
// that a callback moves to a later one of the old targets is visited there too.
func (s *Store) ExternalCallCandidateEdgesSeq() iter.Seq[*graph.Edge] {
	return func(yield func(*graph.Edge) bool) {
		var last externalCallPosition
		if err := s.db.QueryRow(`SELECT (SELECT max(key) FROM symbol_ids), (SELECT coalesce(max(id), 0) FROM edges)`).Scan(&last.target, &last.edge); err != nil {
			panicOnFatal(err)
			return
		}
		for _, kind := range []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences} {
			byTarget := s.manyEdgesOfKinds([]any{s.viewGen, string(kind)})
			for after, more := (externalCallPosition{}), true; more; {
				var page []*graph.Edge
				var err error
				if page, after, more, err = s.externalCallCandidatePage(kind, byTarget, after, last); err != nil {
					panicOnFatal(err)
					return
				}
				for _, edge := range page {
					if !yield(edge) {
						return
					}
				}
			}
		}
	}
}

// externalCallPosition is where a walk over the external calls of one kind is:
// at an edge of a target. A walk by kind has no target.
type externalCallPosition struct{ target, edge int64 }

// externalCallCandidatePage reads the edges after a position, up to last. It
// returns the position of the last one and whether there may be more.
func (s *Store) externalCallCandidatePage(kind graph.EdgeKind, byTarget bool, after, last externalCallPosition) (page []*graph.Edge, at externalCallPosition, more bool, err error) {
	read := s.newEdgeReader()
	q := externalCallPageSQL(byTarget)
	args := []any{s.viewGen, string(kind), after.target, after.edge, last.target, last.edge}
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("e.from_key", "e.to_key")
		q = spliceWithdrawnSQL(q, " ORDER BY ", " AND "+edgePred+" ORDER BY ")
		args = append(args, wArgs...)
	}
	rows, err := readIndexed(read.sql(q), func(query string) (*sql.Rows, error) {
		return s.db.Query(query, args...)
	})
	if err != nil {
		return nil, after, false, err
	}
	defer rows.Close()
	scanner, scanned, bytesUsed := analysisEdgePageScanner{rows: rows}, 0, 0
	for rows.Next() {
		id, edge, size, err := read.scanUnresolved(&scanner)
		if err != nil {
			return nil, after, false, err
		}
		scanned++
		at = externalCallPosition{target: scanner.id, edge: id}
		if edge != nil {
			page = append(page, edge)
		}
		if bytesUsed += size; bytesUsed >= externalCallPageBytes {
			return page, at, true, nil
		}
	}
	return page, at, scanned == externalCallPageRows, rows.Err()
}

func externalCallPageSQL(byTarget bool) string {
	const cols, of, limit = `, e.id, ` + lookupQualifiedEdgeCols + ` FROM `,
		` WHERE e.view_gen = ?1 AND e.kind = ?2 AND e.id <= ?6 AND ` + symbolExternalPredicate + ` AND `, ` LIMIT `
	if byTarget {
		return `SELECT target.key` + cols + externalEdgesByTarget + of + `target.key BETWEEN ?3 AND ?5
 AND e.id > CASE target.key WHEN ?3 THEN ?4 ELSE 0 END ORDER BY target.key, e.id` + limit + strconv.Itoa(externalCallPageRows)
	}
	return `SELECT 0` + cols + externalEdgesByKind + of + `e.id > ?4 ORDER BY e.id` + limit + strconv.Itoa(externalCallPageRows)
}

// DistinctExternalTargets performs the Go external-attribution discovery as
// one SQLite aggregate. Only distinct destination IDs cross the driver; full
// edge payloads (especially Meta) stay disk-resident.
func (s *Store) DistinctExternalTargets(kinds []graph.EdgeKind, fileSuffix string) []string {
	_, args := aggDedupeEdgeKinds(kinds)
	if len(args) == 0 {
		return nil
	}
	args = append([]any{s.viewGen}, args...)
	q := s.externalEdgesSQL(`DISTINCT target.text`, args)
	if fileSuffix != "" {
		q += ` AND (SELECT substr(text, -length(?)) = ? FROM edge_paths WHERE key = e.file_key)`
		args = append(args, fileSuffix, fileSuffix)
	}
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("e.from_key", "e.to_key")
		q += ` AND ` + edgePred
		args = append(args, wArgs...)
	}
	rows, err := readIndexed(q+` ORDER BY target.text`, func(query string) (*sql.Rows, error) { return s.db.Query(query, args...) })
	panicOnFatal(err)
	if rows == nil {
		return nil
	}
	defer rows.Close()

	var targets []string
	for rows.Next() {
		var target string
		panicOnFatal(rows.Scan(&target))
		targets = append(targets, target)
	}
	panicOnFatal(rows.Err())
	return targets
}

var _ graph.ExternalTargetReader = (*Store)(nil)

// ExternalTargetTexts implements graph.ExternalTargetReader. It reads the
// dictionary only, whose texts every generation of the store shares.
func (s *Store) ExternalTargetTexts() []string {
	rows, err := s.db.Query(`SELECT text FROM symbol_ids WHERE text >= 'external::' AND text < 'external:;'`)
	panicOnFatal(err)
	if rows == nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		panicOnFatal(rows.Scan(&text))
		out = append(out, text)
	}
	panicOnFatal(rows.Err())
	return out
}

// NodesByKinds returns every node whose kind is in the supplied set, in id
// order. It is NodesByKindsContext under the handle's bound read context (see
// WithReadContext); a read cut short by that context returns what it read.
func (s *Store) NodesByKinds(kinds []graph.NodeKind) []*graph.Node {
	out, _ := s.NodesByKindsContext(s.readContext(), kinds)
	return out
}

// NodesByKindsContext returns every node whose kind is in the supplied set,
// in id order, and stops within one page once ctx ends (returning the rows
// read so far and ctx's error).
//
// It reads in keyset pages of nodesByKindsPageSize ids, each page its own
// short read transaction, instead of one statement over the whole
// generation. A whole-generation read of a large store runs for minutes, and
// one read transaction held that long pins its WAL snapshot: the log cannot be
// backfilled past it or reset while it lives. On the live store an abandoned
// analysis call (its MCP deadline long past, its query uncancellable) held
// one for over 20 minutes and kept a 22 GB WAL from resetting. Paged, the
// reader's snapshot advances every page. Each page walks nodes_by_generation
// (view_gen, id) from the last id; the rows and their order are the
// single-statement answer's on an unchanging generation.
func (s *Store) NodesByKindsContext(ctx context.Context, kinds []graph.NodeKind) ([]*graph.Node, error) {
	_, args := aggDedupeNodeKinds(kinds)
	if len(args) == 0 {
		return nil, nil
	}
	w := s.effectiveWithdrawn()
	q := nodesByKindsPageSQL(len(args))
	var wArgs []any
	if w != nil {
		var notIn string
		notIn, wArgs = w.notInSQL("repo_prefix")
		q = spliceWithdrawnSQL(q, " ORDER BY id LIMIT ?", " AND "+notIn+" ORDER BY id LIMIT ?")
	}
	var out []*graph.Node
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		pageArgs := append([]any{s.viewGen, after}, args...)
		pageArgs = append(pageArgs, wArgs...)
		pageArgs = append(pageArgs, nodesByKindsPageSize)
		page, scanned, lastID, err := scanNodePage(ctx, s.db, q, pageArgs...)
		out = append(out, page...)
		if err != nil {
			return out, err
		}
		if scanned < nodesByKindsPageSize {
			return out, nil
		}
		after = lastID
	}
}

// scanNodePage runs one node page and reports its nodes, how many rows it
// scanned (including rows the scanner filters out) and the last row's id. A
// cancelled ctx is returned as an error, never a panic; other failures go
// through panicOnFatal like every node reader.
func scanNodePage(ctx context.Context, db *sql.DB, q string, args ...any) ([]*graph.Node, int, string, error) {
	rows, err := outlineRows(ctx, db, outlineQuery{sql: q, args: args})
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, "", ctx.Err()
		}
		panicOnFatal(err)
		return nil, 0, "", err
	}
	defer rows.Close()
	var out []*graph.Node
	scanned := 0
	var lastID string
	for rows.Next() {
		var id string
		n, err := scanNodeCursorID(rows, &id)
		if err != nil {
			if ctx.Err() != nil {
				return out, scanned, lastID, ctx.Err()
			}
			panicOnFatal(err)
			return out, scanned, lastID, err
		}
		scanned++
		lastID = id
		if n != nil {
			out = append(out, n)
		}
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return out, scanned, lastID, ctx.Err()
		}
		panicOnFatal(err)
		return out, scanned, lastID, err
	}
	return out, scanned, lastID, nil
}

// nodesByKindsInLanguageSQL sorts by +id so the planner cannot walk the whole generation to avoid the sort.
func nodesByKindsInLanguageSQL(kinds int) string {
	return `SELECT ` + lookupNodeCols + ` FROM nodes WHERE view_gen = ? AND language = ? AND kind IN (` +
		inPlaceholders(kinds) + `) ORDER BY +id`
}

// NodesByKindsInLanguage implements graph.LanguageKindNodesReader.
func (s *Store) NodesByKindsInLanguage(language string, kinds []graph.NodeKind) []*graph.Node {
	_, args := aggDedupeNodeKinds(kinds)
	if len(args) == 0 {
		return nil
	}
	return s.queryNodesSQL(nodesByKindsInLanguageSQL(len(args)), append([]any{s.viewGen, language}, args...)...)
}

// nodesByKindsPageSize bounds one NodesByKinds page (one read transaction).
var nodesByKindsPageSize = 4096

// nodesByKindsPageSQL is one keyset page: the generation's ids after the last
// one read, filtered to the kinds, in id order.
func nodesByKindsPageSQL(kinds int) string {
	return `SELECT ` + lookupNodeCols + ` FROM nodes WHERE view_gen = ? AND id > ? AND kind IN (` +
		inPlaceholders(kinds) + `) ORDER BY id LIMIT ?`
}

// EdgeAdjacencyForKinds streams (from, to) id pairs for edges whose
// kind is in edgeKinds and whose endpoints both have a kind in
// nodeKinds; honours early-stop. Empty kinds yields nothing. Each node's
// key is looked up once and the edges are read as keys: two texts per
// edge cost more than the edges.
func (s *Store) EdgeAdjacencyForKinds(edgeKinds []graph.EdgeKind, nodeKinds []graph.NodeKind) iter.Seq[[2]string] {
	ctx := s.readContext()
	_, eArgs := aggDedupeEdgeKinds(edgeKinds)
	_, nArgs := aggDedupeNodeKinds(nodeKinds)
	return func(yield func([2]string) bool) {
		if len(eArgs) == 0 || len(nArgs) == 0 {
			return
		}
		// One snapshot: a node must not go away between the two reads.
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		analysisProjectionReadError(ctx, err)
		if tx == nil {
			// swallowed teardown-race error: read returns empty (see panicOnFatal)
			return
		}
		defer func() { _ = tx.Rollback() }()
		ids := make(map[int64]string)
		nodeQuery := `SELECT known.key, n.id
			FROM nodes n CROSS JOIN symbol_ids AS known ON known.text = n.id
			WHERE n.kind IN (` + inPlaceholders(len(nArgs)) + `) AND n.view_gen = ?`
		nodeArgs := slices.Concat(nArgs, []any{s.viewGen})
		if w := s.effectiveWithdrawn(); w != nil {
			notIn, wArgs := w.notInSQL("n.repo_prefix")
			nodeQuery += ` AND ` + notIn
			nodeArgs = append(nodeArgs, wArgs...)
		}
		aggScanKeyedIDs(ctx, tx, nodeQuery, nodeArgs, ids)
		s.aggScanEdgeKeys(ctx, tx, eArgs, func(fromKey, toKey int64) bool {
			from, ok := ids[fromKey]
			if !ok {
				return true
			}
			to, ok := ids[toKey]
			return !ok || yield([2]string{from, to})
		})
	}
}

// aggScanKeyedIDs adds the (key, id) rows of a query to ids.
func aggScanKeyedIDs(ctx context.Context, tx *sql.Tx, query string, args []any, ids map[int64]string) {
	rows, err := tx.QueryContext(ctx, query, args...)
	analysisProjectionReadError(ctx, err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var key int64
		var id string
		analysisProjectionReadError(ctx, rows.Scan(&key, &id))
		ids[key] = id
	}
	analysisProjectionReadError(ctx, rows.Err())
}

// aggScanEdgeKeys calls yield with the endpoint keys of every edge of the
// kinds until it returns false.
func (s *Store) aggScanEdgeKeys(ctx context.Context, tx *sql.Tx, kinds []any, yield func(fromKey, toKey int64) bool) {
	rows, err := tx.QueryContext(ctx, `SELECT from_key, to_key FROM edges WHERE kind IN (`+inPlaceholders(len(kinds))+`) AND view_gen = ?`,
		slices.Concat(kinds, []any{s.viewGen})...)
	analysisProjectionReadError(ctx, err)
	if rows == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var fromKey, toKey int64
		analysisProjectionReadError(ctx, rows.Scan(&fromKey, &toKey))
		if !yield(fromKey, toKey) {
			return
		}
	}
	analysisProjectionReadError(ctx, rows.Err())
}

// NodeDegreeCounts returns per-node in/out/usage-in edge counts for the
// supplied id set. Unknown ids produce no row; duplicates collapse.
func (s *Store) NodeDegreeCounts(ids []string, usageKinds []graph.EdgeKind) []graph.NodeDegreeRow {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	_, usageArgs := aggDedupeEdgeKinds(usageKinds)
	w := s.effectiveWithdrawn()
	var inPred, outPred string
	var inWArgs, outWArgs []any
	if w != nil {
		inPred, inWArgs = w.edgeEndpointKeyNotWithdrawnSQL("e.from_key")
		inPred = " AND " + inPred
		outPred, outWArgs = w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		outPred = " AND " + outPred
	}
	out := make([]graph.NodeDegreeRow, 0, len(uniq))
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		// Usage-in subquery: a literal 0 when no usage kinds are given.
		usageExpr := `0`
		var usageInline []any
		if len(usageArgs) > 0 {
			usageExpr = `(SELECT COUNT(*) FROM edges e WHERE e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.kind IN (` +
				inPlaceholders(len(usageArgs)) + `) AND e.view_gen = ?` + inPred + `)`
			usageInline = append(append([]any(nil), usageArgs...), s.viewGen)
			usageInline = append(usageInline, inWArgs...)
		}
		q := `SELECT n.id,
			(SELECT COUNT(*) FROM edges e WHERE e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = ?` + inPred + `) AS in_count,
			(SELECT COUNT(*) FROM edges e WHERE e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = ?` + outPred + `) AS out_count,
			` + usageExpr + ` AS usage_in
		FROM nodes n
		WHERE n.id IN (` + inPlaceholders(len(chunk)) + `) AND n.view_gen = ?`
		// Bind order matches placeholder order: the two degree subqueries,
		// the usage subquery, the id IN-list, then the node-side generation.
		args := []any{s.viewGen}
		args = append(args, inWArgs...)
		args = append(args, s.viewGen)
		args = append(args, outWArgs...)
		args = append(args, usageInline...)
		args = append(args, toAnyArgs(chunk)...)
		args = append(args, s.viewGen)
		if w != nil {
			notIn, wArgs := w.notInSQL("n.repo_prefix")
			q += ` AND ` + notIn
			args = append(args, wArgs...)
		}
		rows, err := s.db.Query(q, args...)
		panicOnFatal(err)
		if rows == nil {
			// swallowed teardown-race error: read returns empty (see panicOnFatal)
			return out
		}
		for rows.Next() {
			var r graph.NodeDegreeRow
			panicOnFatal(rows.Scan(&r.NodeID, &r.InCount, &r.OutCount, &r.UsageInCount))
			out = append(out, r)
		}
		panicOnFatal(rows.Err())
		_ = rows.Close()
	}
	return out
}

// NodeFanCounts returns per-node fan-in (incoming edges in fanInKinds)
// and fan-out (outgoing edges in fanOutKinds) for the supplied id set.
// Unknown ids produce no row; duplicates collapse.
func (s *Store) NodeFanCounts(ids []string, fanInKinds, fanOutKinds []graph.EdgeKind) []graph.NodeFanRow {
	ctx := s.readContext()
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil
	}
	_, inArgs := aggDedupeEdgeKinds(fanInKinds)
	_, outArgs := aggDedupeEdgeKinds(fanOutKinds)
	w := s.effectiveWithdrawn()
	var inPred, outPred string
	var inWArgs, outWArgs []any
	if w != nil {
		inPred, inWArgs = w.edgeEndpointKeyNotWithdrawnSQL("e.from_key")
		inPred = " AND " + inPred
		outPred, outWArgs = w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		outPred = " AND " + outPred
	}
	out := make([]graph.NodeFanRow, 0, len(uniq))
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]

		fanInExpr := `0`
		var inInline []any
		if len(inArgs) > 0 {
			fanInExpr = `(SELECT COUNT(*) FROM edges e WHERE e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.kind IN (` +
				inPlaceholders(len(inArgs)) + `) AND e.view_gen = ?` + inPred + `)`
			inInline = append(append([]any(nil), inArgs...), s.viewGen)
			inInline = append(inInline, inWArgs...)
		}
		fanOutExpr := `0`
		var outInline []any
		if len(outArgs) > 0 {
			fanOutExpr = `(SELECT COUNT(*) FROM edges e WHERE e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.kind IN (` +
				inPlaceholders(len(outArgs)) + `) AND e.view_gen = ?` + outPred + `)`
			outInline = append(append([]any(nil), outArgs...), s.viewGen)
			outInline = append(outInline, outWArgs...)
		}
		q := `SELECT n.id, ` + fanInExpr + ` AS fan_in, ` + fanOutExpr + ` AS fan_out
		FROM nodes n
		WHERE n.id IN (` + inPlaceholders(len(chunk)) + `) AND n.view_gen = ?`
		// Bind order matches placeholder order in the SELECT list: fan-in
		// subquery, fan-out subquery, the id IN-list, then the node generation.
		args := append([]any(nil), inInline...)
		args = append(args, outInline...)
		args = append(args, toAnyArgs(chunk)...)
		args = append(args, s.viewGen)
		if w != nil {
			notIn, wArgs := w.notInSQL("n.repo_prefix")
			q += ` AND ` + notIn
			args = append(args, wArgs...)
		}
		rows, err := s.db.QueryContext(ctx, q, args...)
		analysisProjectionReadError(ctx, err)
		if rows == nil {
			// swallowed teardown-race error: read returns empty (see panicOnFatal)
			return out
		}
		for rows.Next() {
			var r graph.NodeFanRow
			analysisProjectionReadError(ctx, rows.Scan(&r.NodeID, &r.FanIn, &r.FanOut))
			out = append(out, r)
		}
		analysisProjectionReadError(ctx, rows.Err())
		_ = rows.Close()
	}
	return out
}

// CommunityCrossingsByKind returns per-source crossing counts for edges
// whose kind is in the supplied set, given a node→community map. A
// crossing is an edge whose source community differs from its target
// community; zero-count sources are dropped. Empty kinds or empty
// community map returns nil. The community comparison runs Go-side
// because community membership is not a node column.
func (s *Store) CommunityCrossingsByKind(kinds []graph.EdgeKind, nodeToComm map[string]string) map[string]int {
	ctx := s.readContext()
	_, args := aggDedupeEdgeKinds(kinds)
	if len(args) == 0 || len(nodeToComm) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	analysisProjectionReadError(ctx, err)
	if tx == nil {
		// swallowed teardown-race error: read returns empty (see panicOnFatal)
		return nil
	}
	defer func() { _ = tx.Rollback() }()
	// As in EdgeAdjacencyForKinds: one lookup per node, none per edge.
	ids := make(map[int64]string, len(nodeToComm))
	w := s.effectiveWithdrawn()
	for chunk := range slices.Chunk(slices.Collect(maps.Keys(nodeToComm)), lookupChunkSize) {
		q := `SELECT sym.key, sym.text FROM symbol_ids AS sym WHERE sym.text IN (` + inPlaceholders(len(chunk)) + `)`
		qArgs := toAnyArgs(chunk)
		if w != nil {
			epPred, wArgs := w.edgeEndpointNotWithdrawnSQL("sym.text", "0")
			q += ` AND ` + epPred
			qArgs = append(qArgs, wArgs...)
		}
		aggScanKeyedIDs(ctx, tx, q, qArgs, ids)
	}
	out := make(map[string]int)
	s.aggScanEdgeKeys(ctx, tx, args, func(fromKey, toKey int64) bool {
		from, ok := ids[fromKey]
		if !ok {
			return true
		}
		if to, ok := ids[toKey]; ok && nodeToComm[from] != nodeToComm[to] {
			out[from]++
		}
		return true
	})
	if len(out) == 0 {
		return nil
	}
	return out
}

// scanNodeCursorID is scanNodeCursor that also reports the row's id, which a
// keyset page needs even for a row the scanner filters out (nil node).
func scanNodeCursorID(rows *sql.Rows, id *string) (*graph.Node, error) {
	return scanNodeCursor(idCapturingScanner{rows: rows, id: id})
}

type idCapturingScanner struct {
	rows *sql.Rows
	id   *string
}

func (c idCapturingScanner) Scan(dest ...any) error {
	if err := c.rows.Scan(dest...); err != nil {
		return err
	}
	if len(dest) > 0 {
		if p, ok := dest[0].(*string); ok {
			*c.id = *p
		}
	}
	return nil
}
