package mcp

import (
	"context"
	"errors"
	"maps"
	"sort"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// handleGetRepoOutline returns a single-call narrative overview of the
// indexed codebase: primary languages, top communities, load-bearing
// hotspots, most-imported files, and entry points. It's the "new to this
// repo" tool — everything a reader wants to know about the codebase in one
// response without having to assemble it from graph_stats + analyze + manual
// inspection.
//
// Output is compact on purpose (a handful of each list) so it stays under
// ~1k tokens even on large repos. For deeper exploration, the agent
// follows up with smart_context, find_usages, etc. on specific symbols
// surfaced here.
func (s *Server) handleGetRepoOutline(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {

	// Bound sessions aggregate the request reader's scope in the backend.
	// Keep unbound sessions on the cached Stats / EdgeCount path.
	opts, bound := s.sessionScopeOptions(ctx)
	if bound {
		opts, _ = s.scopeOptionsWithRepoNarrow(ctx, repoAllowFromContext(ctx))
	}

	// Every node / edge read below goes through the request's reader, so
	// an overlay-active caller sees its own buffers. Hoisted once: the
	// outline touches the reader from several sections.
	reader := s.readerFor(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, cacheable := s.outlineCacheKey(reader, graph.NodeScope{WorkspaceID: opts.WorkspaceID, ProjectID: opts.ProjectID, RepoAllow: opts.RepoAllow}, bound)
	if cacheable {
		if payload, ok := s.outlineResponses.get(key); ok {
			if after, valid := s.outlineCacheKey(reader, graph.NodeScope{WorkspaceID: opts.WorkspaceID, ProjectID: opts.ProjectID, RepoAllow: opts.RepoAllow}, bound); valid && after == key && ctx.Err() == nil {
				return s.respondJSONOrTOON(ctx, req, payload)
			}
		}
	}
	payload, err := s.buildRepoOutline(ctx, reader, opts, bound)
	if err != nil {
		return nil, err
	}
	if cacheable && payload["status"] != "analysis_pending" {
		if after, valid := s.outlineCacheKey(reader, graph.NodeScope{WorkspaceID: opts.WorkspaceID, ProjectID: opts.ProjectID, RepoAllow: opts.RepoAllow}, bound); valid && after == key && ctx.Err() == nil && contractCoreReadError(ctx) == nil {
			s.outlineResponses.put(key, payload)
		}
	}
	return s.respondJSONOrTOON(ctx, req, payload)
}

const (
	outlineMostImportedLimit = 10
	// outlineImportTargetBatchSize bounds how many distinct import targets
	// one hydration read asks for. It is deliberately independent of the
	// communities candidate window: the two read different shapes.
	outlineImportTargetBatchSize = 128
)

type outlineLanguage struct {
	Name  string `json:"name"`
	Nodes int    `json:"nodes"`
}

func (s *Server) buildRepoOutline(ctx context.Context, reader graph.Reader, opts query.QueryOptions, bound bool) (map[string]any, error) {
	const (
		topHotspotsN    = 5
		topEntryPointsN = 10
		topLanguagesN   = 5
	)

	scope := graph.NodeScope{WorkspaceID: opts.WorkspaceID, ProjectID: opts.ProjectID, RepoAllow: opts.RepoAllow}
	var prepared *outlinePreparedSummary
	if key, ok := s.outlineCacheKey(reader, scope, bound); ok {
		if counts, ready := s.outlineResponses.getSummary(key); ready {
			if after, valid := s.outlineCacheKey(reader, scope, bound); valid && after == key {
				prepared = &counts
			}
		}
	}
	reader = graph.BindReadContext(reader, ctx)

	scopedNodes, _ := graph.BindReadContext(reader, ctx).(graph.ScopedOutlineNodeReader)
	var candidateErr error

	var scoped []*graph.Node
	var inScope map[string]bool
	var aggregated *graph.OutlineCounts
	if bound {
		if prepared != nil {
			aggregated = &prepared.counts
		} else if counts, ok, err := scopedOutlineCountsFor(reader, graph.NodeScope{
			WorkspaceID: opts.WorkspaceID, ProjectID: opts.ProjectID, RepoAllow: opts.RepoAllow,
		}); err != nil {
			return nil, err
		} else if ok {
			aggregated = &counts
		} else {
			// Overlays deliberately take the existing reader-based path.
			scoped = s.scopedNodesLight(ctx)
			inScope = make(map[string]bool, len(scoped))
			for _, n := range scoped {
				inScope[n.ID] = true
			}
		}
	}
	// The aggregate path resolves only analyzer and entry-point candidates.
	// Cache negative lookups as well, and stop community lookups as soon as
	// one member matches instead of fetching every member of large groups.
	checked := make(map[string]bool)
	candidateScope := make(map[string]bool)
	loadCandidates := func(ids []string) {
		for start := 0; start < len(ids); start += outlineCandidateBatchSize {
			chunk := ids[start:min(start+outlineCandidateBatchSize, len(ids))]
			var missing []string
			for _, id := range chunk {
				if !checked[id] {
					missing = append(missing, id)
					checked[id] = true
				}
			}
			if len(missing) > 0 {
				if scopedNodes != nil {
					ids, err := scopedNodes.OutlineNodeIDsInScope(scope, missing)
					candidateErr = errors.Join(candidateErr, err)
					for _, id := range ids {
						candidateScope[id] = true
					}
				} else {
					for id, n := range reader.GetNodesByIDs(missing) {
						candidateScope[id] = n != nil && opts.ScopeAllows(n)
					}
				}
			}
		}
	}
	allowsAny := func(ids []string) bool {
		if !bound {
			return true
		}
		allowed := inScope
		if aggregated != nil {
			loadCandidates(ids)
			allowed = candidateScope
		}
		for _, id := range ids {
			if allowed[id] {
				return true
			}
		}
		return false
	}

	// Language breakdown — computed from the scoped node set so the
	// counts reflect only the session's workspace.

	langCounts := make(map[string]int)
	totalScopedNodes := 0
	if aggregated != nil {
		maps.Copy(langCounts, aggregated.ByLanguage)
		totalScopedNodes = aggregated.TotalNodes
	} else if bound {
		for _, n := range scoped {
			if n.Language != "" {
				langCounts[n.Language]++
			}
		}
		totalScopedNodes = len(scoped)
	} else {
		// Unbound: Stats().ByLanguage already aggregates this server-
		// side; the cgo cost is one GROUP BY instead of one row per node.
		stats := reader.Stats()
		maps.Copy(langCounts, stats.ByLanguage)
		totalScopedNodes = stats.TotalNodes
	}
	var languages []outlineLanguage
	for name, n := range langCounts {
		languages = append(languages, outlineLanguage{Name: name, Nodes: n})
	}
	sort.Slice(languages, func(i, j int) bool {
		if languages[i].Nodes != languages[j].Nodes {
			return languages[i].Nodes > languages[j].Nodes
		}
		return languages[i].Name < languages[j].Name
	})
	primaryLang := ""
	if len(languages) > 0 {
		primaryLang = languages[0].Name
	}
	if len(languages) > topLanguagesN {
		languages = languages[:topLanguagesN]
	}

	// Edge count, bounded to edges whose endpoints are both in scope.
	// Unbound sessions never set inScope, so the count is exactly
	// the backend's EdgeCount() — an O(1) lookup that skips
	// materialising every edge over cgo.
	totalEdges := 0
	if aggregated != nil {
		totalEdges = aggregated.TotalEdges
	} else if inScope == nil {
		totalEdges = reader.EdgeCount()
	} else {
		// Repository scoping for outline is tracked separately from the
		// read-tool work; until then a bound session counts from the full scan.
		for _, e := range reader.AllEdges() {
			if !inScope[e.From] || !inScope[e.To] {
				continue
			}
			totalEdges++
		}
	}

	summary := map[string]any{
		"total_nodes":      totalScopedNodes,
		"total_edges":      totalEdges,
		"primary_language": primaryLang,
		"languages":        languages,
	}

	// Communities — top N by member count, filtered to communities
	// with at least one member inside the session's workspace.
	availability := s.ensureAnalysis()
	communitiesSection := map[string]any{"count": 0}
	if prepared != nil && prepared.communities != nil && availability.Ready {
		communitiesSection = prepared.communities
	} else if availability.Ready {
		var comms *analysis.CommunityResult
		generationCommunities := false
		if aggregated != nil {
			var err error
			comms, generationCommunities, err = s.outlineGenerationCommunities(ctx, reader, graph.NodeScope{
				WorkspaceID: opts.WorkspaceID, ProjectID: opts.ProjectID, RepoAllow: opts.RepoAllow,
			})
			if err != nil {
				return nil, err
			}
		}
		if !generationCommunities {
			comms = s.getCommunities()
		}
		if comms != nil && (generationCommunities || len(comms.Communities) > 0) {
			sorted := make([]analysis.Community, 0, len(comms.Communities))
			if generationCommunities {
				sorted = append(sorted, comms.Communities...)
			} else if aggregated != nil {
				sorted = outlineCommunitiesInScope(comms.Communities, loadCandidates, candidateScope)
			} else {
				for _, c := range comms.Communities {
					if allowsAny(c.Members) {
						sorted = append(sorted, c)
					}
				}
			}
			communitiesSection = outlineCommunitySection(sorted, comms.Modularity)
		}

	}

	// Hotspots — load-bearing symbols by fan-in/out/crossings. Use a low
	// threshold to ensure we get the top N regardless of repo size.
	// Post-filtered to the session's workspace.
	hotspotsSection := []map[string]any{}
	var hs []analysis.HotspotEntry
	if availability.Ready {
		hs = s.outlineHotspots()
	}
	for i, h := range hs {
		if len(hotspotsSection) >= topHotspotsN {
			break
		}
		if aggregated != nil && i%outlineCandidateBatchSize == 0 {
			// Resolve one ranked head at a time; stop once the outline has
			// enough visible hotspots rather than hydrating the entire list.
			end := min(i+outlineCandidateBatchSize, len(hs))
			ids := make([]string, 0, end-i)
			for _, candidate := range hs[i:end] {
				ids = append(ids, candidate.ID)
			}
			loadCandidates(ids)
		}
		if bound && !allowsAny([]string{h.ID}) {
			continue
		}
		hotspotsSection = append(hotspotsSection, map[string]any{
			"id":               h.ID,
			"name":             h.Name,
			"kind":             h.Kind,
			"file_path":        h.FilePath,
			"fan_in":           h.FanIn,
			"fan_out":          h.FanOut,
			"complexity_score": h.ComplexityScore,
		})
	}

	imported := []map[string]any(nil)
	var entries []map[string]any
	if aggregated != nil {
		counts := make(map[string]int, len(aggregated.FileImports))
		for _, row := range aggregated.FileImports {
			counts[row.FilePath] = row.Count
		}
		if prepared != nil {
			imported = prepared.imports
		} else {
			imported = rankImportedFiles(counts, outlineMostImportedLimit)
		}
		if scopedNodes != nil {
			mains, err := scopedNodes.OutlineNodesByName(scope, "main")
			if err != nil {
				return nil, err
			}
			entries = entryPointsForNodes(mains, nil, topEntryPointsN)
		} else {
			mains := reader.FindNodesByName("main")
			ids := make([]string, 0, len(mains))
			for _, n := range mains {
				if n != nil {
					ids = append(ids, n.ID)
				}
			}
			for id, n := range reader.GetNodesByIDs(ids) {
				candidateScope[id] = opts.ScopeAllows(n)
			}
			entries = entryPointsForNodes(mains, candidateScope, topEntryPointsN)
		}
	} else {
		var importErr error
		imported, importErr = mostImportedFiles(ctx, reader, inScope, outlineMostImportedLimit)
		if importErr != nil {
			return nil, importErr
		}
		entries = entryPoints(reader, inScope, topEntryPointsN)
	}
	if candidateErr != nil {
		return nil, candidateErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{
		"summary":             summary,
		"communities":         communitiesSection,
		"hotspots":            hotspotsSection,
		"most_imported_files": imported,
		"entry_points":        entries,
	}
	if !availability.Ready {
		availability.markPending(out, "communities", "hotspots")
	}
	return out, nil
}

// outlineCommunitySection shares the exact legacy ranking/tie behavior with
// explicit summary preparation; only the small final section is retained.
func outlineCommunitySection(sorted []analysis.Community, modularity float64) map[string]any {
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Size > sorted[j].Size })
	top := sorted
	if len(top) > 5 {
		top = top[:5]
	}
	return map[string]any{"count": len(sorted), "modularity": modularity, "top": topCommunitiesSummary(top)}
}

// topCommunitiesSummary shapes a subset of communities for the outline.
// Trimmed from the full Community struct (members can be thousands of IDs)
// to just label, size, and cohesion — enough for the reader to decide
// whether to drill into that subsystem.
func topCommunitiesSummary(comms []analysis.Community) []map[string]any {
	out := make([]map[string]any, 0, len(comms))
	for _, c := range comms {
		out = append(out, map[string]any{
			"id":       c.ID,
			"label":    c.Label,
			"size":     c.Size,
			"cohesion": c.Cohesion,
		})
	}
	return out
}

// mostImportedFiles ranks files by incoming `imports` edges. This surfaces
// the shared modules — packages everyone reaches for — which is a strong
// "here's where the gravity lives" signal for newcomers.
// inScope, when non-nil, bounds the ranking to imports whose target
// node is inside the session's workspace.
//
// Picks the FileImportAggregator capability when the backend
// implements it (one server-side aggregate ships back the per-file count
// instead of materialising every edge over cgo just to bucket).
// An unbound contract-core reader has no file aggregate but does implement
// InEdgeCounter: count only the imports kind, then hydrate the distinct
// targets in bounded batches instead of one point lookup per import edge.
// Scoped requests (a non-nil scope) and readers with neither capability take
// the AllEdges-driven loop.
func mostImportedFiles(ctx context.Context, g graph.Reader, inScope map[string]bool, topN int) ([]map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	counts := make(map[string]int)
	if ag, ok := g.(graph.FileImportAggregator); ok {
		var scope []string
		if inScope != nil {
			scope = make([]string, 0, len(inScope))
			for id := range inScope {
				scope = append(scope, id)
			}
			// An empty inScope means "nothing matches" — the
			// aggregator contract maps that to nil so we never
			// fire a whole-graph scan on a bound session.
			if len(scope) == 0 {
				scope = []string{}
			}
		}
		for _, r := range ag.FileImportCounts(scope) {
			counts[r.FilePath] = r.Count
		}
		return rankImportedFiles(counts, topN), nil
	}
	// A non-nil scope, even an empty one, is a bound request: it must not
	// count the whole store, so only the truly unbound path takes the kind
	// counter.
	if inScope == nil {
		if ic, ok := g.(graph.InEdgeCounter); ok {
			return unboundImportedFiles(ctx, g, ic, topN)
		}
	}

	// Fallback for readers without the import aggregate; outline scoping is
	// tracked separately from the read-tool work.
	for _, e := range g.AllEdges() {
		if e.Kind != graph.EdgeImports {
			continue
		}
		target := g.GetNode(e.To)
		if target == nil {
			continue
		}
		if inScope != nil && !inScope[target.ID] {
			continue
		}
		// Aggregate at the file level. For Import-kind nodes the node's
		// FilePath is the file being imported; for File-kind nodes the
		// ID is already the path.
		path := target.FilePath
		if path == "" {
			path = target.ID
		}
		counts[path]++
	}

	return rankImportedFiles(counts, topN), nil
}

// unboundImportedFiles counts the imports kind once, then maps the distinct
// target IDs to files in bounded batches. The count finishes before any
// target read, so no target query is issued from inside an open edge
// iterator. Each present target contributes its edge count; an absent target
// is skipped exactly as the per-edge fallback skipped it.
func unboundImportedFiles(ctx context.Context, g graph.Reader, ic graph.InEdgeCounter, topN int) ([]map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	perTarget := ic.InEdgeCountsByKind([]graph.EdgeKind{graph.EdgeImports})
	// Cancellation or a recorded classification failure aborts the count and
	// leaves a partial map; never hydrate or rank it as a complete answer.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := contractCoreReadError(ctx); err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	ids := make([]string, 0, outlineImportTargetBatchSize)
	flush := func() error {
		if len(ids) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		nodes, err := unboundImportTargets(ctx, g, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			target := nodes[id]
			if target == nil {
				continue
			}
			path := target.FilePath
			if path == "" {
				path = target.ID
			}
			counts[path] += perTarget[id]
		}
		ids = ids[:0]
		return nil
	}
	for id := range perTarget {
		ids = append(ids, id)
		if len(ids) == outlineImportTargetBatchSize {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return rankImportedFiles(counts, topN), nil
}

// unboundImportTargets hydrates one bounded target batch through the same
// selected reader. The checked batch read is preferred; a reader without it
// still observes cancellation between batches.
func unboundImportTargets(ctx context.Context, g graph.Reader, ids []string) (map[string]*graph.Node, error) {
	if checked, ok := g.(boundedReadsContextNodes); ok {
		return checked.GetNodesByIDsContext(ctx, ids)
	}
	nodes := g.GetNodesByIDs(ids)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nodes, nil
}

func rankImportedFiles(counts map[string]int, topN int) []map[string]any {
	type fileCount struct {
		path  string
		count int
	}
	var ranked []fileCount
	for p, c := range counts {
		ranked = append(ranked, fileCount{path: p, count: c})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].count != ranked[j].count {
			return ranked[i].count > ranked[j].count
		}
		return ranked[i].path < ranked[j].path
	})
	if len(ranked) > topN {
		ranked = ranked[:topN]
	}

	out := make([]map[string]any, 0, len(ranked))
	for _, r := range ranked {
		out = append(out, map[string]any{
			"path":         r.path,
			"import_count": r.count,
		})
	}
	return out
}

// entryPoints finds likely program entry points: functions named `main`
// (the Go / Rust / C convention) and top-level functions with no callers
// in files named `main.*` or `cmd/**`. Good enough for the outline; a
// fuller process-based walk is what `get_processes` does separately.
//
// Lookup goes through FindNodesByName so the name index runs server-
// side on disk backends — the legacy nodes-slice walk pulled the whole
// node table just to keep the ~10 nodes literally named "main". When
// an inScope filter is supplied (bound session), it's applied after
// the name lookup so a bound session never sees mains from other
// workspaces.
func entryPoints(g graph.Reader, inScope map[string]bool, topN int) []map[string]any {
	return entryPointsForNodes(g.FindNodesByName("main"), inScope, topN)
}

func entryPointsForNodes(nodes []*graph.Node, inScope map[string]bool, topN int) []map[string]any {
	type ep struct {
		id       string
		name     string
		filePath string
	}
	var out []ep
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod {
			continue
		}
		if inScope != nil && !inScope[n.ID] {
			continue
		}
		out = append(out, ep{id: n.ID, name: n.Name, filePath: n.FilePath})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].filePath < out[j].filePath
	})
	if len(out) > topN {
		out = out[:topN]
	}

	shaped := make([]map[string]any, 0, len(out))
	for _, e := range out {
		shaped = append(shaped, map[string]any{
			"id":        e.id,
			"name":      e.name,
			"file_path": e.filePath,
		})
	}
	return shaped
}
