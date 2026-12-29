package store_sqlite

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// projectionJSON returns a stable, duplicate-free JSON array suitable for a
// json_each CTE. One bound JSON value keeps every projection to a single SQL
// statement even when a workspace contains hundreds of repositories.
func projectionJSON(values []string) (string, bool) {
	if len(values) == 0 {
		return "", false
	}
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	sort.Strings(unique)
	data, err := json.Marshal(unique)
	if err != nil {
		panicOnFatal(err)
		return "", false
	}
	return string(data), true
}

// repoLanguageFileCountsSQL keeps requested repositories on the driving side.
// Without CROSS JOIN, SQLite can scan an entire generation before testing each
// requested prefix. Do not pin a physical index: bulk loads may drop nodes_by_repo.
const repoLanguageFileCountsSQL = `
WITH requested(repo_prefix) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
)
SELECT n.repo_prefix, n.file_path, n.language, COUNT(*)
FROM requested AS r
CROSS JOIN nodes AS n ON n.repo_prefix = r.repo_prefix
WHERE n.language <> ''
  AND n.kind <> ?
  AND (n.kind <> ? OR n.data_class IS NOT 'content')
  AND n.view_gen = ?
GROUP BY n.repo_prefix, n.file_path, n.language
ORDER BY n.repo_prefix, n.file_path, n.language`

// RepoLanguageFileCounts projects only the flat repository, file, language,
// kind, and data-class columns. Node.Meta, docs, signatures, and edges never
// cross the SQLite boundary.
func (s *Store) RepoLanguageFileCounts(repoPrefixes []string) []graph.RepoLanguageFileCount {
	if w := s.effectiveWithdrawn(); w != nil {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded {
			return nil
		}
	}
	reposJSON, ok := projectionJSON(repoPrefixes)
	if !ok {
		return nil
	}
	rows, err := s.db.Query(repoLanguageFileCountsSQL, reposJSON, string(graph.KindModule), string(graph.KindDoc), s.viewGen)
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()

	var out []graph.RepoLanguageFileCount
	for rows.Next() {
		var row graph.RepoLanguageFileCount
		if err := rows.Scan(&row.RepoPrefix, &row.FilePath, &row.Language, &row.Count); err != nil {
			panicOnFatal(err)
			return out
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		panicOnFatal(err)
	}
	return out
}

// Keep requested repositories driving the census, without pinning an index
// that a legitimate bulk-load window may have dropped.
const repoLanguageCountsSQL = `
WITH requested(repo_prefix) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
)
SELECT n.repo_prefix, n.language, COUNT(*)
FROM requested AS r
CROSS JOIN nodes AS n ON n.repo_prefix = r.repo_prefix
WHERE n.language <> ''
  AND (n.kind <> ? OR n.data_class IS NOT 'content')
  AND n.view_gen = ?
GROUP BY n.repo_prefix, n.language
ORDER BY n.repo_prefix, n.language`

// RepoLanguageCounts returns node-only language counts for all requested repos
// in one query. It deliberately does not touch the edges table (unlike
// RepoStats), and filters content sections using the promoted data_class column.
func (s *Store) RepoLanguageCounts(repoPrefixes []string) map[string]map[string]int {
	counts, err := s.RepoLanguageCountsContext(context.Background(), repoPrefixes)
	if err != nil {
		panicOnFatal(err)
		return map[string]map[string]int{}
	}
	return counts
}

// RepoLanguageCountsContext returns a complete census or an error. A canceled
// or failed read never returns partial counts that could admit enrichment.
func (s *Store) RepoLanguageCountsContext(ctx context.Context, repoPrefixes []string) (map[string]map[string]int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]map[string]int)
	if w := s.effectiveWithdrawn(); w != nil {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded {
			return out, nil
		}
	}
	reposJSON, ok := projectionJSON(repoPrefixes)
	if !ok {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, repoLanguageCountsSQL, reposJSON, string(graph.KindDoc), s.viewGen)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var repoPrefix, language string
		var count int
		if err := rows.Scan(&repoPrefix, &language, &count); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		byLanguage := out[repoPrefix]
		if byLanguage == nil {
			byLanguage = make(map[string]int)
			out[repoPrefix] = byLanguage
		}
		byLanguage[language] = count
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// RepoNodeIDsByKinds projects only node IDs for the full repository/kind set.
// Both filters are json_each CTEs, so changed-repo inference costs one indexed
// SQLite query instead of one node scan per repository.
func (s *Store) RepoNodeIDsByKinds(repoPrefixes []string, kinds []graph.NodeKind) []string {
	out, err := s.RepoNodeIDsByKindsContext(context.Background(), repoPrefixes, kinds)
	if err != nil {
		panicOnFatal(err)
	}
	return out
}

