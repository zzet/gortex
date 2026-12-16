package store_sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// scopedProjectionPage is deliberately small: framework partial passes may
// inspect a very large changed repository, but decoded edge/node rows remain
// page-bounded. File-frontier edge scans retain only integer IDs across pages.
const scopedProjectionPage = 256

// Scoped projections bind the kind as a literal predicate — one streaming
// cursor per kind — never through a json_each CTE join. With a kinds CTE the
// planner cannot satisfy `ORDER BY id LIMIT n` from nodes_by_kind /
// edges_by_kind and falls back to a temp b-tree that re-sorts every remaining
// matching row on EVERY page, turning a linear walk quadratic (measured 0.93s
// vs 0.009s per 256-row page on a 2.7M-edge store). A literal kind rides the
// (kind, id) shape both indexes already have — edges_by_kind(kind) on a rowid
// table and nodes_by_kind(kind) on the WITHOUT ROWID nodes table — so each
// page is a pure index seek. Rows stream in ascending id order within a kind;
// kinds yield in argument order.

// scopedKindValues normalises a kind list into per-cursor literals, deduped,
// argument order preserved. ok is false when kinds were requested but all
// empty — an intentionally empty projection, mirroring the json_each guard it
// replaces. An empty input yields one unfiltered cursor sentinel.
func scopedKindValues[T ~string](kinds []T) ([]string, bool) {
	if len(kinds) == 0 {
		return []string{""}, true
	}
	seen := make(map[string]struct{}, len(kinds))
	values := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		if kind == "" {
			continue
		}
		if _, dup := seen[string(kind)]; dup {
			continue
		}
		seen[string(kind)] = struct{}{}
		values = append(values, string(kind))
	}
	if len(values) == 0 {
		return nil, false
	}
	return values, true
}

// NodesInScopeSeq keyset-pages full node rows owned by the requested file or
// repository frontier. Each cursor is closed before rows are yielded, so a
// synthesizer may safely write after (or even during) iteration.
func (s *Store) NodesInScopeSeq(repoPrefixes, filePaths []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	if w := s.effectiveWithdrawn(); w != nil && len(repoPrefixes) > 0 {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded && len(filePaths) == 0 {
			return func(func(*graph.Node) bool) {}
		}
	}
	kindValues, ok := scopedKindValues(kinds)
	if !ok {
		return func(func(*graph.Node) bool) {}
	}
	return func(yield func(*graph.Node) bool) {
		for _, kind := range kindValues {
			query, args, ok := scopedNodeProjectionQuery(repoPrefixes, filePaths, kind, lookupNodeCols, s.viewGen)
			if !ok {
				return
			}
			if !s.streamScopedNodes(query, args, false, yield) {
				return
			}
		}
	}
}

// NodesLightInScopeSeq is the candidate-census projection. It uses the same
// keyset paging as NodesInScopeSeq but never reads Meta, docs, or signatures.
func (s *Store) NodesLightInScopeSeq(repoPrefixes, filePaths []string) iter.Seq[*graph.Node] {
	if w := s.effectiveWithdrawn(); w != nil && len(repoPrefixes) > 0 {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded && len(filePaths) == 0 {
			return func(func(*graph.Node) bool) {}
		}
	}
	return func(yield func(*graph.Node) bool) {
		query, args, ok := scopedNodeProjectionQuery(repoPrefixes, filePaths, "", lookupNodeSummaryCols, s.viewGen)
		if !ok {
			return
		}
		s.streamScopedNodes(query, args, true, yield)
	}
}

// NodesLightByKindsInScopeSeq preserves the full scoped cursor's kind and
// placement predicates while excluding retrieval payloads from each row.
func (s *Store) NodesLightByKindsInScopeSeq(repoPrefixes, filePaths []string, kinds ...graph.NodeKind) iter.Seq[*graph.Node] {
	if w := s.effectiveWithdrawn(); w != nil && len(repoPrefixes) > 0 {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded && len(filePaths) == 0 {
			return func(func(*graph.Node) bool) {}
		}
	}
	kindValues, ok := scopedKindValues(kinds)
	if !ok {
		return func(func(*graph.Node) bool) {}
	}
	return func(yield func(*graph.Node) bool) {
		for _, kind := range kindValues {
			query, args, ok := scopedNodeProjectionQuery(repoPrefixes, filePaths, kind, lookupNodeSummaryCols, s.viewGen)
			if !ok || !s.streamScopedNodes(query, args, true, yield) {
				return
			}
		}
	}
}

