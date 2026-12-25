package store_sqlite

// This file implements the moderate-SQL analysis capability interfaces
// for the SQLite graph.Store backend. Each method mirrors the in-memory
// reference implementation in internal/graph/graph.go and is verified
// against the same conformance suite (internal/graph/storetest).
//
// Shape: push the structural filter into one indexed SELECT via the raw-
// SQL helpers (queryNodesSQL / s.db.Query), then do any Meta-dependent
// (JSON-decoded) or distinct-counting filtering in Go. No new prepared
// statements are added — every query rides the secondary indexes already
// created in schema.go (edges_by_from / edges_by_to / nodes_by_kind).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Compile-time assertions: *Store satisfies each analysis capability.
var _ graph.DeadCodeCandidator = (*Store)(nil)
var _ graph.IfaceImplementsScanner = (*Store)(nil)
var _ graph.MemberMethodsByType = (*Store)(nil)
var _ graph.StructuralParentEdges = (*Store)(nil)
var _ graph.ExtractCandidatesScanner = (*Store)(nil)
var _ graph.CrossRepoCandidates = (*Store)(nil)
var _ graph.ScopedCrossRepoCandidates = (*Store)(nil)
var _ graph.MutationScopedCrossRepoCandidates = (*Store)(nil)
var _ graph.ThrowerErrorSurfacer = (*Store)(nil)

// anaDedupeEdgeKinds drops empty / duplicate edge kinds, preserving
// first-seen order — the EdgeKind twin of dedupeNonEmpty.
func anaDedupeEdgeKinds(in []graph.EdgeKind) []graph.EdgeKind {
	seen := make(map[graph.EdgeKind]struct{}, len(in))
	out := make([]graph.EdgeKind, 0, len(in))
	for _, k := range in {
		if k == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// --- DeadCodeCandidator -------------------------------------------------

// DeadCodeCandidates returns nodes of the allowed kinds that have no
// incoming edge of the corresponding allowed in-edge kinds. An empty
// per-kind allowlist (or one that dedupes to nothing) means "any incoming
// edge counts as usage". Mirrors graph.(*Graph).DeadCodeCandidates: the
// candidate set is purely structural (the analysis layer applies the
// exported / test / entry-point / synthetic post-filters in Go), so no
// node-id exclusion happens here. The NOT-EXISTS filter runs server-side
// per node kind.
func (s *Store) DeadCodeCandidates(allowedNodeKinds []graph.NodeKind, allowedInEdgeKinds map[graph.NodeKind][]graph.EdgeKind) []*graph.Node {
	out, _ := s.DeadCodeCandidatesContext(s.readContext(), allowedNodeKinds, allowedInEdgeKinds)
	return out
}

// deadCodePageSize bounds one DeadCodeCandidates page: how many nodes of a
// kind one short read transaction examines.
var deadCodePageSize = 4096

// DeadCodeCandidatesContext is DeadCodeCandidates in keyset pages, stopping
// within one page once ctx ends (returning the candidates found so far and
// ctx's error). Per kind, each page is two short read transactions: the
// next deadCodePageSize node ids of the kind in id order, each with its
// "no counting incoming edge" verdict (nodes_by_generation seek plus one
// NOT EXISTS probe per id), then the full rows of the candidates among them.
// The former single statement per kind scanned the whole generation inside
// one read transaction — minutes on a large store, pinning the WAL snapshot
// the whole time. Rows and their order equal the single statement's on an
// unchanging generation.
func (s *Store) DeadCodeCandidatesContext(ctx context.Context, allowedNodeKinds []graph.NodeKind, allowedInEdgeKinds map[graph.NodeKind][]graph.EdgeKind) ([]*graph.Node, error) {
	if len(allowedNodeKinds) == 0 {
		return nil, nil
	}
	w := s.effectiveWithdrawn()
	var out []*graph.Node
	for _, nk := range allowedNodeKinds {
		allowed := anaDedupeEdgeKinds(allowedInEdgeKinds[nk])
		q := deadCodeVerdictPageSQL(len(allowed))
		var fromWArgs, nodeWArgs []any
		if w != nil {
			var fromPred, nodeNotIn string
			fromPred, fromWArgs = w.edgeEndpointKeyNotWithdrawnSQL("e.from_key")
			nodeNotIn, nodeWArgs = w.notInSQL("n.repo_prefix")
			q = spliceWithdrawnSQL(q, deadCodeNotOwnBindingSQL+")", deadCodeNotOwnBindingSQL+" AND "+fromPred+")")
			q = spliceWithdrawnSQL(q, " ORDER BY n.id LIMIT ?", " AND "+nodeNotIn+" ORDER BY n.id LIMIT ?")
		}
		after := ""
		for {
			if err := ctx.Err(); err != nil {
				return out, err
			}
			var dead []string
			var scanned int
			var lastID string
			var err error
			if w != nil {
				args := make([]any, 0, len(allowed)+len(fromWArgs)+len(nodeWArgs)+4)
				for _, ek := range allowed {
					args = append(args, string(ek))
				}
				args = append(args, fromWArgs...)
				args = append(args, s.viewGen, after, string(nk))
				args = append(args, nodeWArgs...)
				args = append(args, deadCodePageSize)
				dead, scanned, lastID, err = s.scanDeadCodeVerdictPage(ctx, q, args...)
			} else {
				args := make([]any, 0, 4+len(allowed))
				args = append(args, s.viewGen, after, string(nk))
				for _, ek := range allowed {
					args = append(args, string(ek))
				}
				args = append(args, deadCodePageSize)
				dead, scanned, lastID, err = s.deadCodeVerdictPage(ctx, q, args...)
			}
			if err != nil {
				return out, err
			}
			if len(dead) > 0 {
				nodes, err := s.nodesByIDsOrdered(ctx, dead)
				out = append(out, nodes...)
				if err != nil {
					return out, err
				}
			}
			if scanned < deadCodePageSize {
				break
			}
			after = lastID
		}
	}
	return out, nil
}

// deadCodeVerdictPageSQL is one page of a kind's ids with their verdict. The
// reachability probe pairs generations with the node it is testing: without
// the pairing an incoming edge from any other generation answers "used".
// With no allowed edge kinds, any incoming edge counts as usage.
func deadCodeVerdictPageSQL(allowedEdgeKinds int) string {
	return `SELECT n.id, ` + deadCodeIncomingProbeSQL(allowedEdgeKinds) + ` FROM nodes n WHERE n.view_gen = ? AND n.id > ? AND n.kind = ? ORDER BY n.id LIMIT ?`
}

func deadCodeIncomingProbeSQL(allowedEdgeKinds int) string {
	probe := `NOT EXISTS (SELECT 1 FROM edges e` + edgesByToHint + ` WHERE e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen` + deadCodeNotOwnBindingSQL + `)`
	if allowedEdgeKinds > 0 {
		probe = `NOT EXISTS (SELECT 1 FROM edges e` + edgesByToHint + ` WHERE e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.kind IN (` + inPlaceholders(allowedEdgeKinds) + `) AND e.view_gen = n.view_gen` + deadCodeNotOwnBindingSQL + `)`
	}
	return probe
}

// deadCodeNotOwnBindingSQL keeps a member_of edge from one of a function's or
// method's own bindings ("<id>#...") out of its usage probe, as
// graph.IsOwnBindingMemberOf does. It reads the source's text only for such edges.
const deadCodeNotOwnBindingSQL = ` AND NOT (e.kind = '` + string(graph.EdgeMemberOf) + `' AND n.kind IN ('` + string(graph.KindFunction) + `', '` + string(graph.KindMethod) + `') AND substr((SELECT text FROM symbol_ids WHERE key = e.from_key), 1, length(n.id) + 1) = n.id || '#')`

// deadCodeVerdictPage runs one verdict page: the dead ids (in id order), how
// many ids it examined, and the last one.
func (s *Store) deadCodeVerdictPage(ctx context.Context, q string, args ...any) ([]string, int, string, error) {
	// The probe's edge-kind placeholders sit in the SELECT list, before the
	// WHERE clause's; reorder the arguments to match.
	ordered := reorderDeadCodeArgs(args)
	return s.scanDeadCodeVerdictPage(ctx, q, ordered...)
}

func (s *Store) scanDeadCodeVerdictPage(ctx context.Context, q string, args ...any) ([]string, int, string, error) {
	rows, err := outlineRows(ctx, s.readPool(), outlineQuery{sql: q, args: args})
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, "", ctx.Err()
		}
		panicOnFatal(err)
		return nil, 0, "", err
	}
	defer rows.Close()
	var dead []string
	scanned := 0
	var lastID string
	for rows.Next() {
		var id string
		var isDead bool
		if err := rows.Scan(&id, &isDead); err != nil {
			if ctx.Err() != nil {
				return dead, scanned, lastID, ctx.Err()
			}
			panicOnFatal(err)
			return dead, scanned, lastID, err
		}
		scanned++
		lastID = id
		if isDead {
			dead = append(dead, id)
		}
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return dead, scanned, lastID, ctx.Err()
		}
		panicOnFatal(err)
		return dead, scanned, lastID, err
	}
	return dead, scanned, lastID, nil
}