// RepoNodeIDsByKindsContext reports read errors to callers that require a complete projection.
func (s *Store) RepoNodeIDsByKindsContext(ctx context.Context, repoPrefixes []string, kinds []graph.NodeKind) ([]string, error) {
	if w := s.effectiveWithdrawn(); w != nil {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded {
			return nil, nil
		}
	}
	reposJSON, ok := projectionJSON(repoPrefixes)
	if !ok || len(kinds) == 0 {
		return nil, nil
	}
	kindValues := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		kindValues = append(kindValues, string(kind))
	}
	kindsJSON, ok := projectionJSON(kindValues)
	if !ok {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, repoNodeIDsByKindsQuery(), reposJSON, kindsJSON, s.viewGen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return out, err
		}
		out = append(out, id)
	}
	err = rows.Err()
	// The former ORDER BY n.id forced a temp B-tree over every matched row;
	// the ID contract is kept with a Go-side sort instead.
	sort.Strings(out)
	return out, err
}

// repoNodeIDsByKindsQuery and repoEdgesByKindsQuery are pure string builders
// (no I/O) so the plan-lock test can EXPLAIN the exact production SQL.
//
// Both drive REPO-FIRST through nodes_by_repo_kind: the flat kind index
// invites whole-kind-range scans that the repo filter then discards. The
// requested_repos CTE stays the driving (scanned) side by construction; the
// kind predicate is a plain IN so SQLite multi-seeks (repo_prefix, kind) —
// and, for edges, (from_key, kind) — per kind value. No SQL ORDER BY: both
// callers restore their ordering contract with a Go-side sort.
func repoNodeIDsByKindsQuery() string {
	return `
WITH requested_repos(repo_prefix) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
), requested_kinds(kind) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
)
SELECT n.id
FROM requested_repos AS r
CROSS JOIN requested_kinds AS k
CROSS JOIN nodes AS n INDEXED BY nodes_by_repo_kind
    ON n.repo_prefix = r.repo_prefix AND n.kind = k.kind AND n.view_gen = ?`
	// CROSS JOIN fixes the driving inputs; the index fence prevents a
	// histogram kind seek from discarding rows of unrelated repositories.
	// nodes_by_repo_kind is dense and always live, including empty prefixes
	// and bulk-load windows.
}

// RepoFilePaths projects only paths for file nodes in one repository/workspace.
// Language and extension predicates are evaluated by SQLite, so callers never
// materialize a workspace-wide KindFile snapshot merely to filter it in Go.
func (s *Store) RepoFilePaths(repoPrefix, workspaceID string, languages, extensions []string) []string {
	out, err := s.RepoFilePathsContext(context.Background(), repoPrefix, workspaceID, languages, extensions)
	if err != nil {
		panicOnFatal(err)
	}
	return out
}