// fileLocationCensusCap bounds the rows one file-location read holds in
// memory. nodes_repo_files walks repository, workspace, language and path, so
// its rows are sorted into ID order after the cursor closes; a larger census
// keeps the paged summary cursor instead. A variable so tests can lower it.
var fileLocationCensusCap = 1 << 16

// fileLocationProjectionSQL reads file locations from the covering partial
// index alone. The kind is a literal so the planner can prove the index's
// predicate. The index key plus the WITHOUT ROWID primary key (id, view_gen)
// supply every selected column and the generation, so no wide nodes row (and
// none of its overflow pages) is read. Without the index the statement fails
// to prepare and the caller falls back.
const fileLocationProjectionSQL = `SELECT n.id, n.file_path, n.language, n.repo_prefix, n.workspace_id` +
	` FROM nodes AS n INDEXED BY nodes_repo_files` +
	` WHERE n.kind = 'file' AND n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?))` +
	` AND n.view_gen = ? LIMIT ?`

// FileLocationsInScopeSeq yields the rows NodesLightByKindsInScopeSeq would
// for KindFile, in the same ascending ID order, with only the location
// columns populated. One statement serves the whole census and its cursor is
// closed before the first yield. A census above fileLocationCensusCap, or a
// read the covering index cannot serve, falls back to the summary cursor.
func (s *Store) FileLocationsInScopeSeq(repoPrefixes []string) iter.Seq[*graph.Node] {
	if w := s.effectiveWithdrawn(); w != nil && len(repoPrefixes) > 0 {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded {
			return func(func(*graph.Node) bool) {}
		}
	}
	return func(yield func(*graph.Node) bool) {
		nodes, ok := s.readFileLocations(repoPrefixes)
		if !ok {
			s.NodesLightByKindsInScopeSeq(repoPrefixes, nil, graph.KindFile)(yield)
			return
		}
		for _, node := range nodes {
			if !yield(node) {
				return
			}
		}
	}
}

