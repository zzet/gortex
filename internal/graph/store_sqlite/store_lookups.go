package store_sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// These methods were added to graph.Store after the sqlite backend was
// first removed; they are restored here so *Store satisfies the current
// interface. All reuse the chunked IN-list / raw-SQL helpers in store.go
// (queryNodesSQL / queryEdgesSQL / lookupChunkSize / minInt). SQLite's
// planner drives every one through the existing secondary indexes.

// lookupNodeCols is the canonical node column list (and scan order) for
// every node-shaped SELECT in the package. It must stay in sync with
// scanNode. The struct columns (start_column/end_column) sit with the line
// range; the promoted meta columns (signature/visibility/doc/external/
// return_type/is_async/is_static/is_abstract/is_exported/updated_at/
// data_class/semantic_type/semantic_source) precede meta.
const lookupNodeColsLightPrefix = `id, kind, name, qual_name, file_path, start_line, end_line, start_column, end_column, language, repo_prefix, workspace_id, project_id, signature, visibility, doc, external, return_type, is_async, is_static, is_abstract, is_exported, updated_at, data_class, semantic_type, semantic_source, clone_sig, entry_point, entry_point_kind`

// The retrieval-payload columns sit AFTER meta deliberately: they are the
// search-index feedstock (formerly ~2/3 of every Meta blob's bytes) and the
// doc-section text, promoted out of the blob so the flat codec never encodes
// or decodes them again — while the light projection below keeps excluding
// them, exactly as it excluded them inside the blob.
const lookupNodeCols = lookupNodeColsLightPrefix + `, meta, search_signature, search_qual_name, search_doc, search_metadata_suppressed, section_text`

// lookupNodeColsLight is the light projection GetRepoNodesLight uses so a
// repo-scoped scan never transfers or decodes a blob — nor the promoted
// retrieval payload. Shared prefix, not hand-duplicated, so it cannot drift
// out of sync with lookupNodeCols / scanNode.
const lookupNodeColsLight = lookupNodeColsLightPrefix

// lookupNodeSummaryCols is the identity/location prefix consumed by
// graph.NodeLightScanner. Unlike lookupNodeColsLight it deliberately excludes
// promoted metadata columns too, so whole-graph algorithms do not allocate a
// Meta map (or retain docs/signatures) for every node.
var lookupNodeSummaryCols = strings.SplitN(lookupNodeCols, ", signature", 2)[0]

// nodesPrimaryKeyIndexName is the name SQLite gives the (view_gen, id) primary
// key of the WITHOUT ROWID nodes table; pragma index_list reports it with
// origin 'pk'. The key has no sqlite_schema row of its own: SQLite derives the
// name from the table's declaration on every schema load, so it holds as well
// for a table rebuilt under another name and renamed to nodes.
const nodesPrimaryKeyIndexName = "sqlite_autoindex_nodes_1"

// nodesByIDSource is the FROM source of every read that loads node columns for
// a list of ids on one generation: it pins the primary key, one probe per id.
// Left to the planner, nodes_by_generation (view_gen, id) keys the same
// predicate, and SQLite settles the near tie between the two by the believed
// table size, not by either index's statistics: a 188k-node store took the
// generation index (an index seek plus a primary-key probe per id), and a
// truthful statistics row for the key did not move it. Reads that project only
// id keep nodes_by_generation, which covers them.
const nodesByIDSource = `nodes INDEXED BY ` + nodesPrimaryKeyIndexName

// The edge projections turn keys back into texts (edge_dictionary.go).
const (
	lookupEdgeCols = edgeColsLight + `, meta, resolve_terminal, resolve_terminal_reason, semantic_source`

	qualifiedEdgeColsLight  = `(SELECT text FROM symbol_ids WHERE key = e.from_key), (SELECT text FROM symbol_ids WHERE key = e.to_key), e.kind, (SELECT text FROM edge_paths WHERE key = e.file_key), e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo`
	lookupQualifiedEdgeCols = qualifiedEdgeColsLight + `, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source`
)

// The guard excludes ordinary flat/gob metadata; legacy JSON is also readable.
const jsModuleExpr = `CASE WHEN substr(meta,1,1)=x'7b' AND json_valid(CAST(meta AS TEXT)) THEN json_extract(CAST(meta AS TEXT), '$.` + graph.JSBindingModuleMeta + `') END`

func (s *Store) JSModuleDependents(stem string) []*graph.Edge {
	q := `SELECT ` + lookupEdgeCols + ` FROM edges WHERE view_gen=? AND ` + jsModuleExpr + `=?`
	args := []any{s.viewGen, stem}
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		q += ` AND ` + edgePred
		args = append(args, wArgs...)
	}
	return s.queryEdgesSQL(q, args...)
}