// RepoFilePathsContext reports read errors to callers that require a complete projection.
func (s *Store) RepoFilePathsContext(ctx context.Context, repoPrefix, workspaceID string, languages, extensions []string) ([]string, error) {
	if w := s.effectiveWithdrawn(); w != nil && w.has(repoPrefix) {
		return nil, nil
	}
	const pathExpr = `COALESCE(NULLIF(n.file_path, ''), n.id)`
	var query strings.Builder
	query.WriteString(`SELECT DISTINCT ` + pathExpr + ` FROM nodes AS n WHERE n.repo_prefix = ? AND n.kind = 'file'`)
	args := []any{repoPrefix}
	if workspaceID != "" {
		query.WriteString(` AND n.workspace_id = ?`)
		args = append(args, workspaceID)
	}
	var predicates []string
	if values, ok := projectionJSON(languages); ok {
		predicates = append(predicates, `EXISTS (SELECT 1 FROM json_each(?) AS lang WHERE lower(n.language) = lower(CAST(lang.value AS TEXT)))`)
		args = append(args, values)
	}
	if values, ok := projectionJSON(normalizeProjectionExtensions(extensions)); ok {
		predicates = append(predicates, `EXISTS (SELECT 1 FROM json_each(?) AS ext WHERE lower(`+pathExpr+`) LIKE '%' || lower(CAST(ext.value AS TEXT)))`)
		args = append(args, values)
	}
	if len(predicates) > 0 {
		query.WriteString(` AND (` + strings.Join(predicates, ` OR `) + `)`)
	}
	query.WriteString(` AND n.view_gen = ?`)
	args = append(args, s.viewGen)
	query.WriteString(` ORDER BY ` + pathExpr)

	rows, err := s.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return out, err
		}
		out = append(out, path)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}

func normalizeProjectionExtensions(extensions []string) []string {
	out := make([]string, 0, len(extensions))
	for _, extension := range extensions {
		extension = strings.ToLower(strings.TrimSpace(extension))
		if extension == "" {
			continue
		}
		if !strings.HasPrefix(extension, ".") {
			extension = "." + extension
		}
		out = append(out, extension)
	}
	return out
}

// RepoNodesByKindsWithMetaKey performs one repository/workspace/kind query and
// returns only nodes carrying the requested metadata key.
func repoNodesByKindsWithMetaKeyQuery(withWorkspace bool) string {
	return repoNodesByKindsProjectionQuery(withWorkspace, qualifiedNodeColumns("n", lookupNodeCols))
}

// columns is a trusted internal projection; all candidate predicates stay shared.
func repoNodesByKindsProjectionQuery(withWorkspace bool, columns string) string {
	query := `
WITH requested_kinds(kind) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
), selected_ids(id) AS (
    SELECT candidate.id
    FROM requested_kinds AS k
    CROSS JOIN nodes AS candidate INDEXED BY nodes_by_repo_kind
        ON candidate.repo_prefix = ? AND candidate.kind = k.kind AND candidate.view_gen = ?
)
SELECT ` + columns + `
FROM selected_ids AS selected
CROSS JOIN nodes AS n ON n.id = selected.id AND n.view_gen = ?`
	if withWorkspace {
		query += ` WHERE n.workspace_id = ?`
	}
	return query
}

