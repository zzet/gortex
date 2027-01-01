//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func adaptiveServer(t *testing.T, g graph.Store) *Server {
	t.Helper()
	eng := query.NewEngine(g)
	eng.SetSearch(search.NewNull())
	return NewServer(eng, g, nil, nil, zap.NewNop(), nil)
}

func addCallerNode(g graph.Store, id, file string, line int) *graph.Node {
	n := &graph.Node{
		ID: id, Kind: graph.KindFunction, Name: id[strings.LastIndex(id, "::")+2:],
		FilePath: file, StartLine: line,
	}
	g.AddNode(n)
	return n
}

func adaptiveExampleStore(t *testing.T) (graph.Store, string) {
	t.Helper()
	g := graph.New()
	const targetID = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: targetID, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go", StartLine: 5})
	addCallerNode(g, "pkg/strong.go::Strong", "pkg/strong.go", 10)
	addCallerNode(g, "pkg/inferred.go::Inferred", "pkg/inferred.go", 20)
	addCallerNode(g, "pkg/text.go::Text", "pkg/text.go", 30)
	addCallerNode(g, "pkg/raw.go::Raw", "pkg/raw.go", 40)
	addCallerNode(g, "pkg/candidate.go::Candidate", "pkg/candidate.go", 50)
	g.AddBatch(nil, []*graph.Edge{
		{From: "pkg/strong.go::Strong", To: targetID, Kind: graph.EdgeCalls, FilePath: "pkg/strong.go", Line: 11, Origin: graph.OriginLSPResolved, Confidence: 1},
		{From: "pkg/inferred.go::Inferred", To: targetID, Kind: graph.EdgeCalls, FilePath: "pkg/inferred.go", Line: 21, Origin: graph.OriginASTInferred, Confidence: 0.7},
		{From: "pkg/text.go::Text", To: targetID, Kind: graph.EdgeCalls, FilePath: "pkg/text.go", Line: 31, Origin: graph.OriginTextMatched},
		{From: "pkg/raw.go::Raw", To: targetID, Kind: graph.EdgeCalls, FilePath: "pkg/raw.go", Line: 41},
		{From: "pkg/candidate.go::Candidate", To: "unresolved::Target", Kind: graph.EdgeCalls, FilePath: "pkg/candidate.go", Line: 51},
	})
	return g, targetID
}

func edgeRowsOf(t *testing.T, resp map[string]any) []map[string]any {
	t.Helper()
	raw, _ := resp["edges"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(map[string]any)
		require.True(t, ok)
		out = append(out, m)
	}
	return out
}

func edgeFromOrder(rows []map[string]any) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, fmt.Sprint(row["from"]))
	}
	return out
}

