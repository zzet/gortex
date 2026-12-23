//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

const wideImpactCallers = 80

// wideImpactResult is an answer whose rows sit between a wide summary and
// small trailing sections, the shape that used to be refused.
func wideImpactResult() map[string]any {
	byDepth := map[int][]analysis.ImpactEntry{}
	for i := range wideImpactCallers {
		byDepth[1+i/50] = append(byDepth[1+i/50], analysis.ImpactEntry{
			ID: fmt.Sprintf("repo/pkg/caller%02d.go::Caller%02d", i, i), Name: fmt.Sprintf("Caller%02d", i),
			Kind: "function", FilePath: fmt.Sprintf("repo/pkg/caller%02d.go", i), Line: i + 1,
		})
	}
	tests := make([]string, 12)
	for i := range tests {
		tests[i] = fmt.Sprintf("repo/pkg/suite%02d_test.go", i)
	}
	result := map[string]any{
		"risk": analysis.RiskHigh, "summary": "high blast radius", "total_affected": wideImpactCallers,
		"test_files": tests, "complete": true,
		"contract_impact": &contractImpact{Breaking: 1, Affected: make([]contractImpactEntry, 9)},
		"boundaries":      []graph.EpistemicBoundary{{SeedID: "repo/pkg/a.go::A", Target: "dispatch"}},
	}
	applyImpactDepthPaging(result, byDepth, false, 0, 100)
	return result
}

func TestFitImpactResultStaysInBudgetAndPageable(t *testing.T) {
	srv := &Server{}
	for _, format := range []string{"json", "toon", "gcx"} {
		for _, budget := range []int{1400, 2500, 5500} {
			t.Run(fmt.Sprintf("%s_%d", format, budget), func(t *testing.T) {
				result := wideImpactResult()
				req := makeReq("explain_change_impact", map[string]any{"format": format, "max_bytes": budget})
				srv.fitImpactResult(t.Context(), req, result, relationFreshness{}, 0)

				var size int
				var err error
				if format == "gcx" {
					var encoded []byte
					encoded, err = encodeChangeImpact(result)
					size = len(encoded)
					sections := gcxSections(t, string(encoded))
					require.Equal(t, "HIGH", sections[0].Rows[0]["risk"])
					require.Equal(t, "9", sections[2].Rows[0]["affected"])
				} else {
					size, err = payloadWireSize(result, format == "toon")
				}
				require.NoError(t, err)
				require.LessOrEqual(t, size, budget)

				rows := 0
				for _, entries := range result["by_depth"].(map[int][]analysis.ImpactEntry) {
					rows += len(entries)
				}
				require.Equal(t, rows, result["by_depth_returned"])
				require.Equal(t, 0, result["by_depth_offset"])
				require.Equal(t, true, result["by_depth_truncated"])
				require.Less(t, rows, wideImpactCallers)
				if budget > 1400 {
					require.Positive(t, rows)
					require.Len(t, result["test_files"], 12, "lists cannot be paged, so rows go first")
				}
			})
		}
	}
}

func TestFitImpactResultLeavesFittingAnswerAlone(t *testing.T) {
	result := wideImpactResult()
	for _, budget := range []int{0, 40_000} {
		req := makeReq("explain_change_impact", map[string]any{"format": "json", "max_bytes": budget})
		(&Server{}).fitImpactResult(t.Context(), req, result, relationFreshness{}, 0)
		require.Equal(t, wideImpactResult(), result)
	}
}