func (s *Store) RepoNodesByKindsWithMetaKey(repoPrefix, workspaceID string, kinds []graph.NodeKind, metaKey string) []*graph.Node {
	if len(kinds) == 0 || metaKey == "" {
		return nil
	}
	kindValues := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		kindValues = append(kindValues, string(kind))
	}
	kindsJSON, ok := projectionJSON(kindValues)
	if !ok {
		return nil
	}
	args := []any{kindsJSON, repoPrefix, s.viewGen, s.viewGen}
	if workspaceID != "" {
		args = append(args, workspaceID)
	}
	candidates := s.scanNodeQuery(repoNodesByKindsWithMetaKeyQuery(workspaceID != ""), args...)
	out := candidates[:0]
	for _, node := range candidates {
		if node == nil || node.Meta == nil {
			continue
		}
		if _, ok := node.Meta[metaKey]; ok {
			out = append(out, node)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

type repoPrefixedEdgeScanner struct {
	scanner interface{ Scan(...any) error }
	repo    *string
}

func (s repoPrefixedEdgeScanner) Scan(dest ...any) error {
	all := make([]any, 0, len(dest)+1)
	all = append(all, s.repo)
	all = append(all, dest...)
	return s.scanner.Scan(all...)
}

// RepoEdgesByKinds returns the requested repositories' source-owned edges in a
// single indexed join. Repository and kind sets are bound as JSON arrays, so
// the statement count remains one even for large workspaces and no edge source
// requires a follow-up node lookup.
func (s *Store) RepoEdgesByKinds(repoPrefixes []string, kinds []graph.EdgeKind) []graph.RepoEdgeRow {
	w := s.effectiveWithdrawn()
	if w != nil {
		var allExcluded bool
		repoPrefixes, allExcluded = w.filterRepos(repoPrefixes)
		if allExcluded {
			return nil
		}
	}
	reposJSON, ok := projectionJSON(repoPrefixes)
	if !ok || len(kinds) == 0 {
		return nil
	}
	kindValues := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		kindValues = append(kindValues, string(kind))
	}
	kindsJSON, ok := projectionJSON(kindValues)
	if !ok {
		return nil
	}
	query := repoEdgesByKindsQuery()
	if repoEdgesUseKindFirstPlan(kinds) {
		query = repoContractEdgesByKindsQuery()
	}
	read := s.newEdgeReader()
	args := []any{reposJSON, kindsJSON, s.viewGen}
	if w != nil {
		toPred, wArgs := w.edgeEndpointKeyNotWithdrawnSQL("e.to_key")
		query += ` WHERE ` + toPred
		args = append(args, wArgs...)
	}
	rows, err := s.db.Query(read.sql(query), args...)
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	defer rows.Close()

	var out []graph.RepoEdgeRow
	for rows.Next() {
		var repoPrefix string
		edge, err := read.scan(repoPrefixedEdgeScanner{scanner: rows, repo: &repoPrefix})
		if err != nil {
			panicOnFatal(err)
			return out
		}
		if edge == nil {
			continue
		}
		out = append(out, graph.RepoEdgeRow{RepoPrefix: repoPrefix, Edge: edge})
	}
	if err := rows.Err(); err != nil {
		panicOnFatal(err)
	}
	// The former six-column ORDER BY forced a temp B-tree over the whole
	// result; the ordering contract is restored in Go.
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.RepoPrefix != b.RepoPrefix {
			return a.RepoPrefix < b.RepoPrefix
		}
		if a.Edge.From != b.Edge.From {
			return a.Edge.From < b.Edge.From
		}
		if a.Edge.To != b.Edge.To {
			return a.Edge.To < b.Edge.To
		}
		if a.Edge.Kind != b.Edge.Kind {
			return a.Edge.Kind < b.Edge.Kind
		}
		if a.Edge.FilePath != b.Edge.FilePath {
			return a.Edge.FilePath < b.Edge.FilePath
		}
		return a.Edge.Line < b.Edge.Line
	})
	return out
}

func repoEdgesUseKindFirstPlan(kinds []graph.EdgeKind) bool {
	if len(kinds) == 0 {
		return false
	}
	for _, kind := range kinds {
		switch kind {
		case graph.EdgeProvides, graph.EdgeConsumes:
		default:
			return false
		}
	}
	return true
}

// repoContractEdgesByKindsQuery drives the two sparse durable contract-owner
// kinds before hydrating their source nodes. The generic query remains repository-first
// because common edge kinds can span most of the graph.
func repoContractEdgesByKindsQuery() string {
	return `
WITH requested_repos(repo_prefix) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
), requested_kinds(kind) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
)
SELECT n.repo_prefix,
       (SELECT text FROM symbol_ids WHERE key = e.from_key), (SELECT text FROM symbol_ids WHERE key = e.to_key), e.kind, (SELECT text FROM edge_paths WHERE key = e.file_key), e.line,
	       e.confidence, e.confidence_label, e.origin, e.tier,
	       e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source
FROM requested_kinds AS k
CROSS JOIN edges AS e ON e.kind = k.kind AND e.view_gen = ?
CROSS JOIN nodes AS n ON n.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND n.view_gen = e.view_gen
CROSS JOIN requested_repos AS r ON r.repo_prefix = n.repo_prefix`
}