func TestFindUsages_AdaptivePolicyExampleAndFormats(t *testing.T) {
	g, targetID := adaptiveExampleStore(t)
	srv := adaptiveServer(t, g)

	def := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{"id": targetID}))
	edges := edgeRowsOf(t, def)
	require.Len(t, edges, 3)
	assert.Equal(t, []string{"pkg/strong.go::Strong", "pkg/inferred.go::Inferred", "pkg/raw.go::Raw"}, edgeFromOrder(edges))
	assert.Equal(t, graph.OriginLSPResolved, edges[0]["origin"])
	assert.Equal(t, graph.OriginASTInferred, edges[1]["origin"])
	assert.Equal(t, graph.OriginTextMatched, edges[2]["origin"])
	assert.Equal(t, true, edges[2]["origin_unstamped"], "unstamped legacy binding must stay identifiable on the wire")
	assert.Equal(t, "heuristic", edges[2]["tier"])
	assert.EqualValues(t, 1, def["heuristic_suppressed"])
	assert.EqualValues(t, 1, def["text_matched_suppressed"])
	assert.EqualValues(t, 1, def["name_only_candidates"])
	assert.Equal(t, `1 weaker match left out; min_tier:"text_matched" shows it`, def["suppression_caveat"])
	for _, hidden := range []string{"pkg/text.go::Text", "pkg/candidate.go::Candidate"} {
		assert.NotContains(t, fmt.Sprint(def["nodes"]), hidden, "hidden row leaked: %s", hidden)
	}
	_, hasCaveat := def["caveat"]
	assert.False(t, hasCaveat, "resolved readings mean the result is not all-name-match weak")

	// Compact / GCX / TOON carry counts, the uncertainty marker and the expansion cue.
	compact := findUsagesText(t, srv, map[string]any{"id": targetID, "compact": true})
	assert.Contains(t, compact, "hidden: 1 omitted by adaptive selection (1 known text_matched)")
	assert.Contains(t, compact, "1 unbound name-only candidates")
	assert.Contains(t, compact, "unverified: 1 unstamped legacy binding(s) (origin_unstamped)")
	assert.NotContains(t, compact, "pkg/text.go")
	assert.Contains(t, compact, "Inferred pkg/inferred.go")
	assert.Contains(t, compact, "Raw pkg/raw.go")

	gcx := findUsagesText(t, srv, map[string]any{"id": targetID, "format": "gcx"})
	for _, want := range []string{"heuristic_suppressed=1", "text_matched_suppressed=1", "name_only_candidates=1", "origin_unstamped", "1 weaker match left out"} {
		assert.Contains(t, gcx, want)
	}
	assert.Contains(t, gcx, "pkg/inferred.go::Inferred")
	assert.Contains(t, gcx, "pkg/raw.go::Raw")
	assert.NotContains(t, gcx, "pkg/text.go::Text")

	toon := findUsagesText(t, srv, map[string]any{"id": targetID, "format": "toon"})
	for _, want := range []string{"heuristic_suppressed: 1", "text_matched_suppressed: 1", "name_only_candidates: 1", "origin_unstamped: true", "1 weaker match left out"} {
		assert.Contains(t, toon, want)
	}

	// Explicit text expansion returns all bound rows plus the projected
	// candidate row, with no suppression counters.
	expanded := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
		"id": targetID, "min_tier": graph.OriginTextMatched, "limit": 0, "max_bytes": 0,
	}))
	expandedEdges := edgeRowsOf(t, expanded)
	require.Len(t, expandedEdges, 5)
	nameOnly := 0
	rawMarked := 0
	for _, e := range expandedEdges {
		if e["name_only"] == true {
			nameOnly++
			assert.Equal(t, graph.OriginTextMatched, e["origin"])
			assert.Equal(t, targetID, e["to"])
		}
		if e["from"] == "pkg/raw.go::Raw" {
			rawMarked++
			assert.EqualValues(t, true, e["origin_unstamped"])
		}
	}
	assert.Equal(t, 1, nameOnly)
	assert.Equal(t, 1, rawMarked)
	assert.Nil(t, expanded["heuristic_suppressed"])
	assert.Nil(t, expanded["text_matched_suppressed"])
	assert.Nil(t, expanded["suppression_caveat"], "nothing is left out")
	assert.EqualValues(t, 1, expanded["name_only_candidates"])
	assert.EqualValues(t, 5, expanded["total_edges"])

	byFile := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{"id": targetID, "group_by": "file"}))
	assert.Equal(t, def["suppression_caveat"], byFile["suppression_caveat"])

	// Grouped output carries the row marker and the unstamped distinction.
	grouped := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
		"id": targetID, "min_tier": graph.OriginTextMatched, "group_by": "file",
	}))
	groups, _ := grouped["groups"].([]any)
	require.NotEmpty(t, groups)
	foundCandidate := false
	foundRaw := false
	for _, rawGroup := range groups {
		gm := rawGroup.(map[string]any)
		for _, rawUse := range gm["uses"].([]any) {
			u := rawUse.(map[string]any)
			if u["name_only"] == true {
				foundCandidate = true
				assert.Equal(t, graph.OriginTextMatched, u["origin"])
				assert.Equal(t, "heuristic", u["tier"])
				assert.NotEmpty(t, u["confidence_label"])
			}
			if u["symbol_id"] == "pkg/raw.go::Raw" {
				foundRaw = true
				assert.EqualValues(t, true, u["origin_unstamped"], "grouped wire must preserve unstamped uncertainty")
			}
		}
	}
	assert.True(t, foundCandidate, "grouped expansion must carry the projected candidate row")
	assert.True(t, foundRaw, "grouped expansion must carry the unstamped row")
}

func TestRelationsFacade_AdaptiveSelection(t *testing.T) {
	g, targetID := adaptiveExampleStore(t)
	srv := adaptiveServer(t, g)
	ctx := WithSessionID(context.Background(), "relations-adaptive")
	call := facadeFrameCaller(t, srv, ctx)
	for i, op := range []string{"usages", "callers"} {
		res := call(10+i, "relations", map[string]any{
			"operation": op,
			"target":    map[string]any{"symbol": targetID},
			"options":   map[string]any{"limit": 0, "max_bytes": 0},
			"output":    map[string]any{"format": "json"},
		})
		require.False(t, res.IsError, toolResultText(res))
		var resp map[string]any
		require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &resp))
		edges := edgeRowsOf(t, resp)
		require.Len(t, edges, 3, "%s must apply the revised adaptive selection", op)
		assert.EqualValues(t, 1, resp["heuristic_suppressed"], op)
		assert.EqualValues(t, 1, resp["text_matched_suppressed"], op)
		assert.EqualValues(t, 1, resp["name_only_candidates"], op)
		foundUnstamped := false
		for _, e := range edges {
			if e["origin_unstamped"] == true {
				foundUnstamped = true
			}
		}
		assert.True(t, foundUnstamped, "%s must expose indeterminate legacy bindings", op)
	}
}