// Compile-time assertion: *Store satisfies graph.NodeNameClassCounter.
var _ graph.NodeNameClassCounter = (*Store)(nil)
var _ graph.ExistingNodeIDFinder = (*Store)(nil)
var _ graph.CheckedEdgeCandidateLookup = (*Store)(nil)

// ExistingNodeIDs projects only primary keys for the requested nodes. It is
// intentionally separate from GetNodesByIDs: warm attribution passes need to
// suppress repeat writes, not decode full node payloads and Meta blobs.
func (s *Store) ExistingNodeIDs(ids []string) map[string]struct{} {
	uniq := dedupeNonEmpty(ids)
	out := make(map[string]struct{}, len(uniq))
	w := s.effectiveWithdrawn()
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		q := `SELECT id FROM nodes WHERE id IN (` + inPlaceholders(len(chunk)) + `) AND view_gen = ?`
		args := append(toAnyArgs(chunk), s.viewGen)
		if w != nil {
			notIn, wArgs := w.notInSQL("repo_prefix")
			q += ` AND ` + notIn
			args = append(args, wArgs...)
		}
		rows, err := s.db.Query(q, args...)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				panicOnFatal(err)
				return out
			}
			out[id] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			panicOnFatal(err)
			return out
		}
		_ = rows.Close()
	}
	return out
}

// CountNodesByNameClass implements graph.NodeNameClassCounter: for each
// distinct name, it tallies how many nodes.name matches are Real (is_stub =
// 0 and kind IN definitionKinds) vs Stub (is_stub = 1), server-side via
// nodes_by_name — one aggregate query per chunk instead of one
// FindNodesByName round trip per name. A name absent from the returned map
// has no matching node at all (Real == Stub == 0 either way).
func (s *Store) CountNodesByNameClass(names []string, definitionKinds []graph.NodeKind) map[string]graph.NodeNameClassCount {
	_, kindArgs := aggDedupeNodeKinds(definitionKinds)
	if len(kindArgs) == 0 {
		return nil
	}
	uniq := dedupeNonEmpty(names)
	if len(uniq) == 0 {
		return nil
	}
	out := make(map[string]graph.NodeNameClassCount, len(uniq))
	kindPlaceholders := inPlaceholders(len(kindArgs))
	w := s.effectiveWithdrawn()
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		where := `name IN (` + inPlaceholders(len(chunk)) + `) AND view_gen = ?`
		args := make([]any, 0, len(kindArgs)+len(chunk)+1)
		args = append(args, kindArgs...)
		args = append(args, toAnyArgs(chunk)...)
		args = append(args, s.viewGen)
		if w != nil {
			notIn, wArgs := w.notInSQL("repo_prefix")
			where += ` AND ` + notIn
			args = append(args, wArgs...)
		}
		q := `SELECT name,
		             SUM(CASE WHEN is_stub = 0 AND kind IN (` + kindPlaceholders + `) THEN 1 ELSE 0 END),
		             SUM(CASE WHEN is_stub = 1 THEN 1 ELSE 0 END)
		        FROM nodes
		       WHERE ` + where + `
		       GROUP BY name`
		rows, err := s.db.Query(q, args...)
		if err != nil {
			panicOnFatal(err)
			return out
		}
		for rows.Next() {
			var name string
			var c graph.NodeNameClassCount
			if err := rows.Scan(&name, &c.Real, &c.Stub); err != nil {
				_ = rows.Close()
				panicOnFatal(err)
				return out
			}
			out[name] = c
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			panicOnFatal(err)
			return out
		}
		_ = rows.Close()
	}
	return out
}

// FindNodesByNameContaining returns nodes whose Name contains substr,
// case-insensitively (SQLite's LIKE is ASCII case-insensitive). An empty
// substring matches nothing (parity with the in-memory store); a limit > 0
// caps the result set. Leading-wildcard LIKE scans compact candidate index
// entries, then hydrates only the selected rows. % and _ in substr are escaped
// so they match literally.
func (s *Store) FindNodesByNameContaining(substr string, limit int) []*graph.Node {
	if substr == "" {
		return nil
	}
	nodes, err := s.FindNodesByNameContainingContext(context.Background(), substr, limit)
	panicOnFatal(err)
	return nodes
}

