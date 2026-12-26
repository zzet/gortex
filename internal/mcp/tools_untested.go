package mcp

import (
	"context"
	"sort"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
)

// handleGetUntestedSymbols returns non-test functions and methods that no
// test reaches via the call graph — the inverse of
// get_test_targets. Coverage follows calls/references in the candidates'
// ancestor closure, then marks the paths from discovered test functions and
// methods. Real foreign tests remain evidence; disconnected repositories do
// no coverage work. Non-test functions/methods outside those paths are uncovered.
//
// This is the "where should we add tests first" tool: results are sorted by
// fan_in descending so the most-used untested symbols surface at the top —
// they're the ones most likely to break something when changed without a
// safety net.
func (s *Server) handleGetUntestedSymbols(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := req.GetInt("limit", 50)
	if limit <= 0 {
		limit = 50
	}
	filePrefix := req.GetString("file_prefix", "")
	minFanIn := req.GetInt("min_fan_in", 0)

	// Candidate ownership is scoped before payloads cross the storage boundary.
	// Coverage and fan-in then follow only those identities' real callers,
	// retaining cross-repository evidence through the selected edge mask.
	reader := graph.BindReadContext(s.readerFor(ctx), ctx)
	opts, _ := s.scopeOptionsWithRepoNarrow(ctx, repoAllowFromContext(ctx))
	scope := graph.NodeScope{WorkspaceID: opts.WorkspaceID, ProjectID: opts.ProjectID, RepoAllow: opts.RepoAllow}
	candidates, err := untestedCandidates(ctx, reader, scope, filePrefix)
	if err != nil {
		return nil, err
	}
	covered, fanIn, err := candidateTestCoverage(ctx, reader, candidates)
	if err != nil {
		return nil, err
	}

	type untestedEntry struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Kind     string `json:"kind"`
		FilePath string `json:"file_path"`
		Line     int    `json:"line"`
		FanIn    int    `json:"fan_in"`
	}

	var entries []untestedEntry
	totalCandidates := len(candidates)
	for _, n := range candidates {
		if covered[n.ID] {
			continue
		}
		fi := fanIn[n.ID]
		if fi < minFanIn {
			continue
		}
		entries = append(entries, untestedEntry{
			ID:       n.ID,
			Name:     n.Name,
			Kind:     string(n.Kind),
			FilePath: n.FilePath,
			Line:     n.StartLine,
			FanIn:    fi,
		})
	}

	// Rank by fan_in desc, then file_path asc for stable ordering.
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].FanIn != entries[j].FanIn {
			return entries[i].FanIn > entries[j].FanIn
		}
		if entries[i].FilePath != entries[j].FilePath {
			return entries[i].FilePath < entries[j].FilePath
		}
		return entries[i].ID < entries[j].ID
	})
	totalUncovered := len(entries)
	if len(entries) > limit {
		entries = entries[:limit]
	}

	var coverageRatio float64
	if totalCandidates > 0 {
		coverageRatio = float64(totalCandidates-totalUncovered) / float64(totalCandidates)
	}

	return s.respondJSONOrTOON(ctx, req, map[string]any{
		"untested":         entries,
		"total_candidates": totalCandidates,
		"total_uncovered":  totalUncovered,
		"coverage_ratio":   coverageRatio,
		"truncated":        totalUncovered > len(entries),
	})
}