func repoEdgesByKindsQuery() string {
	// r → n → k → e under CROSS JOIN (never reordered): every edge lookup is
	// a full (from_key, kind) seek on edges_by_from — the flat-kind global
	// range scan the old shape invited is structurally unreachable, and the
	// compound seek survives the node-first drive.
	return `
WITH requested_repos(repo_prefix) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
), requested_kinds(kind) AS (
    SELECT CAST(value AS TEXT) FROM json_each(?)
)
SELECT n.repo_prefix,
       (SELECT text FROM symbol_ids WHERE key = e.from_key), (SELECT text FROM symbol_ids WHERE key = e.to_key), e.kind, (SELECT text FROM edge_paths WHERE key = e.file_key), e.line,
	       e.confidence, e.confidence_label, e.origin, e.tier,
	       e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source
FROM requested_repos AS r
CROSS JOIN nodes AS n ON n.repo_prefix = r.repo_prefix AND n.view_gen = ?
CROSS JOIN requested_kinds AS k
CROSS JOIN edges AS e ON e.from_key = (SELECT key FROM symbol_ids WHERE text = n.id) AND e.kind = k.kind AND e.view_gen = n.view_gen`
}

var (
	_ graph.RepoLanguageFileCountReader = (*Store)(nil)
	_ graph.RepoLanguageCountReader     = (*Store)(nil)
	_ graph.RepoNodeKindIDReader        = (*Store)(nil)
	_ graph.RepoEdgeKindReader          = (*Store)(nil)
	_ graph.RepoFilePathReader          = (*Store)(nil)
	_ graph.RepoMetaNodeReader          = (*Store)(nil)
)

// publishedLanguageCountKey keys PublishedRepoLanguageCounts' memo.
type publishedLanguageCountKey struct {
	generation int64
	repoPrefix string
}

// PublishedRepoLanguageCounts is RepoLanguageCounts for one repository on
// this handle's generation, memoized on the shared store core. It is only
// for a published generation above the base: the caller asserts the
// generation is ready, and a ready generation's node rows never change (a
// retired generation's id is never reused). The base generation is mutable
// and is never memoized. Every working-tree build of every checkout stands
// on the same committed ancestry, and one count of a full dedicated
// generation reads all of its ~180k node rows (tens of seconds cold on the
// live store), so the count is paid once per generation per process instead
// of once per checkout and commit generation. The returned map is shared:
// callers must not modify it.
func (s *Store) PublishedRepoLanguageCounts(repoPrefix string) map[string]int {
	counts, err := s.PublishedRepoLanguageCountsContext(context.Background(), repoPrefix)
	if err != nil {
		panicOnFatal(err)
		return nil
	}
	return counts
}

// PublishedRepoLanguageCountsContext memoizes only a complete successful read.
// Cancellation is checked even on a cache hit; mutable base counts are uncached.
func (s *Store) PublishedRepoLanguageCountsContext(ctx context.Context, repoPrefix string) (map[string]int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.viewGen <= baseViewGeneration || s.coreless() {
		all, err := s.RepoLanguageCountsContext(ctx, []string{repoPrefix})
		if err != nil {
			return nil, err
		}
		return all[repoPrefix], nil
	}
	key := publishedLanguageCountKey{generation: s.viewGen, repoPrefix: repoPrefix}
	if cached, ok := s.publishedLanguageCounts.Load(key); ok {
		return cached.(map[string]int), nil
	}
	all, err := s.RepoLanguageCountsContext(ctx, []string{repoPrefix})
	if err != nil {
		return nil, err
	}
	counts := all[repoPrefix]
	if counts == nil {
		counts = map[string]int{}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	actual, _ := s.publishedLanguageCounts.LoadOrStore(key, counts)
	return actual.(map[string]int), nil
}

// generationPayloadPresenceSQL answers whether the handle's generation holds
// any node row and any edge row: two EXISTS probes, each one seek of an index
// leading with view_gen.
const generationPayloadPresenceSQL = `SELECT
  EXISTS(SELECT 1 FROM nodes WHERE view_gen = ?),
  EXISTS(SELECT 1 FROM edges WHERE view_gen = ?)`

// GenerationPayloadPresence reports whether this handle's generation carries
// node rows and edge rows of its own. A layer with neither (a clean commit
// generation, a dirty layer that only masks) can answer its row reads without
// SQL. On a read error it reports both present, so a caller never skips rows
// it could not prove absent.
func (s *Store) GenerationPayloadPresence() (nodes, edges bool) {
	if s.coreless() {
		return true, true
	}
	if err := s.db.QueryRow(generationPayloadPresenceSQL, s.viewGen, s.viewGen).Scan(&nodes, &edges); err != nil {
		return true, true
	}
	return nodes, edges
}