// VisitNodesByNameContainingFolded streams this generation's nodes whose
// names contain substr under Go's Unicode lower-case semantics. SQLite LIKE
// supplies the ASCII candidates; every non-ASCII name remains a candidate so
// folds such as Kelvin sign to "k" and Greek case pairs cannot be missed.
// The exact predicate is then applied in Go. Returning false from yield closes
// the cursor immediately, so a caller can impose its own post-filtered limit
// without materializing the generation.
func (s *Store) VisitNodesByNameContainingFolded(substr string, yield func(*graph.Node) bool) {
	if substr == "" || yield == nil {
		return
	}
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
	rows, err := s.db.Query(q, args...)
	if err != nil {
		panicOnFatal(err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		node, scanErr := scanNodeCursor(rows)
		if scanErr != nil {
			panicOnFatal(scanErr)
			return
		}
		if node == nil || node.Name == "" || !strings.Contains(strings.ToLower(node.Name), needle) {
			continue
		}
		if !yield(node) {
			return
		}
	}
	if err := rows.Err(); err != nil {
		panicOnFatal(err)
	}
}

// GetNodesByQualNames returns every candidate for each requested qualified
// name. The query orders by qual_name then ID, so each candidate slice is
// deterministic and repository/workspace-aware callers can disambiguate it.
func (s *Store) GetNodesByQualNames(qualNames []string) map[string][]*graph.Node {
	uniq := dedupeNonEmpty(qualNames)
	if len(uniq) == 0 {
		return nil
	}

	out := make(map[string][]*graph.Node, len(uniq))
	q := nodesByQualNameLookupSQL
	args := []any{qualNameLookupPayload(uniq), s.viewGen}
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		q = `SELECT ` + lookupNodeCols + `
FROM nodes INDEXED BY nodes_by_qual
WHERE qual_name <> ''
  AND qual_name IN (
    SELECT CAST(value AS TEXT)
    FROM json_each(?)
    WHERE CAST(value AS TEXT) <> ''
  )
  AND view_gen = ?
  AND ` + notIn + `
ORDER BY qual_name, id`
		args = append(args, wArgs...)
	}
	for _, n := range s.queryNodesSQL(q, args...) {
		if n != nil {
			out[n.QualName] = append(out[n.QualName], n)
		}
	}
	return out
}

// GetOutEdgesByNodeIDs batches per-node out-edge fan-out into one query per
// chunk. Missing IDs are simply absent from the returned map.
func (s *Store) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return s.edgesByNodeIDs(ids, "from_key", func(e *graph.Edge) string { return e.From })
}

// GetInEdgesByNodeIDs is the incoming-edge twin of GetOutEdgesByNodeIDs.
// GetNodeContext returns one node while allowing callers to cancel a blocked
// SQLite read. It intentionally remains an optional extension of graph.Store
// so in-memory and third-party stores keep their existing contract.
func (s *Store) GetNodeContext(ctx context.Context, id string) (*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	row := s.stmtGetNode.QueryRowContext(ctx, id, s.viewGen)
	n, err := scanNode(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get node %q: %w", id, err)
	}
	if w := s.effectiveWithdrawn(); w != nil && w.nodeExcluded(n) {
		return nil, nil
	}
	return n, nil
}

// GetNodesByIDsContext batch-loads nodes with cancellable SQLite queries.
// Partial results are returned with an error so safety-sensitive callers can
// retain evidence while marking their result incomplete.
func (s *Store) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	result, err := s.getNodesByIDsContext(ctx, ids)
	return checkedSymbolRead(s, ctx, result, err)
}

func (s *Store) getNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	w := s.effectiveWithdrawn()
	uniq := dedupeNonEmpty(ids)
	out := make(map[string]*graph.Node, len(uniq))
	for i := 0; i < len(uniq); i += lookupChunkSize {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		q := `SELECT ` + lookupNodeCols + ` FROM ` + nodesByIDSource + ` WHERE id IN (` + inPlaceholders(len(chunk)) + `) AND view_gen = ?`
		rows, err := s.db.QueryContext(ctx, q, append(toAnyArgs(chunk), s.viewGen)...)
		if err != nil {
			return out, fmt.Errorf("get nodes by ids: %w", err)
		}
		for rows.Next() {
			n, scanErr := scanNodeCursor(rows)
			if scanErr != nil {
				_ = rows.Close()
				return out, fmt.Errorf("scan node by id: %w", scanErr)
			}
			if n != nil && (w == nil || !w.nodeExcluded(n)) {
				out[n.ID] = n
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, fmt.Errorf("get nodes by ids: %w", err)
		}
		if err := rows.Close(); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (s *Store) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return s.edgesByNodeIDs(ids, "to_key", func(e *graph.Edge) string { return e.To })
}

// GetInEdgesByNodeIDsContext is the bounded, cancellable incoming-edge read
// used by reachability analysis. The ordinary Store interface intentionally
// stays unchanged; reach detects this optional capability and falls back to
// the in-memory batch read on backends that do not implement it.
//
// limit is a total row budget across every IN-list chunk. One extra row is
// requested only to prove truncation, and QueryContext lets an expired impact
// request interrupt SQLite instead of monopolising its single connection.
// GetOutEdgesByNodeIDsContext returns at most limit outgoing edges and reports
// whether additional rows exist. Every SQLite query observes ctx cancellation.
func (s *Store) GetOutEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil, false, nil
	}
	if limit <= 0 {
		return nil, true, nil
	}

	w := s.effectiveWithdrawn()
	out := make(map[string][]*graph.Edge, len(uniq))
	total := 0
	for i := 0; i < len(uniq); i += lookupChunkSize {
		if err := ctx.Err(); err != nil {
			return out, true, err
		}
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		remaining := limit - total
		queryLimit := remaining + 1
		read := s.newEdgeReader()
		more := ` LIMIT ?`
		args := []any{s.viewGen}
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
			more = ` AND ` + edgePred + more
			args = append(args, wArgs...)
		}
		args = append(args, queryLimit)
		rows, err := queryEdgesOf(ctx, s.db, read, edgeColsLight, edgesOfSource, chunk, more, args...)
		if err != nil {
			return out, true, err
		}
		for rows.Next() {
			e, scanErr := read.scanLight(rows)
			if scanErr != nil {
				_ = rows.Close()
				return out, true, scanErr
			}
			if total >= limit {
				_ = rows.Close()
				return out, true, nil
			}
			if e != nil {
				out[e.From] = append(out[e.From], e)
				total++
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, true, fmt.Errorf("bounded outgoing-edge query: %w", err)
		}
		if err := rows.Close(); err != nil {
			return out, true, err
		}
	}
	return out, false, nil
}