// reorderDeadCodeArgs maps (viewGen, after, kind, edgeKinds..., limit) onto
// the SQL's placeholder order: the probe's edge kinds (in the SELECT list),
// then viewGen, after, kind, limit.
func reorderDeadCodeArgs(args []any) []any {
	viewGen, after, kind := args[0], args[1], args[2]
	edgeKinds := args[3 : len(args)-1]
	limit := args[len(args)-1]
	out := make([]any, 0, len(args))
	out = append(out, edgeKinds...)
	return append(out, viewGen, after, kind, limit)
}

// nodesByIDsOrdered reads the full rows of ids (sorted) on this handle's
// generation, in id order, in one short read.
func (s *Store) nodesByIDsOrdered(ctx context.Context, ids []string) ([]*graph.Node, error) {
	w := s.effectiveWithdrawn()
	var out []*graph.Node
	for i := 0; i < len(ids); i += lookupChunkSize {
		end := minInt(i+lookupChunkSize, len(ids))
		chunk := ids[i:end]
		q := `SELECT ` + lookupNodeCols + ` FROM ` + nodesByIDSource + ` WHERE id IN (` + inPlaceholders(len(chunk)) + `) AND view_gen = ?`
		args := append(toAnyArgs(chunk), s.viewGen)
		if w != nil {
			notIn, wArgs := w.notInSQL("repo_prefix")
			q += ` AND ` + notIn
			args = append(args, wArgs...)
		}
		q += ` ORDER BY id`
		page, _, _, err := scanNodePage(ctx, s.readPool(), q, args...)
		out = append(out, page...)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// --- IfaceImplementsScanner ---------------------------------------------

// IfaceImplementsRows returns one row per EdgeImplements edge whose
// target is a KindInterface carrying Meta["methods"]. The interface's
// decoded Meta rides on the row (callers pull the "methods" field, which
// round-trips as []string or []any). Interfaces with no Meta or no
// "methods" key are elided server-side.
func (s *Store) IfaceImplementsRows() []graph.IfaceImplementsRow {
	q := `SELECT ` + qualifiedFromText + `, n.id, n.meta
FROM edges e` + edgesByKindHint + `
CROSS JOIN nodes n ON n.id = (SELECT text FROM symbol_ids WHERE key = e.to_key) AND n.view_gen = e.view_gen
WHERE e.kind = ? AND n.kind = ? AND n.meta IS NOT NULL AND e.view_gen = ?`
	args := []any{string(graph.EdgeImplements), string(graph.KindInterface), s.viewGen}
	if w := s.effectiveWithdrawn(); w != nil {
		nodeNotIn, nodeArgs := w.notInSQL("n.repo_prefix")
		fromPred, fromArgs := w.edgeEndpointKeyNotWithdrawnSQL("e.from_key")
		q += ` AND ` + nodeNotIn + ` AND ` + fromPred
		args = append(args, nodeArgs...)
		args = append(args, fromArgs...)
	}
	rows, err := readIndexed(q, func(query string) (*sql.Rows, error) {
		return s.db.Query(query, args...)
	})
	if err != nil {
		return nil
	}
	out, _ := scanIfaceImplementsRows(rows)
	return out
}

func scanIfaceImplementsRows(rows *sql.Rows) ([]graph.IfaceImplementsRow, error) {
	defer rows.Close()

	var out []graph.IfaceImplementsRow
	for rows.Next() {
		var fromID, ifaceID string
		var metaBlob sql.RawBytes
		if err := rows.Scan(&fromID, &ifaceID, &metaBlob); err != nil {
			continue
		}
		meta, derr := decodeMeta(metaBlob)
		if derr != nil || meta == nil {
			continue
		}
		if _, ok := meta["methods"]; !ok {
			continue
		}
		out = append(out, graph.IfaceImplementsRow{
			TypeID:    fromID,
			IfaceID:   ifaceID,
			IfaceMeta: meta,
		})
	}
	// Individual undecodable rows are skipped above by design; a failed
	// iteration is different in kind — it truncates the projection — so it
	// fails the whole call the way a failed Query does.
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	return out, nil
}

// --- MemberMethodsByType ------------------------------------------------

// MemberMethodsByType returns typeID → []MemberMethodInfo for every
// EdgeMemberOf edge whose source is a KindMethod. The columns come from
// the METHOD NODE (FilePath / StartLine / RepoPrefix), matching the
// in-memory reference. Per-type lists are deduplicated by MethodID; the
// scan is ordered by the edge PK so the first-seen winner is stable. An
// empty graph (no qualifying rows) returns nil.
const memberMethodsByTypeSQL = `SELECT ` + qualifiedToText + `, n.id, n.name, n.file_path, n.start_line, n.repo_prefix
FROM edges e` + edgesByKindHint + `
CROSS JOIN nodes n ON n.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND n.view_gen = e.view_gen
WHERE e.kind = ? AND n.kind = ? AND e.view_gen = ?
ORDER BY e.id`

func (s *Store) MemberMethodsByType() map[string][]graph.MemberMethodInfo {
	q := memberMethodsByTypeSQL
	args := []any{string(graph.EdgeMemberOf), string(graph.KindMethod), s.viewGen}
	if w := s.effectiveWithdrawn(); w != nil {
		nodeNotIn, nodeArgs := w.notInSQL("n.repo_prefix")
		toPred, toArgs := w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		q = spliceWithdrawnSQL(q, "\nORDER BY e.id", "\n  AND "+nodeNotIn+" AND "+toPred+"\nORDER BY e.id")
		args = append(args, nodeArgs...)
		args = append(args, toArgs...)
	}
	rows, err := readIndexed(q, func(query string) (*sql.Rows, error) {
		return s.db.Query(query, args...)
	})
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make(map[string][]graph.MemberMethodInfo)
	seen := make(map[string]map[string]struct{})
	for rows.Next() {
		var typeID, methodID, name, filePath, repoPrefix string
		var startLine int
		if err := rows.Scan(&typeID, &methodID, &name, &filePath, &startLine, &repoPrefix); err != nil {
			continue
		}
		if seen[typeID] == nil {
			seen[typeID] = make(map[string]struct{})
		}
		if _, ok := seen[typeID][methodID]; ok {
			continue
		}
		seen[typeID][methodID] = struct{}{}
		out[typeID] = append(out[typeID], graph.MemberMethodInfo{
			MethodID:   methodID,
			Name:       name,
			FilePath:   filePath,
			StartLine:  startLine,
			RepoPrefix: repoPrefix,
		})
	}
	if rows.Err() != nil {
		return nil
	}
	if len(out) == 0 {
		// Match the in-memory reference: empty graph returns nil.
		return nil
	}
	return out
}

// --- StructuralParentEdges ----------------------------------------------

// StructuralParentEdges returns every Extends / Implements / Composes
// edge whose endpoints are both Type / Interface, projected as (FromID,
// ToID, FromKind, ToKind, Origin). Endpoints that aren't both type /
// interface are filtered server-side. Empty graph or no matching edges
// returns nil.
func (s *Store) StructuralParentEdges() []graph.StructuralParentEdgeRow {
	q := `SELECT nf.id, nt.id, nf.kind, nt.kind, e.origin
FROM edges e` + edgesByKindHint + `
CROSS JOIN nodes nf ON nf.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND nf.view_gen = e.view_gen
CROSS JOIN nodes nt ON nt.id = (SELECT text FROM symbol_ids WHERE key = e.to_key) AND nt.view_gen = e.view_gen
WHERE e.kind IN (?,?,?)
  AND nf.kind IN (?,?) AND nt.kind IN (?,?)
  AND e.view_gen = ?`
	args := []any{
		string(graph.EdgeExtends), string(graph.EdgeImplements), string(graph.EdgeComposes),
		string(graph.KindType), string(graph.KindInterface),
		string(graph.KindType), string(graph.KindInterface),
		s.viewGen,
	}
	if w := s.effectiveWithdrawn(); w != nil {
		nfNotIn, nfArgs := w.notInSQL("nf.repo_prefix")
		ntNotIn, ntArgs := w.notInSQL("nt.repo_prefix")
		q += ` AND ` + nfNotIn + ` AND ` + ntNotIn
		args = append(args, nfArgs...)
		args = append(args, ntArgs...)
	}
	q += ` ORDER BY e.id`
	rows, err := readIndexed(q, func(query string) (*sql.Rows, error) {
		return s.db.Query(query, args...)
	})
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []graph.StructuralParentEdgeRow
	for rows.Next() {
		var fromID, toID, fromKind, toKind, origin string
		if err := rows.Scan(&fromID, &toID, &fromKind, &toKind, &origin); err != nil {
			continue
		}
		out = append(out, graph.StructuralParentEdgeRow{
			FromID:   fromID,
			ToID:     toID,
			FromKind: graph.NodeKind(fromKind),
			ToKind:   graph.NodeKind(toKind),
			Origin:   origin,
		})
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

// --- ExtractCandidatesScanner -------------------------------------------

// ExtractCandidates ranks function / method nodes by extractability: line
// span (EndLine - StartLine + 1), distinct caller fan-in, and distinct
// callee fan-out, counting only edges whose kind is in the supplied set.
// Rows must clear all three thresholds. Nodes with a zero StartLine /
// EndLine are dropped; pathPrefix narrows by file-path prefix. Mirrors
// graph.(*Graph).ExtractCandidates exactly: only KindFunction +
// KindMethod nodes are considered, and the distinct-by-endpoint counting
// runs Go-side over GetInEdges / GetOutEdges.
func (s *Store) ExtractCandidates(kinds []graph.EdgeKind, minLines, minCallers, minFanOut int, pathPrefix string) []graph.ExtractCandidateRow {
	if len(kinds) == 0 {
		return nil
	}
	kindSet := make(map[graph.EdgeKind]struct{}, len(kinds))
	for _, k := range kinds {
		if k == "" {
			continue
		}
		kindSet[k] = struct{}{}
	}
	if len(kindSet) == 0 {
		return nil
	}

	// Candidate nodes: function / method only, non-zero line span,
	// optional path-prefix gate.
	q := `SELECT ` + lookupNodeCols + ` FROM nodes
WHERE kind IN (?,?) AND start_line > 0 AND end_line > 0`
	args := []any{string(graph.KindFunction), string(graph.KindMethod)}
	if pathPrefix != "" {
		pred, pargs := pathPrefixPredicate("file_path", pathPrefix)
		q += ` AND ` + pred
		args = append(args, pargs...)
	}
	q += ` AND view_gen = ?`
	args = append(args, s.viewGen)
	if w := s.effectiveWithdrawn(); w != nil {
		notIn, wArgs := w.notInSQL("repo_prefix")
		q += ` AND ` + notIn
		args = append(args, wArgs...)
	}
	q += ` ORDER BY id`
	nodes := s.queryNodesSQL(q, args...)

	var out []graph.ExtractCandidateRow
	for _, n := range nodes {
		if n == nil {
			continue
		}
		lineCount := n.EndLine - n.StartLine + 1
		if lineCount < minLines {
			continue
		}

		callerSet := make(map[string]struct{})
		for _, e := range s.GetInEdges(n.ID) {
			if e == nil {
				continue
			}
			if _, ok := kindSet[e.Kind]; !ok {
				continue
			}
			callerSet[e.From] = struct{}{}
		}
		if len(callerSet) < minCallers {
			continue
		}

		calleeSet := make(map[string]struct{})
		for _, e := range s.GetOutEdges(n.ID) {
			if e == nil {
				continue
			}
			if _, ok := kindSet[e.Kind]; !ok {
				continue
			}
			calleeSet[e.To] = struct{}{}
		}
		if len(calleeSet) < minFanOut {
			continue
		}

		out = append(out, graph.ExtractCandidateRow{
			NodeID:      n.ID,
			Name:        n.Name,
			FilePath:    n.FilePath,
			StartLine:   n.StartLine,
			EndLine:     n.EndLine,
			LineCount:   lineCount,
			CallerCount: len(callerSet),
			FanOut:      len(calleeSet),
		})
	}
	return out
}

// --- CrossRepoCandidates ------------------------------------------------

// CrossRepoCandidates returns every edge whose kind is in baseKinds and
// whose endpoints carry two different non-empty RepoPrefix values. The
// edge is returned verbatim (callers rewrite Edge.CrossRepo); FromRepo /
// ToRepo are the endpoint prefixes. Empty baseKinds returns nil; single-
// repo graphs (or graphs whose nodes carry no RepoPrefix) yield nothing.
func (s *Store) CrossRepoCandidates(baseKinds []graph.EdgeKind) []graph.CrossRepoCandidateRow {
	return s.crossRepoCandidates(baseKinds, nil, nil, nil)
}

// CrossRepoCandidatesForRepos applies an incident repository frontier inside
// the endpoint join. Both sides are included so indexing a new target repo also
// materializes edges arriving from an unchanged source repo.
func (s *Store) CrossRepoCandidatesForRepos(baseKinds []graph.EdgeKind, repoPrefixes []string) []graph.CrossRepoCandidateRow {
	repos := dedupeNonEmpty(repoPrefixes)
	if len(repos) == 0 {
		return nil
	}
	return s.crossRepoCandidates(baseKinds, repos, nil, nil)
}

// CrossRepoCandidatesForFiles applies the watcher frontier in SQL. The edge's
// source site and both endpoint file owners are considered, matching the
// in-memory incident-frontier semantics without one adjacency query per node.
func (s *Store) CrossRepoCandidatesForFiles(baseKinds []graph.EdgeKind, filePaths []string) []graph.CrossRepoCandidateRow {
	return s.CrossRepoCandidatesForMutation(baseKinds, filePaths, filePaths)
}

// CrossRepoCandidatesForMutation applies only the query arms required by each
// mutation role. The two JSON scopes remain bounded to one host parameter each.
func (s *Store) CrossRepoCandidatesForMutation(baseKinds []graph.EdgeKind, edgeSourceFiles, incidentNodeFiles []string) []graph.CrossRepoCandidateRow {
	edgeFiles := dedupeNonEmpty(edgeSourceFiles)
	incidentFiles := dedupeNonEmpty(incidentNodeFiles)
	if len(edgeFiles) == 0 && len(incidentFiles) == 0 {
		return nil
	}
	return s.crossRepoCandidates(baseKinds, nil, edgeFiles, incidentFiles)
}

// crossRepoCandidatesProjection is the shared tail of the candidate queries,
// formatted with the edge source. It is the authoritative generation filter:
// both endpoint joins pair with the edge's generation and the edge itself is
// bound, so a candidate id the frontier CTE produced for another generation
// cannot survive here. CROSS JOIN keeps the edges as the outer loop and the
// endpoints pin the (view_gen, id) primary key: with repaired statistics the
// planner otherwise read an endpoint through nodes_by_generation on view_gen
// alone.
const crossRepoCandidatesProjection = `SELECT ` + qualifiedFromText + `, ` + qualifiedToText + `, e.kind, ` + qualifiedFileText + `, e.line,
       e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo,
       nf.repo_prefix, nt.repo_prefix
FROM %s
CROSS JOIN nodes nf INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON nf.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND nf.view_gen = e.view_gen
CROSS JOIN nodes nt INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON nt.id = (SELECT text FROM symbol_ids WHERE key = e.to_key) AND nt.view_gen = e.view_gen
WHERE nf.repo_prefix <> '' AND nt.repo_prefix <> ''
  AND nf.repo_prefix <> nt.repo_prefix
  AND e.view_gen = ?`

// crossRepoCandidatesQuery builds the candidate query of crossRepoCandidates;
// ok is false when the scope is empty or cannot be encoded.
func (s *Store) crossRepoCandidatesQuery(baseKinds []graph.EdgeKind, repoPrefixes, edgeSourceFiles, incidentNodeFiles []string) (string, []any, bool) {
	uniq := anaDedupeEdgeKinds(baseKinds)
	if len(uniq) == 0 {
		return "", nil, false
	}
	appendKinds := func(args []any) []any {
		for _, kind := range uniq {
			args = append(args, string(kind))
		}
		return args
	}
	var q string
	var args []any
	if len(repoPrefixes) > 0 {
		scopeJSON, ok := projectionJSON(repoPrefixes)
		if !ok {
			return "", nil, false
		}
		// Both arms start at the repositories' nodes of the selected
		// generation (nodes_by_repo on repo_prefix and view_gen) and seek
		// their incident edges; CROSS JOIN pins that order. Without the
		// generation bound and the pin, the planner walked edges_by_kind over
		// every generation and probed nodes per edge: 47-51 s for a repository
		// with no nodes on a large store, 3.6 ms driven from its nodes.
		q = `WITH candidate_edges(id) AS (
  SELECT e.id
  FROM nodes n
  CROSS JOIN edges e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
  WHERE n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?))
    AND n.view_gen = ?
    AND e.kind IN (` + inPlaceholders(len(uniq)) + `)
  UNION
  SELECT e.id
  FROM nodes n
  CROSS JOIN edges e ON e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
  WHERE n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?))
    AND n.view_gen = ?
    AND e.kind IN (` + inPlaceholders(len(uniq)) + `)
)
` + fmt.Sprintf(crossRepoCandidatesProjection, `candidate_edges ce CROSS JOIN edges e ON e.id = ce.id`)
		args = append(args, scopeJSON, s.viewGen)
		args = appendKinds(args)
		args = append(args, scopeJSON, s.viewGen)
		args = appendKinds(args)
		args = append(args, s.viewGen)
	} else if len(edgeSourceFiles) > 0 || len(incidentNodeFiles) > 0 {
		candidateQueries := make([]string, 0, 3)
		if len(edgeSourceFiles) > 0 {
			scopeJSON, ok := projectionJSON(edgeSourceFiles)
			if !ok {
				return "", nil, false
			}
			// The index is named because the planner reads the whole generation
			// with the statistics of a small store. For the run without the name:
			// the UNION wants ids in order, and +e.id hides that edges_by_generation
			// has them so, or the planner reads the generation to save sorting one
			// file's edges. +e.kind keeps it off edges_by_kind, which is most of the
			// table for these kinds.
			candidateQueries = append(candidateQueries, `SELECT +e.id
  FROM edges e`+edgesByFileHint+`
  WHERE e.file_key IN (SELECT key FROM edge_paths WHERE text IN (SELECT CAST(value AS TEXT) FROM json_each(?)))
    AND e.view_gen = ?
    AND +e.kind IN (`+inPlaceholders(len(uniq))+`)`)
			args = append(args, scopeJSON, s.viewGen)
			args = appendKinds(args)
		}
		if len(incidentNodeFiles) > 0 {
			scopeJSON, ok := projectionJSON(incidentNodeFiles)
			if !ok {
				return "", nil, false
			}
			// CROSS JOIN pins the frontier files' nodes as the driving loop of
			// both incident arms. With a plain JOIN the planner drove the
			// incoming arm from edges_by_kind and probed nodes_by_file for
			// every edge of the four base kinds. It planned it that way with
			// no statistics, and also on a 6M-edge store whose sqlite_stat1
			// estimated 667 rows per kind: 1m50s for a 5-file frontier there,
			// 11ms pinned.
			candidateQueries = append(candidateQueries, `SELECT e.id
  FROM nodes n
  CROSS JOIN edges e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
  WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))
    AND e.kind IN (`+inPlaceholders(len(uniq))+`)`)
			args = append(args, scopeJSON)
			args = appendKinds(args)
			candidateQueries = append(candidateQueries, `SELECT e.id
  FROM nodes n
  CROSS JOIN edges e ON e.to_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.view_gen = n.view_gen
  WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))
    AND e.kind IN (`+inPlaceholders(len(uniq))+`)`)
			args = append(args, scopeJSON)
			args = appendKinds(args)
		}
		// CROSS JOIN pins the frontier CTE as the driving loop. With a plain
		// JOIN the planner drove from edges_by_to on view_gen alone (every
		// edge of the generation) and probed the CTE per edge: 13-21 s per
		// save on a 946k-edge store for a candidate set of a few hundred ids.
		q = `WITH candidate_edges(id) AS (
` + strings.Join(candidateQueries, "\n  UNION\n  ") + `
)
` + fmt.Sprintf(crossRepoCandidatesProjection, `candidate_edges ce CROSS JOIN edges e ON e.id = ce.id`)
		args = append(args, s.viewGen)
	} else {
		q = fmt.Sprintf(crossRepoCandidatesProjection, `edges e`) + ` AND e.kind IN (` + inPlaceholders(len(uniq)) + `)`
		// The projection's generation bind precedes the kind list in the text.
		args = append(args, s.viewGen)
		args = appendKinds(args)
	}
	return q, args, true
}

func (s *Store) crossRepoCandidates(baseKinds []graph.EdgeKind, repoPrefixes, edgeSourceFiles, incidentNodeFiles []string) []graph.CrossRepoCandidateRow {
	q, args, ok := s.crossRepoCandidatesQuery(baseKinds, repoPrefixes, edgeSourceFiles, incidentNodeFiles)
	if !ok {
		return nil
	}
	// A candidate joins two different non-empty repositories, so a view with
	// fewer than two has none. Every edit runs a file frontier and every
	// repository settle runs a repository frontier; on a one-repository
	// store the arms otherwise read every incident edge to return nothing.
	if !s.viewHasTwoRepoPrefixes() {
		return nil
	}
	if len(repoPrefixes) == 1 && s.repoOutnumbersTheRest(repoPrefixes[0]) {
		q, args, ok = s.crossRepoRestCandidatesQuery(baseKinds, repoPrefixes[0])
		if !ok {
			return nil
		}
	}
	rows, err := readIndexed(q, func(query string) (*sql.Rows, error) { return s.db.Query(query, args...) })
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()

	w := s.effectiveWithdrawn()
	var out []graph.CrossRepoCandidateRow
	for rows.Next() {
		var (
			fromRepo, toRepo string
			e                graph.Edge
			crossRepo        int64
		)
		if err := rows.Scan(
			&e.From, &e.To, &e.Kind, &e.FilePath, &e.Line,
			&e.Confidence, &e.ConfidenceLabel, &e.Origin, &e.Tier,
			&crossRepo,
			&fromRepo, &toRepo,
		); err != nil {
			panicOnFatal(err)
			return nil
		}
		if w != nil && (w.has(fromRepo) || w.has(toRepo)) {
			continue
		}
		e.CrossRepo = crossRepo != 0
		edge := e
		out = append(out, graph.CrossRepoCandidateRow{
			Edge:     &edge,
			FromRepo: fromRepo,
			ToRepo:   toRepo,
		})
	}
	if err := rows.Err(); err != nil {
		panicOnFatal(err)
		return nil
	}
	return out
}

// crossRepoRestCandidatesQuery is the candidate query for one repository that
// holds more nodes than every other repository of the generation together.
// Its candidates are exactly the edges between it and those other nodes, so
// both arms start at the other repositories' nodes (two nodes_by_repo ranges
// around the prefix) and seek the far endpoint, keeping it only when it is in
// the repository. The repository's own edges are never read: driven from the
// repository instead, a 100k-node repository read 400k internal edges to
// return the 50 that cross into a small neighbour.
func (s *Store) crossRepoRestCandidatesQuery(baseKinds []graph.EdgeKind, repo string) (string, []any, bool) {
	uniq := anaDedupeEdgeKinds(baseKinds)
	if len(uniq) == 0 || repo == "" {
		return "", nil, false
	}
	// nodes_by_repo_kind is always live and ends in (view_gen, id); left to the planner, the ranges read nodes_by_generation on
	// view_gen alone.
	const rest = `(SELECT id, view_gen FROM nodes INDEXED BY nodes_by_repo_kind
      WHERE repo_prefix > '' AND repo_prefix < ? AND view_gen = ?
    UNION ALL
    SELECT id, view_gen FROM nodes INDEXED BY nodes_by_repo_kind
      WHERE repo_prefix > ? AND view_gen = ?)`
	var args []any
	arm := func(near, far string) string {
		args = append(args, repo, s.viewGen, repo, s.viewGen)
		for _, kind := range uniq {
			args = append(args, string(kind))
		}
		args = append(args, repo)
		return `SELECT e.id
  FROM ` + rest + ` c
  CROSS JOIN edges e ON e.` + near + ` = (SELECT key FROM symbol_ids WHERE text = c.id) AND e.view_gen = c.view_gen
  CROSS JOIN nodes n INDEXED BY ` + nodesPrimaryKeyIndexName + ` ON n.id = (SELECT text FROM symbol_ids WHERE key = e.` + far + `) AND n.view_gen = e.view_gen
  WHERE e.kind IN (` + inPlaceholders(len(uniq)) + `)
    AND n.repo_prefix = ?`
	}
	q := `WITH candidate_edges(id) AS (
  ` + arm("to_key", "from_key") + `
  UNION
  ` + arm("from_key", "to_key") + `
)
` + fmt.Sprintf(crossRepoCandidatesProjection, `candidate_edges ce CROSS JOIN edges e ON e.id = ce.id`)
	return q, append(args, s.viewGen), true
}

// repoOutnumbersTheRest reports whether repo holds more nodes in this
// generation than all other non-empty repositories together. Each side is
// counted only up to the smaller one (the repository side up to a cap), so
// the check costs a bounded index walk, not a count of the whole store.
func (s *Store) repoOutnumbersTheRest(repo string) bool {
	const repoCountCap = 1 << 17
	var inRepo int
	if err := s.db.QueryRow(`SELECT count(*) FROM (SELECT 1 FROM nodes INDEXED BY nodes_by_repo_kind
WHERE repo_prefix = ? AND view_gen = ? LIMIT ?)`, repo, s.viewGen, repoCountCap).Scan(&inRepo); err != nil {
		panicOnFatal(err)
		return false
	}
	if inRepo == 0 {
		return false
	}
	var rest int
	if err := s.db.QueryRow(`SELECT count(*) FROM (
  SELECT 1 FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > '' AND repo_prefix < ? AND view_gen = ?
  UNION ALL
  SELECT 1 FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > ? AND view_gen = ?
  LIMIT ?)`, repo, s.viewGen, repo, s.viewGen, inRepo).Scan(&rest); err != nil {
		panicOnFatal(err)
		return false
	}
	return rest < inRepo
}

// viewHasTwoRepoPrefixes reports whether this view's generation holds nodes of
// at least two different non-empty repositories. Two seeks on the always-live
// nodes_by_repo_kind index: the smallest prefix, then any larger one. When the
// generations hold the same repositories each seek reads a few index rows; it
// walks further only past other generations' rows of prefixes this one lacks.
func (s *Store) viewHasTwoRepoPrefixes() bool {
	var first string
	err := s.db.QueryRow(`SELECT repo_prefix FROM nodes INDEXED BY nodes_by_repo_kind
WHERE repo_prefix > '' AND view_gen = ? ORDER BY repo_prefix LIMIT 1`, s.viewGen).Scan(&first)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		panicOnFatal(err)
		// Unknown: let the candidate query decide.
		return true
	}
	var one int
	err = s.db.QueryRow(`SELECT 1 FROM nodes INDEXED BY nodes_by_repo_kind
WHERE repo_prefix > ? AND view_gen = ? LIMIT 1`, first, s.viewGen).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		panicOnFatal(err)
	}
	return true
}

// --- ThrowerErrorSurfacer -----------------------------------------------

// ThrowerErrorSurface returns one row per thrower (a node with outgoing
// EdgeThrows edges), aggregating the distinct error targets and the
// distinct literal error-message strings it emits (KindString nodes with
// Meta["context"] == "error_msg", linked by EdgeEmits). pathPrefix gates
// the EdgeThrows rows by their stored FilePath prefix. Throws counts the
// underlying EdgeThrows edges; FilePath / Line seed from the first throws
// edge, falling back to the thrower node's own coordinates when the edge
// carries none — matching the in-memory reference.
func (s *Store) ThrowerErrorSurface(pathPrefix string) []graph.ThrowerErrorRow {
	type rowAccum struct {
		row        graph.ThrowerErrorRow
		targetSeen map[string]struct{}
		msgSeen    map[string]struct{}
	}
	accums := make(map[string]*rowAccum)
	var order []string

	// Pass 1: EdgeThrows aggregation (count + distinct targets), keyed by
	// thrower. The first edge (by PK insertion order) seeds FilePath /
	// Line; an empty edge file/line falls back to the thrower node.
	w := s.effectiveWithdrawn()
	tq := `SELECT ` + edgeFromText + `, ` + edgeToText + `, ` + edgeFileText + `, line FROM edges WHERE kind = ? AND view_gen = ?`
	targs := []any{string(graph.EdgeThrows), s.viewGen}
	if pathPrefix != "" {
		pred, pargs := pathPrefixPredicate("text", pathPrefix)
		tq += ` AND file_key IN (SELECT key FROM edge_paths WHERE ` + pred + `)`
		targs = append(targs, pargs...)
	}
	if w != nil {
		edgePred, wArgs := w.edgeKeyNotWithdrawnSQL("from_key", "to_key")
		tq += ` AND ` + edgePred
		targs = append(targs, wArgs...)
	}
	tq += ` ORDER BY id`
	trows, err := s.db.Query(tq, targs...)
	if err != nil {
		return nil
	}
	for trows.Next() {
		var from, to, filePath string
		var line int
		if err := trows.Scan(&from, &to, &filePath, &line); err != nil {
			continue
		}
		acc := accums[from]
		if acc == nil {
			file := filePath
			ln := line
			if file == "" || ln == 0 {
				if n := s.GetNode(from); n != nil {
					if file == "" {
						file = n.FilePath
					}
					if ln == 0 {
						ln = n.StartLine
					}
				}
			}
			acc = &rowAccum{
				row: graph.ThrowerErrorRow{
					ThrowerID: from,
					FilePath:  file,
					Line:      ln,
				},
				targetSeen: make(map[string]struct{}),
				msgSeen:    make(map[string]struct{}),
			}
			accums[from] = acc
			order = append(order, from)
		}
		acc.row.Throws++
		if _, ok := acc.targetSeen[to]; !ok {
			acc.targetSeen[to] = struct{}{}
			acc.row.ErrorTargets = append(acc.row.ErrorTargets, to)
		}
	}
	// Pass 1 seeds every accumulator; a truncated read here silently drops
	// throwers from the result rather than reporting a failure.
	if trows.Err() != nil {
		_ = trows.Close()
		return nil
	}
	_ = trows.Close()
	if len(accums) == 0 {
		return nil
	}

	// Pass 2: attach the literal error messages each thrower emits. Join
	// each thrower's EdgeEmits out-edges to KindString targets and filter
	// Meta["context"] == "error_msg" Go-side (the context lives in the
	// JSON Meta blob).
	for _, id := range order {
		acc := accums[id]
		mq := `SELECT n.name, n.meta
FROM edges e
CROSS JOIN nodes n ON n.id = (SELECT text FROM symbol_ids WHERE key = e.to_key) AND n.view_gen = e.view_gen
WHERE e.from_key = (SELECT key FROM symbol_ids WHERE text = ?) AND e.kind = ? AND n.kind = ? AND n.meta IS NOT NULL AND e.view_gen = ?`
		margs := []any{id, string(graph.EdgeEmits), string(graph.KindString), s.viewGen}
		if w != nil {
			nodeNotIn, nodeArgs := w.notInSQL("n.repo_prefix")
			mq += ` AND ` + nodeNotIn
			margs = append(margs, nodeArgs...)
		}
		mq += ` ORDER BY e.id`
		mrows, err := s.db.Query(mq, margs...)
		if err != nil {
			continue
		}
		for mrows.Next() {
			var name string
			var metaBlob sql.RawBytes
			if err := mrows.Scan(&name, &metaBlob); err != nil {
				continue
			}
			meta, derr := decodeMeta(metaBlob)
			if derr != nil || meta == nil {
				continue
			}
			ctxLabel, _ := meta["context"].(string)
			if ctxLabel != "error_msg" {
				continue
			}
			if _, ok := acc.msgSeen[name]; ok {
				continue
			}
			acc.msgSeen[name] = struct{}{}
			acc.row.ErrorMsgs = append(acc.row.ErrorMsgs, name)
		}
		// Pass 2 only decorates rows pass 1 already produced, so a failed
		// read costs this thrower its message list and nothing else —
		// the same outcome as the Query error handled above.
		_ = mrows.Err()
		_ = mrows.Close()
	}

	out := make([]graph.ThrowerErrorRow, 0, len(order))
	for _, id := range order {
		out = append(out, accums[id].row)
	}
	return out
}