func TestGetCallers_AdaptivePolicyExample(t *testing.T) {
	g, targetID := adaptiveExampleStore(t)
	srv := adaptiveServer(t, g)

	def := decodeJSONResult(t, callTool(t, srv, "get_callers", map[string]any{"id": targetID}))
	edges := edgeRowsOf(t, def)
	require.Len(t, edges, 3)
	assert.Equal(t, []string{"pkg/strong.go::Strong", "pkg/inferred.go::Inferred", "pkg/raw.go::Raw"}, edgeFromOrder(edges))
	assert.Equal(t, targetID, def["seed_id"])
	assert.EqualValues(t, 1, def["heuristic_suppressed"])
	assert.EqualValues(t, 1, def["text_matched_suppressed"])
	assert.EqualValues(t, 1, def["name_only_candidates"])

	expanded := decodeJSONResult(t, callTool(t, srv, "get_callers", map[string]any{
		"id": targetID, "min_tier": graph.OriginTextMatched, "limit": 0, "max_bytes": 0,
	}))
	require.Len(t, edgeRowsOf(t, expanded), 5)
	assert.EqualValues(t, 1, expanded["name_only_candidates"])
	assert.EqualValues(t, 5, expanded["total_edges"])

	gcx := findUsagesTextForTool(t, srv, "get_callers", map[string]any{"id": targetID, "format": "gcx"})
	for _, want := range []string{"heuristic_suppressed=1", "text_matched_suppressed=1", "name_only_candidates=1", "origin_unstamped", "1 weaker match left out"} {
		assert.Contains(t, gcx, want)
	}
	assert.Contains(t, gcx, "pkg/inferred.go::Inferred")

	expandedGCX := findUsagesTextForTool(t, srv, "get_callers", map[string]any{
		"id": targetID, "min_tier": graph.OriginTextMatched, "limit": 0, "max_bytes": 0, "format": "gcx",
	})
	assert.Contains(t, expandedGCX, "count=5")
	assert.Contains(t, expandedGCX, "origin_unstamped")
}

func TestGetCallers_ExpandedCandidateCapGCXTotal(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	for i := range 2 {
		file := fmt.Sprintf("pkg/bound%03d.go", i)
		addCallerNode(g, file+"::Use", file, 1)
		g.AddEdge(&graph.Edge{From: file + "::Use", To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginLSPResolved})
	}
	for i := range 300 {
		file := fmt.Sprintf("pkg/cand%03d.go", i)
		addCallerNode(g, file+"::Use", file, 1)
		g.AddEdge(&graph.Edge{From: file + "::Use", To: "unresolved::Target", Kind: graph.EdgeCalls, FilePath: file, Line: 2})
	}
	srv := adaptiveServer(t, g)
	gcx := findUsagesTextForTool(t, srv, "get_callers", map[string]any{
		"id": target, "min_tier": graph.OriginTextMatched, "limit": 0, "max_bytes": 0, "format": "gcx",
	})
	assert.Contains(t, gcx, "count=202", "200 projected candidates + 2 bound callers")
	assert.Contains(t, gcx, "total_edges=302", "GCX caller pre-cap total includes omitted candidates")
	assert.Contains(t, gcx, "truncated=true")
}

func findUsagesTextForTool(t *testing.T, srv *Server, tool string, args map[string]any) string {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	var (
		res *mcplib.CallToolResult
		err error
	)
	switch tool {
	case "find_usages":
		res, err = srv.handleFindUsages(t.Context(), req)
	case "get_callers":
		res, err = srv.handleGetCallers(t.Context(), req)
	default:
		t.Fatalf("unsupported tool %q", tool)
	}
	require.NoError(t, err)
	require.False(t, res.IsError)
	return res.Content[0].(mcplib.TextContent).Text
}