func (s *Store) GetInEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	return s.boundedInEdgesByNodeIDs(ctx, ids, limit, false)
}

// GetInEdgesByNodeIDsWithMetaContext is GetInEdgesByNodeIDsContext with every
// edge's metadata decoded, for a caller that filters the rows it reads on that
// metadata. It costs one metadata decode per row.
func (s *Store) GetInEdgesByNodeIDsWithMetaContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	return s.boundedInEdgesByNodeIDs(ctx, ids, limit, true)
}

func (s *Store) boundedInEdgesByNodeIDs(ctx context.Context, ids []string, limit int, withMeta bool) (map[string][]*graph.Edge, bool, error) {
	read := s.newEdgeReader()
	cols, scan := edgeColsLight, read.scanLight
	if withMeta {
		cols, scan = lookupEdgeCols, read.scan
	}
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil, false, nil
	}
	if limit <= 0 {
		return nil, true, nil
	}

	w := s.effectiveWithdrawn()
	out := make(map[string][]*graph.Edge, len(uniq))
	total := 0
	for i := 0; i < len(uniq); i += lookupChunkSize {
		if err := ctx.Err(); err != nil {
			return out, true, err
		}
		end := minInt(i+lookupChunkSize, len(uniq))
		chunk := uniq[i:end]
		remaining := limit - total
		// remaining may be zero: fetch one proof row from later chunks so
		// exactly-limit and greater-than-limit are distinguishable.
		queryLimit := remaining + 1
		more := ` LIMIT ?`
		args := []any{s.viewGen}
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
			more = ` AND ` + edgePred + more
			args = append(args, wArgs...)
		}
		args = append(args, queryLimit)
		rows, err := queryEdgesOf(ctx, s.db, read, cols, edgesOfTarget, chunk, more, args...)
		if err != nil {
			return out, true, err
		}
		for rows.Next() {
			e, scanErr := scan(rows)
			if scanErr != nil {
				_ = rows.Close()
				return out, true, scanErr
			}
			if total >= limit {
				_ = rows.Close()
				return out, true, nil
			}
			if e != nil {
				out[e.To] = append(out[e.To], e)
				total++
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, true, fmt.Errorf("bounded incoming-edge query: %w", err)
		}
		if err := rows.Close(); err != nil {
			return out, true, err
		}
	}
	return out, false, nil
}

// GetEdgeCandidates executes predicate-shaped, chunked joins against the
// existing endpoint and source indexes. Only matching edge rows cross the
// SQLite boundary and decode Meta; callers never materialize full adjacency
// for every go/types use.
func (s *Store) GetEdgeCandidates(endpoints []graph.EdgeEndpoint, sites []graph.EdgeSite) graph.EdgeCandidateSet {
	out, err := s.getEdgeCandidates(context.Background(), endpoints, sites)
	if err != nil {
		panicOnFatal(err)
	}
	return out
}