// The reported failure: change.impact with a small cap on a widely used symbol
// answered only "freshness exceeds max_bytes".
func TestImpactWithSmallBudgetKeepsAnswer(t *testing.T) {
	const callers = 40 // below the analysis cap per depth
	g := graph.New()
	target := newTestNode("pkg/a.go::Target", "Target", graph.KindFunction, "pkg/a.go", 1)
	nodes, edges := []*graph.Node{target}, []*graph.Edge{}
	for i := range callers {
		file := fmt.Sprintf("pkg/caller%02d.go", i)
		caller := newTestNode(fmt.Sprintf("%s::Caller%02d", file, i), fmt.Sprintf("Caller%02d", i), graph.KindFunction, file, 1)
		nodes = append(nodes, caller)
		edges = append(edges, &graph.Edge{From: caller.ID, To: target.ID, Kind: graph.EdgeCalls, Confidence: 1})
	}
	g.AddBatch(nodes, edges)
	srv := reviewFamilyServer(t, g)
	for _, format := range []string{"json", "gcx"} {
		t.Run(format, func(t *testing.T) {
			seen := map[string]bool{}
			for offset := 0; offset < callers; {
				const budget = 1400
				req := makeReq("explain_change_impact", map[string]any{
					"ids": target.ID, "format": format, "max_bytes": budget, "offset": offset})
				res, err := srv.handleEnhancedChangeImpact(t.Context(), req)
				require.NoError(t, err)
				res = srv.decorateToolFreshness(t.Context(), req.Params.Name, req, res)
				text := toolResultText(res)
				require.False(t, res.IsError, text)
				require.LessOrEqual(t, len(text), budget)
				returned := 0
				for i := range callers {
					if id := fmt.Sprintf("::Caller%02d", i); strings.Contains(text, id) {
						require.False(t, seen[id], "%s repeated", id)
						seen[id] = true
						returned++
					}
				}
				require.Positive(t, returned, text)
				offset += returned
			}
			require.Len(t, seen, callers)
		})
	}
}

func TestLateGCXFitTrimsEverySection(t *testing.T) {
	encoded, err := encodeChangeImpact(wideImpactResult())
	require.NoError(t, err)
	pending := relationFreshness{state: "pending", files: []string{"repo/pkg/a.go"}}
	body := pending.decorate(mcplib.NewToolResultText(string(encoded)))
	for _, budget := range []int{1300, 2500, 5500} {
		req := makeReq("explain_change_impact", map[string]any{"max_bytes": budget})
		res := fitToolFreshnessBudget(t.Context(), req, body)
		text := toolResultText(res)
		require.False(t, res.IsError, text)
		require.LessOrEqual(t, len(text), budget)
		require.Contains(t, text, "# "+pending.line())
		sections := gcxSections(t, text)
		require.Equal(t, "HIGH", sections[0].Rows[0]["risk"])
		require.Contains(t, text, "original_rows=80")
	}
}

func TestTrimGCXSectionsClipsOnlyRemainingRow(t *testing.T) {
	payload := "GCX1 tool=a.summary fields=risk,tests\nHIGH\t" + strings.Repeat(`dir\\é,`, 80) + "\n" +
		"GCX1 tool=a.rows fields=id\n" + strings.Repeat("pkg/x.go::X\n", 40)
	out := string(trimGCXSections([]byte(payload), 300, true))
	require.LessOrEqual(t, len(out), 300)
	sections := gcxSections(t, out)
	require.Equal(t, "HIGH", sections[0].Rows[0]["risk"])
	require.True(t, strings.HasSuffix(sections[0].Rows[0]["tests"], "…"))
	require.Contains(t, out, "clipped_values=true")

	// A second trim still reports the count from before the first.
	again := string(trimGCXSections([]byte(out), 280, true))
	require.LessOrEqual(t, len(again), 280)
	require.Contains(t, again, "original_rows=40 kept_rows=0")
}

func TestLateJSONFitKeepsVerdictFields(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"risk": "HIGH", "total_affected": 80,
		"by_depth":  map[string]any{"1": []string{strings.Repeat("x", 2000)}},
		"freshness": map[string]any{"graph_freshness": "pending", "pending_file_count": 3},
	})
	require.NoError(t, err)
	req := makeReq("explain_change_impact", map[string]any{"max_bytes": 400})
	res := fitToolFreshnessBudget(t.Context(), req, mcplib.NewToolResultText(string(raw)))
	require.False(t, res.IsError)
	require.LessOrEqual(t, len(toolResultText(res)), 400)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(toolResultText(res)), &got))
	require.Equal(t, "HIGH", got["risk"])
	require.EqualValues(t, 80, got["total_affected"])
	require.Equal(t, []any{"by_depth"}, got["_omitted_fields"])

	req = makeReq("explain_change_impact", map[string]any{"max_bytes": 20})
	res = fitToolFreshnessBudget(t.Context(), req, mcplib.NewToolResultText(string(raw)))
	require.True(t, res.IsError)
	require.Contains(t, toolResultText(res), "max_bytes of at least")
}