// The strongest row must be filtered before choosing adaptive selection: a
// row the caller filtered away cannot hide the weaker rows that survive.
func TestFindUsages_RowFiltersRunBeforeAdaptiveSelection(t *testing.T) {
	t.Run("return_usage", func(t *testing.T) {
		g := graph.New()
		const target = "pkg/target.go::Target"
		g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
		addCallerNode(g, "pkg/strong.go::Strong", "pkg/strong.go", 1)
		addCallerNode(g, "pkg/weak.go::Weak", "pkg/weak.go", 1)
		g.AddBatch(nil, []*graph.Edge{
			{From: "pkg/strong.go::Strong", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/strong.go", Line: 2,
				Origin: graph.OriginLSPResolved, Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageDiscarded}},
			{From: "pkg/weak.go::Weak", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/weak.go", Line: 2,
				Origin: graph.OriginTextMatched, Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageAssigned}},
		})
		resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "find_usages", map[string]any{
			"id": target, "return_usage": graph.ReturnUsageAssigned,
		}))
		edges := edgeRowsOf(t, resp)
		require.Len(t, edges, 1)
		assert.Equal(t, "pkg/weak.go::Weak", edges[0]["from"])
		assert.Nil(t, resp["heuristic_suppressed"])
	})

	t.Run("context", func(t *testing.T) {
		g := graph.New()
		const target = "pkg/target.go::Target"
		g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
		addCallerNode(g, "pkg/strong.go::Strong", "pkg/strong.go", 1)
		addCallerNode(g, "pkg/weak.go::Weak", "pkg/weak.go", 1)
		g.AddBatch(nil, []*graph.Edge{
			{From: "pkg/strong.go::Strong", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/strong.go", Line: 2,
				Origin: graph.OriginLSPResolved, Meta: map[string]any{"ref_context": graph.RefContextValue}},
			{From: "pkg/weak.go::Weak", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/weak.go", Line: 2,
				Origin: graph.OriginTextMatched},
		})
		resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "find_usages", map[string]any{
			"id": target, "context": graph.RefContextCall,
		}))
		edges := edgeRowsOf(t, resp)
		require.Len(t, edges, 1)
		assert.Equal(t, "pkg/weak.go::Weak", edges[0]["from"])
		assert.Nil(t, resp["heuristic_suppressed"])
	})

	t.Run("flavor", func(t *testing.T) {
		g := graph.New()
		const target = "pkg/target.go::Target"
		g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
		g.AddNode(&graph.Node{ID: "pkg/strong.go::ClassOwner", Kind: graph.KindType, Name: "ClassOwner", FilePath: "pkg/strong.go", Meta: map[string]any{"type_flavor": "class"}})
		g.AddNode(&graph.Node{ID: "pkg/strong.go::ClassOwner.Strong", Kind: graph.KindMethod, Name: "Strong", FilePath: "pkg/strong.go"})
		g.AddNode(&graph.Node{ID: "pkg/weak.go::StructOwner", Kind: graph.KindType, Name: "StructOwner", FilePath: "pkg/weak.go", Meta: map[string]any{"type_flavor": "struct"}})
		g.AddNode(&graph.Node{ID: "pkg/weak.go::StructOwner.Weak", Kind: graph.KindMethod, Name: "Weak", FilePath: "pkg/weak.go"})
		g.AddBatch(nil, []*graph.Edge{
			{From: "pkg/strong.go::ClassOwner.Strong", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/strong.go", Line: 2, Origin: graph.OriginLSPResolved},
			{From: "pkg/weak.go::StructOwner.Weak", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/weak.go", Line: 2, Origin: graph.OriginTextMatched},
		})
		resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "find_usages", map[string]any{
			"id": target, "flavor": "struct",
		}))
		edges := edgeRowsOf(t, resp)
		require.Len(t, edges, 1)
		assert.Equal(t, "pkg/weak.go::StructOwner.Weak", edges[0]["from"])
		assert.Nil(t, resp["heuristic_suppressed"])
	})

	t.Run("scope", func(t *testing.T) {
		g := graph.New()
		const target = "a/pkg/target.go::Target"
		g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "a/pkg/target.go", RepoPrefix: "a"})
		g.AddNode(&graph.Node{ID: "b/pkg/strong.go::Strong", Kind: graph.KindFunction, Name: "Strong", FilePath: "b/pkg/strong.go", RepoPrefix: "b", StartLine: 1})
		g.AddNode(&graph.Node{ID: "a/pkg/weak.go::Weak", Kind: graph.KindFunction, Name: "Weak", FilePath: "a/pkg/weak.go", RepoPrefix: "a", StartLine: 1})
		g.AddBatch(nil, []*graph.Edge{
			{From: "b/pkg/strong.go::Strong", To: target, Kind: graph.EdgeCalls, FilePath: "b/pkg/strong.go", Line: 2, Origin: graph.OriginLSPResolved},
			{From: "a/pkg/weak.go::Weak", To: target, Kind: graph.EdgeCalls, FilePath: "a/pkg/weak.go", Line: 2, Origin: graph.OriginTextMatched},
		})
		resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "find_usages", map[string]any{
			"id": target, "repo": "a",
		}))
		edges := edgeRowsOf(t, resp)
		require.Len(t, edges, 1)
		assert.Equal(t, "a/pkg/weak.go::Weak", edges[0]["from"])
		assert.Nil(t, resp["heuristic_suppressed"])
	})

	t.Run("exclude_tests", func(t *testing.T) {
		g := graph.New()
		const target = "a/pkg/target.go::Target"
		g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "a/pkg/target.go"})
		addCallerNode(g, "a/pkg/strong_test.go::TestStrong", "a/pkg/strong_test.go", 1)
		addCallerNode(g, "a/pkg/weak.go::Weak", "a/pkg/weak.go", 1)
		g.AddBatch(nil, []*graph.Edge{
			{From: "a/pkg/strong_test.go::TestStrong", To: target, Kind: graph.EdgeCalls, FilePath: "a/pkg/strong_test.go", Line: 2, Origin: graph.OriginLSPResolved},
			{From: "a/pkg/weak.go::Weak", To: target, Kind: graph.EdgeCalls, FilePath: "a/pkg/weak.go", Line: 2, Origin: graph.OriginTextMatched},
		})
		resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "find_usages", map[string]any{
			"id": target, "exclude_tests": true,
		}))
		edges := edgeRowsOf(t, resp)
		require.Len(t, edges, 1)
		assert.Equal(t, "a/pkg/weak.go::Weak", edges[0]["from"])
		assert.Nil(t, resp["heuristic_suppressed"])
	})
}