// GetEdgeCandidatesErr is the context-aware, error-returning sibling of
// GetEdgeCandidates. It checks store readiness before empty-input
// short-circuits, respects ctx cancellation before queries and between chunks,
// and surfaces storage/teardown errors instead of converting them into empty
// candidate sets via panicOnFatal.
func (s *Store) GetEdgeCandidatesErr(ctx context.Context, endpoints []graph.EdgeEndpoint, sites []graph.EdgeSite) (graph.EdgeCandidateSet, error) {
	if s.coreless() || s.db == nil {
		return graph.NewEdgeCandidateSet(), sql.ErrConnDone
	}
	if ctx == nil {
		ctx = s.readContext()
	}
	if err := ctx.Err(); err != nil {
		return graph.NewEdgeCandidateSet(), err
	}
	return s.getEdgeCandidates(ctx, endpoints, sites)
}

func (s *Store) getEdgeCandidates(ctx context.Context, endpoints []graph.EdgeEndpoint, sites []graph.EdgeSite) (graph.EdgeCandidateSet, error) {
	out := graph.NewEdgeCandidateSet()
	canonical := make(map[edgeAttributeKey]*graph.Edge, len(endpoints)+len(sites))
	endpointAdded := make(map[edgeAttributeKey]struct{}, len(endpoints))
	siteAdded := make(map[edgeAttributeKey]struct{}, len(sites))

	canonicalize := func(edge *graph.Edge) (edgeAttributeKey, *graph.Edge) {
		key := edgeCandidateIdentity(edge)
		if existing := canonical[key]; existing != nil {
			return key, existing
		}
		canonical[key] = edge
		return key, edge
	}
	addEndpoint := func(edge *graph.Edge) {
		key, edge := canonicalize(edge)
		if _, exists := endpointAdded[key]; exists {
			return
		}
		endpointAdded[key] = struct{}{}
		out.AddEndpoint(edge)
	}
	addSite := func(edge *graph.Edge) {
		key, edge := canonicalize(edge)
		if _, exists := siteAdded[key]; exists {
			return
		}
		siteAdded[key] = struct{}{}
		out.AddSite(edge)
	}
	collect := func(shape, query string, args []any, add func(*graph.Edge)) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		edges, err := s.queryEdgeCandidatesSQLContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("query %s edge candidates: %w", shape, err)
		}
		for _, edge := range edges {
			add(edge)
		}
		return nil
	}

	endpointSeen := make(map[graph.EdgeEndpoint]struct{}, len(endpoints))
	endpointKeys := make([]graph.EdgeEndpoint, 0, len(endpoints))
	for _, key := range endpoints {
		if key.From == "" || key.To == "" {
			continue
		}
		if _, ok := endpointSeen[key]; ok {
			continue
		}
		endpointSeen[key] = struct{}{}
		endpointKeys = append(endpointKeys, key)
	}
	// Probe the edges index in key order: enrichment passes hand in tens of
	// thousands of keys in discovery order, and random-order point probes
	// page-fault their way across the mmap'd B-tree (measured: 74% of this
	// path's samples under the b-tree seek syscalls). Monotonic probes touch
	// each index page once. Per-key result buckets are order-insensitive to
	// the inter-key ordering, so consumers see identical candidate sets.
	sort.Slice(endpointKeys, func(i, j int) bool {
		if endpointKeys[i].From != endpointKeys[j].From {
			return endpointKeys[i].From < endpointKeys[j].From
		}
		return endpointKeys[i].To < endpointKeys[j].To
	})
	w := s.effectiveWithdrawn()
	for i := 0; i < len(endpointKeys); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(endpointKeys))
		chunk := endpointKeys[i:end]
		args := make([]any, 0, len(chunk)*2+1)
		for _, key := range chunk {
			args = append(args, key.From, key.To)
		}
		args = append(args, s.viewGen)
		q := edgeCandidatesEndpointQuery(len(chunk))
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("e.from_key", "e.to_key")
			q = spliceWithdrawnSQL(q, "ORDER BY ", "AND "+edgePred+"\n\t       ORDER BY ")
			args = append(args, wArgs...)
		}
		if err := collect("endpoint", q, args, addEndpoint); err != nil {
			return out, err
		}
	}

	siteSeen := make(map[graph.EdgeSite]struct{}, len(sites))
	exactSites := make([]graph.EdgeSite, 0, len(sites))
	anySites := make([]graph.EdgeSite, 0)
	for _, key := range sites {
		if key.From == "" {
			continue
		}
		if _, ok := siteSeen[key]; ok {
			continue
		}
		siteSeen[key] = struct{}{}
		if key.Kind == "" {
			anySites = append(anySites, key)
		} else {
			exactSites = append(exactSites, key)
		}
	}
	// Same monotonic-probe ordering as the endpoint keys above.
	sortSites := func(keys []graph.EdgeSite) {
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].From != keys[j].From {
				return keys[i].From < keys[j].From
			}
			if keys[i].Line != keys[j].Line {
				return keys[i].Line < keys[j].Line
			}
			return keys[i].Kind < keys[j].Kind
		})
	}
	sortSites(exactSites)
	sortSites(anySites)
	for i := 0; i < len(exactSites); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(exactSites))
		chunk := exactSites[i:end]
		args := make([]any, 0, len(chunk)*3+1)
		for _, key := range chunk {
			args = append(args, key.From, key.Line, string(key.Kind))
		}
		args = append(args, s.viewGen)
		q := edgeCandidatesExactSiteQuery(len(chunk))
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("e.from_key", "e.to_key")
			q = spliceWithdrawnSQL(q, "ORDER BY ", "AND "+edgePred+"\n\t       ORDER BY ")
			args = append(args, wArgs...)
		}
		if err := collect("exact-site", q, args, addSite); err != nil {
			return out, err
		}
	}
	for i := 0; i < len(anySites); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(anySites))
		chunk := anySites[i:end]
		args := make([]any, 0, len(chunk)*2+1)
		for _, key := range chunk {
			args = append(args, key.From, key.Line)
		}
		args = append(args, s.viewGen)
		q := edgeCandidatesAnySiteQuery(len(chunk))
		if w != nil {
			edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("e.from_key", "e.to_key")
			q = spliceWithdrawnSQL(q, "ORDER BY ", "AND "+edgePred+"\n\t       ORDER BY ")
			args = append(args, wArgs...)
		}
		if err := collect("any-kind site", q, args, addSite); err != nil {
			return out, err
		}
	}
	return out, nil
}