// readFileLocations reports false when the census must come from the summary
// cursor: the statement failed, or more than fileLocationCensusCap rows match.
func (s *Store) readFileLocations(repoPrefixes []string) ([]*graph.Node, bool) {
	reposJSON, ok := projectionJSON(repoPrefixes)
	if !ok {
		return nil, true
	}
	limit := fileLocationCensusCap
	rows, err := s.db.Query(fileLocationProjectionSQL, reposJSON, s.viewGen, limit+1)
	if err != nil {
		return nil, false
	}
	nodes := make([]*graph.Node, 0, 64)
	for rows.Next() {
		node := &graph.Node{Kind: graph.KindFile}
		if err := rows.Scan(&node.ID, &node.FilePath, &node.Language, &node.RepoPrefix, &node.WorkspaceID); err != nil {
			_ = rows.Close()
			return nil, false
		}
		nodes = append(nodes, node)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(nodes) > limit {
		return nil, false
	}
	// strings.Compare is SQLite's BINARY collation, the summary cursor's order.
	slices.SortFunc(nodes, func(a, b *graph.Node) int { return strings.Compare(a.ID, b.ID) })
	return nodes, true
}

// streamScopedNodes drains one node cursor page by page. It reports false when
// the consumer stopped the sequence, true when the cursor is exhausted.
func (s *Store) streamScopedNodes(query string, args []any, summary bool, yield func(*graph.Node) bool) bool {
	w := s.effectiveWithdrawn()
	lastID := ""
	for {
		pageArgs := append(append([]any(nil), args...), lastID, scopedProjectionPage)
		rows, err := s.db.Query(query, pageArgs...)
		if err != nil {
			panicOnFatal(err)
			return false
		}
		page := make([]*graph.Node, 0, scopedProjectionPage)
		rawCount := 0
		for rows.Next() {
			var node *graph.Node
			var scanErr error
			if summary {
				node, scanErr = scanNodeSummary(rows)
			} else {
				node, scanErr = scanNodeCursor(rows)
			}
			if scanErr != nil {
				_ = rows.Close()
				panicOnFatal(scanErr)
				return false
			}
			rawCount++
			if node != nil {
				lastID = node.ID
				if w != nil && w.nodeExcluded(node) {
					continue
				}
				page = append(page, node)
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			panicOnFatal(rowsErr)
			return false
		}
		_ = rows.Close()
		for _, node := range page {
			if !yield(node) {
				return false
			}
		}
		if rawCount < scopedProjectionPage {
			return true
		}
	}
}

// EdgesInScopeSeq pages source-owned edges. Repository scopes use an ID keyset;
// file frontiers freeze an ordered ID inventory before reading row pages.
// Source nodes are hydrated
// once per page, after the edge cursor is closed; callers therefore get an
// edge+source pair without an N+1 GetNode loop or a second open SQLite cursor.
// maxID freezes the scan boundary once for all kinds so edges synthesized
// during this pass cannot be re-consumed by a later page of the same iterator.
func (s *Store) EdgesInScopeSeq(repoPrefixes, filePaths []string, kinds ...graph.EdgeKind) iter.Seq[graph.ScopedEdgeRow] {
	if len(kinds) == 0 {
		return func(func(graph.ScopedEdgeRow) bool) {}
	}
	if w := s.effectiveWithdrawn(); w != nil && len(repoPrefixes) > 0 {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded && len(filePaths) == 0 {
			return func(func(graph.ScopedEdgeRow) bool) {}
		}
	}
	kindValues, ok := scopedKindValues(kinds)
	if !ok {
		return func(func(graph.ScopedEdgeRow) bool) {}
	}
	return func(yield func(graph.ScopedEdgeRow) bool) {
		maxID, err := s.edgeGenerationHighWater()
		if err != nil {
			panicOnFatal(err)
			return
		}
		// edge.file_path is the cheapest exact-frontier key, but imported or
		// legacy rows can carry blank/mismatched provenance. Validate only the
		// frozen edge generation before selecting the covering file index; a
		// malformed frontier keeps the source-node semantics through the
		// nodes_by_file -> edges_by_from fallback below.
		fileIndexed := len(filePaths) > 0 && s.scopedEdgeFileProvenanceCanonical(
			repoPrefixes, filePaths, kindValues, maxID,
		)
		if len(filePaths) == 0 {
			edgeIndex, adaptive := s.scopedEdgeRepositoryWalkPlan(maxID)
			for _, kind := range kindValues {
				if !s.streamScopedRepositoryEdges(repoPrefixes, kind, maxID, edgeIndex, adaptive, yield) {
					return
				}
			}
			return
		}
		for _, kind := range kindValues {
			var query string
			var args []any
			var ok bool
			if fileIndexed {
				query, args, ok = scopedEdgeProjectionQuery(repoPrefixes, filePaths, kind, s.viewGen)
			} else {
				query, args, ok = scopedEdgeSourceProjectionQuery(repoPrefixes, filePaths, kind, s.viewGen, "")
			}
			if !ok {
				return
			}
			if !s.streamScopedFileEdges(query, args, maxID, yield) {
				return
			}
		}
	}
}

// File-frontier joins are selective but not ID ordered. Freeze their ordered
// IDs once rather than sorting the remaining frontier again for every page.
// Only integer IDs survive the census; decoded edges and endpoints remain
// page-bounded, and every cursor closes before callbacks can mutate the store.
func (s *Store) streamScopedFileEdges(query string, args []any, maxID int64, yield func(graph.ScopedEdgeRow) bool) bool {
	idQuery := strings.Replace(query, "SELECT e.id, "+lookupQualifiedEdgeCols, "SELECT e.id", 1)
	idQuery = strings.TrimSuffix(idQuery, " LIMIT ?")
	rows, err := s.db.Query(idQuery, append(append([]any(nil), args...), int64(0), maxID)...)
	if err != nil {
		panicOnFatal(err)
		return false
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			panicOnFatal(err)
			return false
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		panicOnFatal(err)
		return false
	}
	for start := 0; start < len(ids); start += scopedProjectionPage {
		end := min(start+scopedProjectionPage, len(ids))
		pageArgs := make([]any, 0, end-start+1)
		for _, id := range ids[start:end] {
			pageArgs = append(pageArgs, id)
		}
		pageArgs = append(pageArgs, s.viewGen)
		rows, err := s.db.Query(scopedEdgeIDPageQuery(end-start), pageArgs...)
		if err != nil {
			panicOnFatal(err)
			return false
		}
		page := make([]*graph.Edge, 0, end-start)
		for rows.Next() {
			edge, err := s.scanEdgeCursor(rows)
			if err != nil {
				_ = rows.Close()
				panicOnFatal(err)
				return false
			}
			if edge != nil {
				page = append(page, edge)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			panicOnFatal(err)
			return false
		}
		// A deleted page is not EOF: later inventory IDs may still exist.
		endpointIDs := make([]string, 0, len(page)*2)
		for _, edge := range page {
			endpointIDs = append(endpointIDs, edge.From)
			if edge.To != "" && !graph.IsUnresolvedTarget(edge.To) {
				endpointIDs = append(endpointIDs, edge.To)
			}
		}
		endpoints := s.GetNodesByIDs(endpointIDs)
		for _, edge := range page {
			// The census may outlive a source node. The batch hydration already
			// checks this generation, avoiding a second node lookup per edge in
			// SQL while preserving the source-owned projection after deletions.
			if endpoints[edge.From] == nil {
				continue
			}
			if !yield(graph.ScopedEdgeRow{Edge: edge, Source: endpoints[edge.From], Target: endpoints[edge.To]}) {
				return false
			}
		}
	}
	return true
}

func scopedEdgeIDPageQuery(count int) string {
	// The generation index can make SQLite sort even a short IN list. Keep
	// generation equality exact, but drive these already-selected IDs by rowid.
	return `SELECT ` + lookupQualifiedEdgeCols + ` FROM edges AS e WHERE e.id IN (?` +
		strings.Repeat(",?", count-1) + `) AND +e.view_gen = ? ORDER BY e.id`
}

// streamScopedEdges drains one edge-kind cursor page by page, hydrating both
// endpoints per page. It reports false when the consumer stopped the sequence,
// true when the cursor is exhausted.
func (s *Store) streamScopedEdges(query string, args []any, maxID int64, yield func(graph.ScopedEdgeRow) bool) bool {
	return s.streamScopedEdgeRange(query, args, 0, maxID, yield)
}

// streamScopedEdgeRange is streamScopedEdges over the ids in (after, end].
func (s *Store) streamScopedEdgeRange(query string, args []any, after, end int64, yield func(graph.ScopedEdgeRow) bool) bool {
	lastID := after
	for lastID < end {
		pageArgs := append(append([]any(nil), args...), lastID, end, scopedProjectionPage)
		rows, err := s.db.Query(query, pageArgs...)
		if err != nil {
			panicOnFatal(err)
			return false
		}
		page := make([]*graph.Edge, 0, scopedProjectionPage)
		for rows.Next() {
			var edgeID int64
			edge, scanErr := s.scanEdgeCursor(edgeIDScanner{scanner: rows, id: &edgeID})
			if scanErr != nil {
				_ = rows.Close()
				panicOnFatal(scanErr)
				return false
			}
			lastID = edgeID
			if edge != nil {
				page = append(page, edge)
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			_ = rows.Close()
			panicOnFatal(rowsErr)
			return false
		}
		_ = rows.Close()
		if len(page) == 0 {
			return true
		}
		endpointIDs := make([]string, 0, len(page)*2)
		for _, edge := range page {
			endpointIDs = append(endpointIDs, edge.From)
			if edge.To != "" && !graph.IsUnresolvedTarget(edge.To) {
				endpointIDs = append(endpointIDs, edge.To)
			}
		}
		endpoints := s.GetNodesByIDs(endpointIDs)
		w := s.effectiveWithdrawn()
		for _, edge := range page {
			if w != nil {
				if src := endpoints[edge.From]; src == nil && w.idExcludedFallback(edge.From) {
					continue
				}
				if edge.To != "" {
					if dst := endpoints[edge.To]; dst == nil && w.idExcludedFallback(edge.To) {
						continue
					}
				}
				// Also reject edges whose hydrated endpoints were hidden by GetNodesByIDs.
				if endpoints[edge.From] == nil {
					if raw := s.Unfiltered().GetNode(edge.From); raw != nil && w.nodeExcluded(raw) {
						continue
					}
				}
				if edge.To != "" && endpoints[edge.To] == nil {
					if raw := s.Unfiltered().GetNode(edge.To); raw != nil && w.nodeExcluded(raw) {
						continue
					}
				}
			}
			if !yield(graph.ScopedEdgeRow{
				Edge: edge, Source: endpoints[edge.From], Target: endpoints[edge.To],
			}) {
				return false
			}
		}
		if len(page) < scopedProjectionPage {
			return true
		}
	}
	return true
}

type edgeIDScanner struct {
	scanner interface{ Scan(...any) error }
	id      *int64
}

func (s edgeIDScanner) Scan(dest ...any) error {
	all := make([]any, 0, len(dest)+1)
	all = append(all, s.id)
	all = append(all, dest...)
	return s.scanner.Scan(all...)
}

func scopedNodeProjectionQuery(
	repoPrefixes, filePaths []string,
	kind string,
	columns string,
	viewGen int64,
) (string, []any, bool) {
	reposJSON, haveRepos := projectionJSON(repoPrefixes)
	filesJSON, haveFiles := projectionJSON(filePaths)
	if !haveRepos && !haveFiles {
		return "", nil, false
	}
	if haveRepos && !haveFiles && kind != "" && len(repoPrefixes) == 1 && repoPrefixes[0] != "" {
		generationColumn := "n.view_gen"
		if viewGen == baseViewGeneration && (kind == string(graph.KindFile) || kind == string(graph.KindContract)) {
			// The base repository contains many ordinary symbols beside its
			// sparse file/contract kinds. Keep generation equality exact but
			// drive this cursor from the existing repo/kind keyset index.
			generationColumn = "+n.view_gen"
		}
		query := `SELECT ` + qualifiedNodeColumns("n", columns) +
			` FROM nodes AS n` +
			` WHERE n.repo_prefix = ? AND n.kind = ? AND ` + generationColumn + ` = ?` +
			` AND n.id > ? ORDER BY n.id LIMIT ?`
		return query, []any{repoPrefixes[0], kind, viewGen}, true
	}
	// FindFiles admits unowned rows beside a selected repository. A global
	// file-kind cursor still visits every repository before applying that
	// filter. Bound each repo-first arm, then merge in the same global ID
	// order. Positive generations and broader frontiers keep their old SQL.
	if haveRepos && !haveFiles && viewGen == baseViewGeneration && kind == string(graph.KindFile) {
		if query, args, ok := scopedBaseFileRepoUnionQuery(reposJSON, columns, kind, viewGen); ok {
			return query, args, true
		}
	}
	ctes := make([]string, 0, 2)
	joins := make([]string, 0, 2)
	args := make([]any, 0, 3)
	if haveFiles {
		ctes = append(ctes, `requested_files(file_path) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`)
		joins = append(joins, `JOIN requested_files AS f ON f.file_path = n.file_path`)
		args = append(args, filesJSON)
	}
	if haveRepos {
		ctes = append(ctes, `requested_repos(repo_prefix) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`)
		// +n.repo_prefix: keep repo-leading indexes OUT of this keyset query.
		// Its streaming contract rides on an id-ordered access path —
		// nodes_by_kind's (kind, id) entries, or the id-ordered PK scan —
		// and nodes_by_repo_kind's (repo, kind, id) order interleaves ids
		// across the requested repos, forcing the temp B-tree the round-5
		// lock forbids. The repo CTE stays a per-row filter here.
		joins = append(joins, `JOIN requested_repos AS r ON r.repo_prefix = +n.repo_prefix`)
		args = append(args, reposJSON)
	}
	kindPredicate := ""
	if kind != "" {
		kindPredicate = `n.kind = ? AND `
		args = append(args, kind)
	}
	// The generation binds ahead of the keyset arguments the pager appends.
	args = append(args, viewGen)
	query := `WITH ` + strings.Join(ctes, ", ") +
		` SELECT ` + qualifiedNodeColumns("n", columns) +
		` FROM nodes AS n ` + strings.Join(joins, " ") +
		` WHERE ` + kindPredicate + `n.view_gen = ? AND n.id > ? ORDER BY n.id LIMIT ?`
	return query, args, true
}

// At most sixteen repo-first arms keep SQL size/parameter count and the
// intermediate rows bounded. The pager still appends one cursor and limit.
const scopedBaseFileRepoUnionArms = 16

func scopedBaseFileRepoUnionQuery(reposJSON, columns, kind string, viewGen int64) (string, []any, bool) {
	var repos []string
	if err := json.Unmarshal([]byte(reposJSON), &repos); err != nil || len(repos) < 2 || len(repos) > scopedBaseFileRepoUnionArms {
		return "", nil, false
	}
	parameter := func(index int) string { return "?" + strconv.Itoa(index) }
	kindParam, generationParam := parameter(len(repos)+1), parameter(len(repos)+2)
	cursorParam, limitParam := parameter(len(repos)+3), parameter(len(repos)+4)
	ctes := make([]string, 0, len(repos))
	arms := make([]string, 0, len(repos))
	args := make([]any, 0, len(repos)+2)
	for i, repo := range repos {
		name := "repo_" + strconv.Itoa(i)
		ctes = append(ctes, name+` AS (SELECT `+qualifiedNodeColumns("n", columns)+
			` FROM nodes AS n WHERE n.repo_prefix = `+parameter(i+1)+
			` AND n.kind = `+kindParam+` AND +n.view_gen = `+generationParam+
			` AND n.id > `+cursorParam+` ORDER BY n.id LIMIT `+limitParam+`)`)
		arms = append(arms, `SELECT * FROM `+name)
		args = append(args, repo)
	}
	args = append(args, kind, viewGen)
	return `WITH ` + strings.Join(ctes, ", ") + ` ` + strings.Join(arms, ` UNION ALL `) +
		` ORDER BY id LIMIT ` + limitParam, args, true
}

// scopedEdgeProjectionQuery is the canonical exact-file path. The requested
// file CTE is deliberately the outer loop and edges_by_file is mandatory: an
// id-ordered edges_by_kind walk examines a whole corpus kind range merely to
// discover the handful of rows owned by the requested files.
func scopedEdgeProjectionQuery(
	repoPrefixes, filePaths []string,
	kind string,
	viewGen int64,
) (string, []any, bool) {
	if kind == "" {
		return "", nil, false
	}
	filesJSON, haveFiles := projectionJSON(filePaths)
	if !haveFiles {
		return scopedEdgeSourceProjectionQuery(repoPrefixes, filePaths, kind, viewGen, "")
	}
	reposJSON, haveRepos := projectionJSON(repoPrefixes)
	ctes := []string{`requested_files(file_path) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`}
	args := []any{filesJSON}
	repoPredicate := ""
	if haveRepos {
		ctes = append(ctes, `requested_repos(repo_prefix) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`)
		args = append(args, reposJSON)
		repoPredicate = ` AND n.repo_prefix IN (SELECT repo_prefix FROM requested_repos)`
	}
	args = append(args, kind, viewGen)
	query := `WITH ` + strings.Join(ctes, ", ") +
		` SELECT e.id, ` + lookupQualifiedEdgeCols +
		` FROM requested_files AS f` +
		` CROSS JOIN edges AS e INDEXED BY edges_by_file` +
		` CROSS JOIN nodes AS n` +
		` WHERE e.file_path = f.file_path AND e.kind = ?` +
		` AND n.id = e.from_id AND n.file_path = e.file_path` + repoPredicate +
		` AND e.view_gen = ? AND n.view_gen = e.view_gen` +
		` AND e.id > ? AND e.id <= ? ORDER BY e.id LIMIT ?`
	return query, args, true
}

// Index-only steps for scopedEdgeWalkSegment: the id OFFSET+1 entries past
// the cursor, among one kind's edges in every generation or among one
// generation's edges of every kind.
const (
	scopedEdgeKindStepSQL = `SELECT id FROM edges INDEXED BY edges_by_kind
WHERE kind = ? AND id > ? AND id <= ? ORDER BY id LIMIT 1 OFFSET ?`
	scopedEdgeGenerationStepSQL = `SELECT id FROM edges INDEXED BY edges_by_generation
WHERE view_gen = ? AND id > ? AND id <= ? ORDER BY id LIMIT 1 OFFSET ?`
	// Entries each index is probed for per segment: the first segment's
	// count, doubled per segment up to the cap.
	scopedEdgeWalkProbeFirstStep = 32
	scopedEdgeWalkProbeMaxStep   = 1 << 14
)

// scopedEdgeNextGenerationSQL seeks the lowest edge id of the next
// generation above the cursor.
const (
	scopedEdgeNextGenerationSQL = `SELECT view_gen, id FROM edges INDEXED BY edges_by_generation
WHERE view_gen > ? ORDER BY view_gen, id LIMIT 1`
	scopedEdgeWalkGenerationLimit = 64
)

// scopedEdgeRepositoryWalkPlan picks how a repository walk is driven: pinned
// to edgeIndex for the whole walk ("" leaves the plan to SQLite), or, when
// adaptive, pinned per segment by scopedEdgeWalkSegment.
//
// Left to the planner, the base walk goes through edges_by_generation, or for
// a dense kind under full statistics through the rowid itself, and reads every
// base edge past the cursor to find one kind. edges_by_kind reads only that
// kind, already in keyset order, but it cannot narrow view_gen, so it also
// reads the kind's edges in every other generation. When no other generation
// has an edge in the id range, the kind's range is a subset of the base range
// and edges_by_kind never reads more. Otherwise either index can be the far
// cheaper one, and which one can change along the id range.
//
// Overlay generations keep the planner's choice. Either index can be missing
// (edges_by_kind is bulk-droppable, edges_by_generation is optional) and
// INDEXED BY a missing index fails the read, so a missing index is never
// pinned.
func (s *Store) scopedEdgeRepositoryWalkPlan(maxID int64) (edgeIndex string, adaptive bool) {
	if s.viewGen != baseViewGeneration || !s.edgeKindIndexPresent() {
		return "", false
	}
	if !s.edgeGenerationIndexPresent() {
		return edgesByKindIndexName, false
	}
	// The census only picks a plan. On error the walk runs unpinned and
	// reports its own failure.
	inRange, err := s.scopedEdgeOtherGenerationAtOrBelow(maxID)
	if err != nil {
		return "", false
	}
	if !inRange {
		return edgesByKindIndexName, false
	}
	return "", true
}

// streamScopedRepositoryEdges walks one kind's edges of the repository scope
// in id order up to maxID, driven as scopedEdgeRepositoryWalkPlan chose. An
// adaptive walk goes segment by segment, each pinned to the index that
// covers it with fewer entries; the probes are bounded per segment, so the
// first page never waits on a probe of the whole id range.
func (s *Store) streamScopedRepositoryEdges(
	repoPrefixes []string,
	kind string,
	maxID int64,
	edgeIndex string,
	adaptive bool,
	yield func(graph.ScopedEdgeRow) bool,
) bool {
	if !adaptive {
		query, args, ok := scopedEdgeSourceProjectionQuery(repoPrefixes, nil, kind, s.viewGen, edgeIndex)
		return ok && s.streamScopedEdges(query, args, maxID, yield)
	}
	kindQuery, args, ok := scopedEdgeSourceProjectionQuery(repoPrefixes, nil, kind, s.viewGen, edgesByKindIndexName)
	if !ok {
		return false
	}
	genQuery, _, _ := scopedEdgeSourceProjectionQuery(repoPrefixes, nil, kind, s.viewGen, edgesByGenerationIndexName)
	after, budget := int64(0), int64(scopedEdgeWalkProbeFirstStep)
	for after < maxID {
		index, end, err := s.scopedEdgeWalkSegment(kind, after, maxID, budget)
		query := kindQuery
		switch {
		case err != nil:
			// The probe only picks a plan. On error the rest of the walk runs
			// unpinned and reports its own failure.
			query, _, _ = scopedEdgeSourceProjectionQuery(repoPrefixes, nil, kind, s.viewGen, "")
			end = maxID
		case index == edgesByGenerationIndexName:
			query = genQuery
		}
		if !s.streamScopedEdgeRange(query, args, after, end, yield) {
			return false
		}
		after, budget = end, min(2*budget, scopedEdgeWalkProbeMaxStep)
	}
	return true
}

// scopedEdgeWalkSegment picks the index for the next segment of a walk past
// after, and the segment's last id. Each index is probed, index-only, for
// the id of its budget-th entry past the cursor. An index whose range ends
// first covers the rest of the walk with fewer than budget entries and takes
// it. Otherwise the index whose budget-th entry lies further along takes the
// segment up to that entry: it reads budget entries there, and the other
// index more. So each segment reads no more than the cheaper index would, and
// the probes cost at most twice the segment's own entries.
func (s *Store) scopedEdgeWalkSegment(kind string, after, maxID, budget int64) (string, int64, error) {
	step := func(query string, key any) (int64, bool, error) {
		var id int64
		err := s.db.QueryRow(query, key, after, maxID, budget-1).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return id, err == nil, err
	}
	kindEnd, kindMore, err := step(scopedEdgeKindStepSQL, kind)
	if err != nil {
		return "", 0, err
	}
	if !kindMore {
		return edgesByKindIndexName, maxID, nil
	}
	baseEnd, baseMore, err := step(scopedEdgeGenerationStepSQL, s.viewGen)
	if err != nil {
		return "", 0, err
	}
	if !baseMore {
		return edgesByGenerationIndexName, maxID, nil
	}
	if baseEnd > kindEnd {
		return edgesByGenerationIndexName, baseEnd, nil
	}
	return edgesByKindIndexName, kindEnd, nil
}

// scopedEdgeOtherGenerationAtOrBelow reports whether a non-base generation
// holds an edge with id <= maxID. It takes one index seek per generation;
// past scopedEdgeWalkGenerationLimit generations it answers true.
func (s *Store) scopedEdgeOtherGenerationAtOrBelow(maxID int64) (bool, error) {
	after := baseViewGeneration
	for range scopedEdgeWalkGenerationLimit {
		var gen, id int64
		err := s.db.QueryRow(scopedEdgeNextGenerationSQL, after).Scan(&gen, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if id <= maxID {
			return true, nil
		}
		after = gen
	}
	return true, nil
}

// scopedEdgeSourceProjectionQuery preserves source-node ownership when edge
// provenance is not canonical. With a file frontier, explicit loop order
// prevents SQLite from satisfying ORDER BY through edges_by_kind and
// filtering the whole kind range after the fact. A repository walk with no
// frontier may be pinned to edgeIndex instead.
func scopedEdgeSourceProjectionQuery(
	repoPrefixes, filePaths []string,
	kind string,
	viewGen int64,
	edgeIndex string,
) (string, []any, bool) {
	if kind == "" {
		return "", nil, false
	}
	reposJSON, haveRepos := projectionJSON(repoPrefixes)
	filesJSON, haveFiles := projectionJSON(filePaths)
	if !haveRepos && !haveFiles {
		return "", nil, false
	}
	if !haveFiles {
		// Preserve the linear id-keyset repository walk. Forcing repository
		// nodes first would require a temp B-tree to restore e.id order on
		// every page, recreating the quadratic plan this projection replaced.
		//
		// edgeIndex, when set, pins the edge index that drives the walk;
		// streamScopedRepositoryEdges picks it.
		edgeSource := "edges AS e"
		if edgeIndex != "" {
			edgeSource += " INDEXED BY " + edgeIndex
		}
		query := `WITH requested_repos(repo_prefix) AS (` +
			`SELECT CAST(value AS TEXT) FROM json_each(?))` +
			` SELECT e.id, ` + lookupQualifiedEdgeCols +
			` FROM nodes AS n JOIN ` + edgeSource + ` ON e.from_id = n.id AND e.view_gen = n.view_gen` +
			` JOIN requested_repos AS r ON r.repo_prefix = n.repo_prefix` +
			` WHERE e.kind = ? AND e.view_gen = ? AND e.id > ? AND e.id <= ? ORDER BY e.id LIMIT ?`
		return query, []any{reposJSON, kind, viewGen}, true
	}

	ctes := []string{`requested_files(file_path) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`}
	args := []any{filesJSON}
	scopePredicate := `n.file_path = f.file_path`
	if haveRepos {
		ctes = append(ctes, `requested_repos(repo_prefix) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`)
		args = append(args, reposJSON)
		scopePredicate += ` AND n.repo_prefix IN (SELECT repo_prefix FROM requested_repos)`
	}
	args = append(args, kind, viewGen)
	query := `WITH ` + strings.Join(ctes, ", ") +
		` SELECT e.id, ` + lookupQualifiedEdgeCols +
		` FROM requested_files AS f` +
		` CROSS JOIN nodes AS n INDEXED BY nodes_by_file` +
		` CROSS JOIN edges AS e INDEXED BY edges_by_from` +
		` WHERE ` + scopePredicate + ` AND e.from_id = n.id AND e.kind = ?` +
		` AND n.view_gen = ? AND e.view_gen = n.view_gen` +
		` AND e.id > ? AND e.id <= ? ORDER BY e.id LIMIT ?`
	return query, args, true
}

func (s *Store) scopedEdgeFileProvenanceCanonical(
	repoPrefixes, filePaths, kinds []string,
	maxID int64,
) bool {
	filesJSON, haveFiles := projectionJSON(filePaths)
	kindsJSON, haveKinds := projectionJSON(kinds)
	if !haveFiles || !haveKinds {
		return false
	}
	reposJSON, haveRepos := projectionJSON(repoPrefixes)
	ctes := []string{
		`requested_files(file_path) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`,
		`requested_kinds(kind) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`,
	}
	args := []any{filesJSON, kindsJSON}
	repoPredicate := ""
	if haveRepos {
		ctes = append(ctes, `requested_repos(repo_prefix) AS (SELECT CAST(value AS TEXT) FROM json_each(?))`)
		args = append(args, reposJSON)
		repoPredicate = ` AND n.repo_prefix IN (SELECT repo_prefix FROM requested_repos)`
	}
	args = append(args, s.viewGen, maxID)
	query := `WITH ` + strings.Join(ctes, ", ") +
		` SELECT NOT EXISTS (` +
		`SELECT 1 FROM requested_files AS f` +
		` CROSS JOIN nodes AS n INDEXED BY nodes_by_file` +
		` CROSS JOIN edges AS e INDEXED BY edges_by_from` +
		` WHERE n.file_path = f.file_path AND e.from_id = n.id` +
		` AND e.kind IN (SELECT kind FROM requested_kinds)` + repoPredicate +
		` AND n.view_gen = ? AND e.view_gen = n.view_gen` +
		` AND e.id <= ? AND e.file_path <> n.file_path LIMIT 1)`
	var canonical bool
	if err := s.db.QueryRow(query, args...).Scan(&canonical); err != nil {
		panicOnFatal(err)
		return false
	}
	return canonical
}

var _ graph.ScopedProjectionSequencer = (*Store)(nil)
var _ graph.ScopedKindSummarySequencer = (*Store)(nil)
var _ graph.ScopedFileLocationSequencer = (*Store)(nil)