// Hiding a bound call must not make the same site reappear as an unbound
// candidate: candidate dedupe uses all scoped bound sites before suppression
// or tier filtering.
func TestFindUsages_CandidateDedupeRunsAgainstAllBoundSites(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	addCallerNode(g, "pkg/strong.go::Strong", "pkg/strong.go", 1)
	addCallerNode(g, "pkg/text.go::Text", "pkg/text.go", 1)
	g.AddBatch(nil, []*graph.Edge{
		{From: "pkg/strong.go::Strong", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/strong.go", Line: 2, Origin: graph.OriginLSPResolved},
		{From: "pkg/text.go::Text", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/text.go", Line: 2, Origin: graph.OriginTextMatched},
		{From: "pkg/text.go::Text", To: "unresolved::Target", Kind: graph.EdgeCalls, FilePath: "pkg/text.go", Line: 2},
	})
	srv := adaptiveServer(t, g)

	def := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{"id": target}))
	assert.EqualValues(t, 1, def["heuristic_suppressed"])
	if def["name_only_candidates"] != nil {
		assert.EqualValues(t, 0, def["name_only_candidates"], "the hidden bound site is still a bound site")
	}
	expanded := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{"id": target, "min_tier": graph.OriginTextMatched}))
	edges := edgeRowsOf(t, expanded)
	require.Len(t, edges, 2)
	for _, e := range edges {
		assert.Nil(t, e["name_only"], "no bound site may reappear as projected")
	}
}

func TestFindUsages_InferredOnlyHasNoWeakCaveat(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	addCallerNode(g, "pkg/inferred.go::Inferred", "pkg/inferred.go", 1)
	addCallerNode(g, "pkg/text.go::Text", "pkg/text.go", 1)
	g.AddBatch(nil, []*graph.Edge{
		{From: "pkg/inferred.go::Inferred", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/inferred.go", Line: 2, Origin: graph.OriginASTInferred},
		{From: "pkg/text.go::Text", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/text.go", Line: 2, Origin: graph.OriginTextMatched},
	})
	resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "find_usages", map[string]any{"id": target}))
	edges := edgeRowsOf(t, resp)
	require.Len(t, edges, 1)
	assert.Equal(t, "pkg/inferred.go::Inferred", edges[0]["from"])
	assert.EqualValues(t, 1, resp["heuristic_suppressed"])
	assert.EqualValues(t, 1, resp["text_matched_suppressed"])
	_, hasCaveat := resp["caveat"]
	assert.False(t, hasCaveat, "ast_inferred is real type evidence, not a bare name")
}

func TestGetCallers_SuppressionCaveatUsesTotalHiddenCount(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{
		ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go",
		Meta: map[string]any{graph.MetaReparsePendingEnrichment: true},
	})
	g.AddNode(&graph.Node{ID: "pkg/target.go", Kind: graph.KindFile, Name: "target.go", FilePath: "pkg/target.go", Meta: map[string]any{graph.MetaReparsePendingEnrichment: true}})
	addCallerNode(g, "pkg/strong.go::Strong", "pkg/strong.go", 1)
	addCallerNode(g, "pkg/text.go::Text", "pkg/text.go", 1)
	addCallerNode(g, "pkg/upstream.go::Upstream", "pkg/upstream.go", 1)
	g.AddBatch(nil, []*graph.Edge{
		{From: "pkg/strong.go::Strong", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/strong.go", Line: 2, Origin: graph.OriginLSPResolved},
		{From: "pkg/text.go::Text", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/text.go", Line: 2, Origin: graph.OriginTextMatched},
		{From: "pkg/upstream.go::Upstream", To: "pkg/text.go::Text", Kind: graph.EdgeCalls, FilePath: "pkg/upstream.go", Line: 2, Origin: graph.OriginLSPResolved},
	})
	resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "get_callers", map[string]any{"id": target}))
	assert.EqualValues(t, 2, resp["heuristic_suppressed"], "direct suppressed text plus disconnected descendant")
	assert.EqualValues(t, 1, resp["text_matched_suppressed"])
	caveat, _ := resp["suppression_caveat"].(string)
	require.NotEmpty(t, caveat)
	assert.Contains(t, caveat, "2 candidate", "rider must use the total hidden count, not the text-only subset")
}