// The three candidate-query builders are pure string assembly (no I/O) so
// the plan-lock test can EXPLAIN the exact SQL GetEdgeCandidates executes
// (store_bfs.go precedent). The wanted CTE is the scanned side by construction.
// Endpoint batches CROSS JOIN to the pair index (view_gen,from,to), named
// outright so generation-first edges_by_from cannot turn a hot source into the
// probe's fan-out. Exact and any-site batches use their ordinary view_gen
// predicates and therefore seek the generation-first (view_gen,from,line[,kind])
// site prefixes.

func edgeCandidatesValues(rows int, row string) string {
	return strings.TrimSuffix(strings.Repeat(row+",", rows), ",")
}

// The wanted CTE is a constant VALUES relation with no generation of its own,
// so the generation predicate rides one trailing bind on the edges side. It
// stays out of the JOIN's ON clause so the probe columns the plan locks name
// are still the ones the planner sees first.

func edgeCandidatesEndpointQuery(pairs int) string {
	// The former target index yielded each endpoint bucket by kind then row ID;
	// preserve that order because EdgeCandidateSet's first-match accessors use it.
	return `WITH wanted(from_id, to_id) AS (VALUES ` + edgeCandidatesValues(pairs, "(?, ?)") + `)
	      SELECT ` + lookupQualifiedEdgeCols + `
	        FROM wanted AS w
	        CROSS JOIN edges AS e INDEXED BY edges_by_from_to ON e.from_key = (SELECT key FROM symbol_ids WHERE text = w.from_id) AND e.to_key = (SELECT key FROM symbol_ids WHERE text = w.to_id)
	       WHERE e.view_gen = ?
	       ORDER BY e.kind, e.id`
}

// A site's bucket lists its edges in row id order. The index that serves the
// site probes has the target's key before the row id, and that key depends on
// which generation named the target first.
func edgeCandidatesExactSiteQuery(triples int) string {
	return `WITH wanted(from_id, line, kind) AS (VALUES ` + edgeCandidatesValues(triples, "(?, ?, ?)") + `)
	      SELECT DISTINCT ` + lookupQualifiedEdgeCols + `
	        FROM wanted AS w
	        CROSS JOIN edges AS e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = w.from_id) AND e.kind = w.kind AND e.line = w.line
	       WHERE e.view_gen = ?
	       ORDER BY e.id`
}

func edgeCandidatesAnySiteQuery(pairs int) string {
	return `WITH wanted(from_id, line) AS (VALUES ` + edgeCandidatesValues(pairs, "(?, ?)") + `)
	      SELECT DISTINCT ` + lookupQualifiedEdgeCols + `
	        FROM wanted AS w
	        CROSS JOIN edges AS e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = w.from_id) AND e.line = w.line
	       WHERE e.view_gen = ?
	       ORDER BY e.id`
}

// edgeCandidateIdentity mirrors the edges table's logical UNIQUE key. A row
// may match both endpoint and site query shapes; retaining one pointer keeps
// an in-pass reindex visible through every candidate bucket and prevents the
// same persisted edge from being claimed twice.
func edgeCandidateIdentity(edge *graph.Edge) edgeAttributeKey {
	return edgeAttributeKey{
		from:     edge.From,
		to:       edge.To,
		kind:     string(edge.Kind),
		filePath: edge.FilePath,
		line:     edge.Line,
	}
}