// reachableFromTests computes the set of symbol IDs reachable from any
// test function or method, following outgoing `calls` and
// `references` edges. One pass over the graph at O(V+E) beats
// per-symbol BFS which would be O(V·(V+E)).
//
// Test symbols are classified by graph.NodeIsTest — the indexer's is_test
// stamp (test-file location or a runner annotation such as Rust #[test]),
// then the canonical path predicate — so this agrees with every other
// consumer of that stamp across languages. Rust is narrower, matching
// candidateTestCoverage: only harness-attribute roots seed, and only
// qualifying calls edges propagate (rustCoverageCall), because the
// is_test stamp also covers every uncalled helper in a Rust tests/ file.
//
// Seeds the frontier via NodesByKind(function|method) so disk backends
// only materialise the two kinds rather than the whole node table.
// The test-file predicate is a Go string heuristic — the backend has
// no equivalent — so it stays in the post-filter.
//
// The BFS itself runs through graph.ReachableForwardByKinds when the
// backend implements it (one query per layer over the frontier
// IN-list instead of N+1 GetOutEdges round-trips). Falls back to
// the per-id GetOutEdges loop on backends that don't — an overlay
// view is one of those, so an overlay-active request walks the
// buffers edge by edge instead of the backend's index.
func reachableFromTests(g graph.Reader) map[string]bool {
	// Seed: every test function/method (graph.NodeIsTest). NodesByKind
	// pushes the kind filter into the backend; the test check stays Go.
	// Rust functions are held apart for harness-root classification.
	seeds := make([]string, 0)
	// Languages are recorded only for nodes the walk actually visits
	// (seeds first, then each layer's discoveries). A single Rust file
	// in a large Go/TS graph must not turn this into a whole-repo map.
	languages := make(map[string]string)
	var rustNodes []*graph.Node
	hasRust := false
	for _, kind := range []graph.NodeKind{graph.KindFunction, graph.KindMethod} {
		for n := range g.NodesByKind(kind) {
			if n == nil {
				continue
			}
			lang := n.Language
			if lang == "" && rustFilePath(n.FilePath) {
				lang = "rust"
			}
			if lang == "rust" {
				hasRust = true
				rustNodes = append(rustNodes, n)
				continue
			}
			if !graph.NodeIsTest(g, n) {
				continue
			}
			seeds = append(seeds, n.ID)
			languages[n.ID] = lang
		}
	}
	if hasRust {
		for id := range rustTestRoots(context.Background(), g, rustNodes) {
			seeds = append(seeds, id)
			languages[id] = "rust"
		}
	}
	if len(seeds) == 0 {
		return map[string]bool{}
	}

	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences}
	if !hasRust {
		if rf, ok := g.(graph.ReachableForwardByKinds); ok {
			if got := rf.ReachableForwardByKinds(seeds, kinds); got != nil {
				return got
			}
			return map[string]bool{}
		}
	}

	// Fallback (and the Rust path): layer-by-layer BFS with one batched
	// GetOutEdgesByNodeIDs per layer (the same IN-list shape as the
	// pushed-down walk), and endpoint languages for the layer resolved
	// in one batched lookup — never a point lookup per node or edge.
	// Rust-touching edges must additionally be qualifying calls; every
	// other edge keeps the legacy calls/references rule.
	covered := make(map[string]bool, len(seeds))
	frontier := make([]string, 0, len(seeds))
	for _, id := range seeds {
		if !covered[id] {
			covered[id] = true
			frontier = append(frontier, id)
		}
	}
	for len(frontier) > 0 {
		var layerEdges []*graph.Edge
		var unknown []string
		seenUnknown := make(map[string]bool)
		for _, edges := range g.GetOutEdgesByNodeIDs(frontier) {
			for _, e := range edges {
				if e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeReferences {
					continue
				}
				layerEdges = append(layerEdges, e)
				if _, ok := languages[e.To]; !ok && !seenUnknown[e.To] {
					seenUnknown[e.To] = true
					unknown = append(unknown, e.To)
				}
			}
		}
		if hasRust && len(unknown) > 0 {
			for id, n := range g.GetNodesByIDs(unknown) {
				if n != nil {
					lang := n.Language
					if lang == "" && rustFilePath(n.FilePath) {
						lang = "rust"
					}
					languages[id] = lang
				}
			}
			for _, id := range unknown {
				if _, ok := languages[id]; !ok {
					languages[id] = ""
				}
			}
		}
		next := frontier[:0:0]
		for _, e := range layerEdges {
			if hasRust && (languages[e.From] == "rust" || languages[e.To] == "rust") && !rustCoverageCall(e) {
				continue
			}
			if !covered[e.To] {
				covered[e.To] = true
				next = append(next, e.To)
			}
		}
		frontier = next
	}
	return covered
}

// collectFanInByKind returns the per-target incoming-edge count for
// every edge whose kind is in the allowlist. This is the whole-corpus
// reference helper; the scoped handler counts its candidate adjacency above.
// Backends can aggregate by kind; capability-less views stream the selected
// kinds through their own masks rather than materializing AllEdges.
func collectFanInByKind(g graph.Reader, kinds []graph.EdgeKind) map[string]int {
	if len(kinds) == 0 {
		return map[string]int{}
	}
	if ic, ok := g.(graph.InEdgeCounter); ok {
		if got := ic.InEdgeCountsByKind(kinds); got != nil {
			return got
		}
		return map[string]int{}
	}
	seen := make(map[graph.EdgeKind]bool, len(kinds))
	out := make(map[string]int)
	for _, kind := range kinds {
		if seen[kind] {
			continue
		}
		seen[kind] = true
		for edge := range g.EdgesByKind(kind) {
			if edge != nil {
				out[edge.To]++
			}
		}
	}
	return out
}