func TestGetCallers_PerCalleeEvidenceAndDisconnectedTotals(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	for _, id := range []string{"pkg/a.go::A", "pkg/b.go::B", "pkg/c.go::C"} {
		addCallerNode(g, id, strings.Split(id, "::")[0], 1)
	}
	g.AddBatch(nil, []*graph.Edge{
		{From: "pkg/a.go::A", To: "pkg/b.go::B", Kind: graph.EdgeCalls, FilePath: "pkg/a.go", Line: 2, Origin: graph.OriginLSPResolved},
		{From: "pkg/b.go::B", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/b.go", Line: 2, Origin: graph.OriginTextMatched},
	})
	srv := adaptiveServer(t, g)
	weakPath := decodeJSONResult(t, callTool(t, srv, "get_callers", map[string]any{"id": target}))
	require.Len(t, edgeRowsOf(t, weakPath), 2, "strong A->B must not suppress B->target, the only evidence for Target")
	assert.Contains(t, fmt.Sprint(weakPath["nodes"]), "pkg/a.go::A")
	caveat, ok := weakPath["caveat"].(map[string]any)
	require.True(t, ok, "direct callers are all weak; warning must be judged on seed-incoming edges")
	assert.Equal(t, string(graph.ZeroEdgeCoverageIncomplete), caveat["class"])

	// Add a confirmed direct caller: B->target is suppressed, and the
	// disconnected A->B row is also omitted and counted in the total.
	g.AddBatch(nil, []*graph.Edge{
		{From: "pkg/c.go::C", To: target, Kind: graph.EdgeCalls, FilePath: "pkg/c.go", Line: 2, Origin: graph.OriginLSPResolved},
	})
	srv = adaptiveServer(t, g)
	displaced := decodeJSONResult(t, callTool(t, srv, "get_callers", map[string]any{"id": target}))
	require.Len(t, edgeRowsOf(t, displaced), 1)
	assert.EqualValues(t, 2, displaced["heuristic_suppressed"], "suppressed direct edge (1) plus disconnected descendant (1)")
	assert.Equal(t, `2 weaker matches left out; min_tier:"text_matched" shows them`, displaced["suppression_caveat"])
	assert.EqualValues(t, 1, displaced["text_matched_suppressed"])
	assert.Contains(t, fmt.Sprint(displaced["nodes"]), "pkg/c.go::C")
	assert.NotContains(t, fmt.Sprint(displaced["nodes"]), "pkg/a.go::A")
	assert.NotContains(t, fmt.Sprint(displaced["nodes"]), "pkg/b.go::B")
	_, stillWeak := displaced["caveat"]
	assert.False(t, stillWeak, "a confirmed direct caller clears the weak-evidence warning")

	expanded := decodeJSONResult(t, callTool(t, srv, "get_callers", map[string]any{
		"id": target, "min_tier": graph.OriginTextMatched,
	}))
	require.Len(t, edgeRowsOf(t, expanded), 3, "explicit expansion restores both paths")
	assert.Nil(t, expanded["heuristic_suppressed"])
}

func TestGetCallers_LimitedWalkCountsDescribeAdmittedGraph(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	for _, n := range []string{"pkg/c1.go::C1", "pkg/c2.go::C2"} {
		file := strings.Split(n, "::")[0]
		addCallerNode(g, n, file, 1)
		g.AddEdge(&graph.Edge{From: n, To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginLSPResolved})
	}
	resp := decodeJSONResult(t, callTool(t, adaptiveServer(t, g), "get_callers", map[string]any{
		"id": target, "limit": 2,
	}))
	assert.Equal(t, true, resp["truncated"])
	assert.Len(t, edgeRowsOf(t, resp), 1)
	assert.EqualValues(t, 2, resp["total_nodes"])
	assert.EqualValues(t, 1, resp["total_edges"])
}

// Candidate totals acceptance matrix: pre-cap matched counts feed total_edges
// and usage_summary.n_refs while name_only_candidates remains the scoped
// pre-filter total.
func TestFindUsages_CandidateCapTotalsAcceptance(t *testing.T) {
	build := func(boundCount, candidateCount, matching int) (*Server, string) {
		g := graph.New()
		const target = "pkg/target.go::Target"
		g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
		for i := range boundCount {
			file := fmt.Sprintf("pkg/bound%03d.go", i)
			addCallerNode(g, file+"::Use", file, 1)
			g.AddEdge(&graph.Edge{From: file + "::Use", To: target, Kind: graph.EdgeCalls, FilePath: file, Line: 2, Origin: graph.OriginLSPResolved})
		}
		for i := range candidateCount {
			file := fmt.Sprintf("pkg/cand%03d.go", i)
			addCallerNode(g, file+"::Use", file, 1)
			usage := graph.ReturnUsageDiscarded
			if i < matching {
				usage = graph.ReturnUsageAssigned
			}
			g.AddEdge(&graph.Edge{
				From: file + "::Use", To: "unresolved::Target", Kind: graph.EdgeCalls,
				FilePath: file, Line: 2, Meta: map[string]any{graph.MetaReturnUsage: usage},
			})
		}
		return adaptiveServer(t, g), target
	}
	call := func(t *testing.T, srv *Server, args map[string]any) map[string]any {
		t.Helper()
		base := map[string]any{"limit": 0, "max_bytes": 0}
		for k, v := range args {
			base[k] = v
		}
		return decodeJSONResult(t, callTool(t, srv, "find_usages", base))
	}
	summaryNRefs := func(resp map[string]any) int {
		s, _ := resp["usage_summary"].(map[string]any)
		return int(s["n_refs"].(float64))
	}

	t.Run("2 bound + 300 candidates default", func(t *testing.T) {
		srv, target := build(2, 300, 0)
		resp := call(t, srv, map[string]any{"id": target, "limit": 50})
		assert.Len(t, edgeRowsOf(t, resp), 2)
		assert.EqualValues(t, 2, resp["total_edges"])
		assert.EqualValues(t, 300, resp["name_only_candidates"])
		assert.NotEqual(t, true, resp["truncated"])
		assert.Equal(t, 2, summaryNRefs(resp))
	})

	t.Run("2 bound + 300 candidates expanded limit 0", func(t *testing.T) {
		srv, target := build(2, 300, 0)
		resp := call(t, srv, map[string]any{"id": target, "min_tier": graph.OriginTextMatched})
		assert.Len(t, edgeRowsOf(t, resp), 202)
		assert.EqualValues(t, 302, resp["total_edges"])
		assert.EqualValues(t, 302, summaryNRefs(resp))
		assert.EqualValues(t, 300, resp["name_only_candidates"])
		assert.Equal(t, true, resp["truncated"])
	})

	t.Run("2 bound + 300 candidates expanded limit 50", func(t *testing.T) {
		srv, target := build(2, 300, 0)
		resp := call(t, srv, map[string]any{"id": target, "min_tier": graph.OriginTextMatched, "limit": 50})
		assert.Len(t, edgeRowsOf(t, resp), 50)
		assert.EqualValues(t, 302, resp["total_edges"])
		assert.EqualValues(t, 302, summaryNRefs(resp))
		assert.EqualValues(t, 300, resp["name_only_candidates"])
		assert.Equal(t, true, resp["truncated"])
	})

	t.Run("201 candidates only 5 match filter", func(t *testing.T) {
		srv, target := build(0, 201, 5)
		resp := call(t, srv, map[string]any{
			"id": target, "min_tier": graph.OriginTextMatched, "return_usage": graph.ReturnUsageAssigned,
		})
		assert.Len(t, edgeRowsOf(t, resp), 5)
		assert.EqualValues(t, 5, resp["total_edges"])
		assert.EqualValues(t, 5, summaryNRefs(resp))
		assert.EqualValues(t, 201, resp["name_only_candidates"])
		assert.NotEqual(t, true, resp["truncated"])
	})

	t.Run("exactly 200 matching candidates", func(t *testing.T) {
		srv, target := build(0, 200, 200)
		resp := call(t, srv, map[string]any{
			"id": target, "min_tier": graph.OriginTextMatched, "return_usage": graph.ReturnUsageAssigned,
		})
		assert.Len(t, edgeRowsOf(t, resp), 200)
		assert.EqualValues(t, 200, resp["total_edges"])
		assert.EqualValues(t, 200, summaryNRefs(resp))
		assert.EqualValues(t, 200, resp["name_only_candidates"])
		assert.NotEqual(t, true, resp["truncated"])
	})
}

func TestFindUsages_CandidateCapBeyond200AndPartialCut(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	for i := range 201 {
		file := fmt.Sprintf("pkg/cand%03d.go", i)
		addCallerNode(g, file+"::Use", file, 1)
		meta := map[string]any{graph.MetaReturnUsage: graph.ReturnUsageDiscarded}
		if i >= 196 {
			meta[graph.MetaReturnUsage] = graph.ReturnUsageAssigned
		}
		g.AddEdge(&graph.Edge{
			From: file + "::Use", To: "unresolved::Target", Kind: graph.EdgeCalls,
			FilePath: file, Line: 2, Meta: meta,
		})
	}
	srv := adaptiveServer(t, g)

	// Matching candidates sit beyond the first 200 sorted sites: the row
	// predicate is applied before the cap.
	matched := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
		"id": target, "min_tier": graph.OriginTextMatched,
		"return_usage": graph.ReturnUsageAssigned, "limit": 0, "max_bytes": 0,
	}))
	assert.EqualValues(t, 201, matched["name_only_candidates"])
	assert.EqualValues(t, 5, matched["total_edges"])
	rows := edgeRowsOf(t, matched)
	require.Len(t, rows, 5)
	assert.NotEqual(t, true, matched["truncated"], "only 5 rows matched, so the row cap did not cut")

	// Unfiltered expansion hits the 200-row candidate cap: count and pre-cap
	// total stay exact, and the cut is reported even with limit:0.
	all := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
		"id": target, "min_tier": graph.OriginTextMatched, "limit": 0, "max_bytes": 0,
	}))
	assert.EqualValues(t, 201, all["name_only_candidates"])
	assert.EqualValues(t, 201, all["total_edges"])
	assert.Len(t, edgeRowsOf(t, all), 200)
	assert.Equal(t, true, all["truncated"])

	gcx := findUsagesText(t, srv, map[string]any{
		"id": target, "min_tier": graph.OriginTextMatched, "limit": 0, "max_bytes": 0, "format": "gcx",
	})
	assert.Contains(t, gcx, "total_edges=201")
	assert.Contains(t, gcx, "truncated=true")

	compact := findUsagesText(t, srv, map[string]any{
		"id": target, "min_tier": graph.OriginTextMatched, "limit": 0, "max_bytes": 0, "compact": true,
	})
	assert.Contains(t, compact, "edges: 200 of 201 total")
}