// queryEdgeCandidatesSQL is the strict edge-shaped reader used by semantic
// candidate lookups. Unlike the legacy predicate iterator helper, it returns
// query, decode, iteration, and close failures to the caller; GetEdgeCandidates
// then applies the Store contract through panicOnFatal instead of silently
// turning a corrupt or failed read into an apparently empty candidate set.
func (s *Store) queryEdgeCandidatesSQL(query string, args ...any) ([]*graph.Edge, error) {
	return s.queryEdgeCandidatesSQLContext(context.Background(), query, args...)
}

func (s *Store) queryEdgeCandidatesSQLContext(ctx context.Context, query string, args ...any) ([]*graph.Edge, error) {
	read := s.newEdgeReader()
	rows, err := s.db.QueryContext(ctx, read.sql(query), args...)
	if err != nil {
		return nil, err
	}
	var out []*graph.Edge
	for rows.Next() {
		edge, scanErr := read.scan(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if edge != nil {
			out = append(out, edge)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

// edgesByNodeIDs runs the chunked IN-list edge fetch keyed on the given
// column (from_key or to_key), grouping results by the supplied key extractor.
// The edges of a source come by line, kind and row id (edgeReader.sources), those
// of a target by kind and row id, as its index has them.
func (s *Store) edgesByNodeIDs(ids []string, col string, key func(*graph.Edge) string) map[string][]*graph.Edge {
	out, err := s.edgesByNodeIDsContext(context.Background(), ids, col, key)
	panicOnFatal(err)
	return out
}

func (s *Store) edgesByNodeIDsContext(ctx context.Context, ids []string, col string, key func(*graph.Edge) string) (map[string][]*graph.Edge, error) {
	uniq := dedupeNonEmpty(ids)
	if len(uniq) == 0 {
		return nil, nil
	}
	out := make(map[string][]*graph.Edge, len(uniq))
	for i := 0; i < len(uniq); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(uniq))
		read := s.newEdgeReader()
		rows, err := s.queryEdgeLookupChunk(ctx, read, col, uniq[i:end])
		if err != nil {
			return out, err
		}
		if col == "from_key" {
			err = read.sources(rows, out)
		} else {
			var edges []*graph.Edge
			edges, err = read.all(rows)
			for _, e := range edges {
				k := key(e)
				out[k] = append(out[k], e)
			}
		}
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Small changed-file frontiers recur on the publication lane, and most files
// have fewer than 64 nodes. A few fixed SQL shapes for each end cover them
// without an unbounded cache. NULL padding cannot match a text, and the calling
// handle still provides its own generation.
var edgeLookupSizes = [...]int{4, 64, 256}

// edgeLookupSQL binds the reader's bounds, size ids and the generation.
func edgeLookupSQL(end edgeEnd, size int) string {
	return boundEdgeSQL(edgesOfSQL(end.lookupCols(), end, size), end.column, `wanted.text`)
}

// lookupCols has the row id in front where edgeReader.sources reads the rows.
func (end edgeEnd) lookupCols() string {
	if end == edgesOfSource {
		return `id, ` + lookupEdgeCols
	}
	return lookupEdgeCols
}

// rowEdge is an edge and its row id, the last part of its order.
type rowEdge struct {
	*graph.Edge
	row int64
}

func bySourceOrder(a, b rowEdge) int {
	return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.row, b.row))
}

// sortSource sorts the edges of one source. Its index gives them by line and kind
// already, so that only those of one place can be out of order.
func sortSource(held []rowEdge) {
	start, mixed := 0, false
	for i := 1; i <= len(held); i++ {
		if i < len(held) {
			before, e := held[i-1], held[i]
			place := cmp.Or(cmp.Compare(before.Line, e.Line), cmp.Compare(before.Kind, e.Kind))
			if place > 0 {
				slices.SortFunc(held, bySourceOrder)
				return
			}
			if place == 0 {
				mixed = mixed || before.row > e.row
				continue
			}
		}
		if mixed {
			slices.SortFunc(held[start:i], bySourceOrder)
		}
		start, mixed = i, false
	}
}

// sources reads rows of the row id and lookupEdgeCols into out, the edges of each
// source by line, kind and row id. Rows of one place must come as the file states
// them: when the statement and a name of one import both move to the module's file,
// the first keeps the row, and only the statement's says what was imported. The
// index that serves these reads has the key of the target before the row id, and
// that key depends on which file named the target first.
func (r *edgeReader) sources(rows *sql.Rows, out map[string][]*graph.Edge) error {
	defer func() { _ = rows.Close() }()
	scanner := analysisEdgePageScanner{rows: rows}
	var held []rowEdge
	var err error
	for rows.Next() {
		var e *graph.Edge
		if e, err = r.scan(&scanner); err != nil {
			break
		}
		if e != nil {
			held = append(held, rowEdge{e, scanner.id})
		}
	}
	gathered := false
	for start, end := 0, 0; start < len(held); start = end {
		source := held[start].From
		if _, again := out[source]; again && !gathered {
			// The index gives the rows of a source in one piece, but it can be missing.
			slices.SortFunc(held, func(a, b rowEdge) int { return cmp.Or(cmp.Compare(a.From, b.From), bySourceOrder(a, b)) })
			gathered, end = true, 0
			continue
		}
		for end = start + 1; end < len(held) && held[end].From == source; end++ {
		}
		sortSource(held[start:end])
		edges := make([]*graph.Edge, end-start)
		for i, e := range held[start:end] {
			edges[i] = e.Edge
		}
		out[source] = edges
	}
	if err != nil {
		return err
	}
	return rows.Err()
}

// edgeEnd is the column by which a read finds the edges of its node ids, and the
// index that seeks it.
type edgeEnd struct{ column, index string }

var (
	edgesOfSource       = edgeEnd{"from_key", "edges_by_from_line_kind"}
	edgesOfSourceByKind = edgeEnd{"from_key", "edges_by_from"}
	edgesOfTarget       = edgeEnd{"to_key", "edges_by_to"} // of one kind too
)

// edgesOfSQL reads cols of the edges of count bound node ids, and binds the
// generation after them. The ids drive it, so each row has the text of its own id
// at hand as wanted.text, and the edges come in the order of the ids' texts.
func edgesOfSQL(cols string, end edgeEnd, count int) string {
	return `SELECT ` + cols + ` FROM symbol_ids AS wanted CROSS JOIN edges INDEXED BY ` + end.index +
		` WHERE wanted.text IN (` + inPlaceholders(count) + `) AND ` + end.column + ` = wanted.key AND view_gen = ?`
}

// queryEdgesOf runs edgesOfSQL with more conditions or an order behind it. args
// are the generation and what more binds.
func queryEdgesOf(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, read *edgeReader, cols string, end edgeEnd, ids []string, more string, args ...any) (*sql.Rows, error) {
	args = append(toAnyArgs(ids), args...)
	rows, err := db.QueryContext(ctx, read.sql(edgesOfSQL(cols, end, len(ids))+more, end.column, `wanted.text`), args...)
	if isNoSuchIndexErr(err) {
		// A cold bulk window dropped the index. Test every edge once, not once per id.
		more = strings.Replace(more, `wanted.text`, end.column, 1)
		rows, err = db.QueryContext(ctx, read.sql(`SELECT `+cols+` FROM edges WHERE `+end.column+` IN `+symbolKeysSQL(len(ids))+` AND view_gen = ?`+more), args...)
	}
	return rows, err
}

func (s *Store) queryEdgeLookupChunk(ctx context.Context, read *edgeReader, col string, ids []string) (*sql.Rows, error) {
	end, stmts := edgesOfSource, &s.stmtOutEdgesOf
	if col == "to_key" {
		end, stmts = edgesOfTarget, &s.stmtInEdgesOf
	}
	if w := s.effectiveWithdrawn(); w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		args := append([]any{s.viewGen}, wArgs...)
		return queryEdgesOf(ctx, s.db, read, end.lookupCols(), end, ids, ` AND `+edgePred, args...)
	}
	for i, size := range edgeLookupSizes {
		if len(ids) > size {
			continue
		}
		args := make([]any, 2+size+1)
		args[0], args[1] = read.bounds()
		for i, id := range ids {
			args[2+i] = id
		}
		args[2+size] = s.viewGen
		if rows, err := stmts[i].QueryContext(ctx, args...); !isNoSuchIndexErr(err) {
			return rows, err
		}
		break
	}
	return queryEdgesOf(ctx, s.db, read, end.lookupCols(), end, ids, ``, s.viewGen)
}

// dedupeNonEmpty drops empties and duplicates, preserving first-seen order.
func dedupeNonEmpty(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// inPlaceholders returns "?,?,?" for n bound parameters.
func inPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat(",?", n)[1:]
}

// toAnyArgs widens a string slice for variadic Query/Exec args.
func toAnyArgs(ss []string) []any {
	args := make([]any, len(ss))
	for i, v := range ss {
		args[i] = v
	}
	return args
}

// escapeLikePattern escapes the LIKE metacharacters so the substring matches
// literally under `... LIKE ? ESCAPE '\'`.
func escapeLikePattern(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