func TestFindUsages_FiltersReportedAsTierCaveat(t *testing.T) {
	srv := serverForGraph(t, weakOnlyGraph())
	resp := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{
		"id": "a.go::Target", "min_tier": graph.OriginASTResolved,
	}))
	require.Empty(t, edgeRowsOf(t, resp))
	require.NotNil(t, resp["tier_filtered"])
	_, hasCaveat := resp["caveat"]
	assert.False(t, hasCaveat)
}

// Read-path decoration must use response-owned shallow edge copies. Alternating
// default/expanded queries on an in-memory graph must leave stored edge display
// fields and Meta untouched.
func TestFindUsages_ReadIsolationOnMemoryGraph(t *testing.T) {
	g := graph.New()
	const target = "pkg/target.go::Target"
	g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "pkg/target.go"})
	addCallerNode(g, "pkg/strong.go::Strong", "pkg/strong.go", 1)
	addCallerNode(g, "pkg/raw.go::Raw", "pkg/raw.go", 1)
	addCallerNode(g, "pkg/candidate.go::Candidate", "pkg/candidate.go", 1)
	strong := &graph.Edge{
		From: "pkg/strong.go::Strong", To: target, Kind: graph.EdgeCalls,
		FilePath: "pkg/strong.go", Line: 2, Origin: graph.OriginLSPResolved, Confidence: 1,
		Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageAssigned, "via": "observer.channel"},
	}
	unstamped := &graph.Edge{
		From: "pkg/raw.go::Raw", To: target, Kind: graph.EdgeCalls,
		FilePath: "pkg/raw.go", Line: 2,
	}
	placeholder := &graph.Edge{
		From: "pkg/candidate.go::Candidate", To: "unresolved::Target", Kind: graph.EdgeCalls,
		FilePath: "pkg/candidate.go", Line: 2,
		Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageAssigned},
	}
	g.AddBatch(nil, []*graph.Edge{strong, unstamped, placeholder})
	srv := adaptiveServer(t, g)

	// The response copy carries origin_unstamped without touching the store.
	def := decodeJSONResult(t, callTool(t, srv, "find_usages", map[string]any{"id": target}))
	foundRaw := false
	for _, row := range edgeRowsOf(t, def) {
		if row["from"] == unstamped.From {
			foundRaw = true
			assert.EqualValues(t, true, row["origin_unstamped"])
		}
	}
	require.True(t, foundRaw, "unstamped legacy row must survive default selection")

	// Concurrent alternating expanded/default queries exercise the shared
	// store edges under the race detector.
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			args := map[string]any{"id": target, "limit": 0}
			if i%2 == 1 {
				args["min_tier"] = graph.OriginTextMatched
				args["return_usage"] = graph.ReturnUsageAssigned
				args["flavor"] = ""
			}
			res := callTool(t, srv, "find_usages", args)
			if res.IsError {
				t.Errorf("find_usages returned error result")
			}
		}(i)
	}
	wg.Wait()

	// Inspect the original borrowed edges: display writes must not have leaked
	// and Meta must be unchanged.
	for _, e := range g.GetInEdges(target) {
		switch e.From {
		case strong.From:
			assert.Equal(t, graph.OriginLSPResolved, e.Origin)
			assert.Empty(t, e.Context)
			assert.Empty(t, e.ReturnUsage, "ReturnUsage is display-only on the response copy")
			assert.Empty(t, e.Tier)
			assert.Empty(t, e.Via)
			assert.Empty(t, e.ConfidenceLabel)
			assert.Equal(t, graph.ReturnUsageAssigned, e.Meta[graph.MetaReturnUsage])
			assert.Len(t, e.Meta, 2, "no display writes into borrowed Meta")
		case unstamped.From:
			assert.Empty(t, e.Origin)
			assert.False(t, e.OriginUnstamped, "origin_unstamped is a wire-only response marker")
			assert.Empty(t, e.ConfidenceLabel)
			assert.Empty(t, e.Context)
			assert.Empty(t, e.ReturnUsage)
		}
	}
	livePlaceholders := g.GetInEdges("unresolved::Target")
	require.Len(t, livePlaceholders, 1)
	assert.Nil(t, livePlaceholders[0].Meta["name_only"])
	assert.Nil(t, livePlaceholders[0].Meta["unresolved_target"])
	assert.Equal(t, "unresolved::Target", livePlaceholders[0].To)
}
