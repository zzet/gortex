//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"fmt"
	"strconv"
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
	const callers = 50 // 32 direct, 18 through the first of them
	g := graph.New()
	target := newTestNode("pkg/a.go::Target", "Target", graph.KindFunction, "pkg/a.go", 1)
	nodes, edges := []*graph.Node{target}, []*graph.Edge{}
	for i := range callers {
		file := fmt.Sprintf("pkg/caller%02d.go", i)
		caller := newTestNode(fmt.Sprintf("%s::Caller%02d", file, i), fmt.Sprintf("Caller%02d", i), graph.KindFunction, file, 1)
		nodes = append(nodes, caller)
		edges = append(edges, &graph.Edge{From: caller.ID, To: target.ID, Kind: graph.EdgeCalls, Confidence: 1})
		if i >= 32 {
			edges[i].To = nodes[1].ID
		}
	}
	g.AddBatch(nodes, edges)
	srv := reviewFamilyServer(t, g)
	for _, format := range []string{"json", "gcx"} {
		t.Run(format, func(t *testing.T) {
			seen, crossed := map[string]bool{}, false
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
				if format == "gcx" {
					require.Equal(t, strconv.Itoa(returned), gcxSections(t, text)[0].Header.Meta["by_depth_returned"])
				} else {
					var got map[string]any
					require.NoError(t, json.Unmarshal([]byte(text), &got))
					require.EqualValues(t, returned, got["by_depth_returned"])
					if len(got["by_depth"].(map[string]any)) == 2 {
						crossed = true
					}
				}
				offset += returned
			}
			require.Len(t, seen, callers)
			if format == "json" {
				require.True(t, crossed, "a page must span the depth boundary")
			}
		})
	}
}

func TestLateGCXFitTrimsEverySection(t *testing.T) {
	encoded, err := encodeChangeImpact(wideImpactResult())
	require.NoError(t, err)
	pending := relationFreshness{state: "pending", files: []string{"repo/pkg/a.go"}}
	body := pending.decorate(mcplib.NewToolResultText(string(encoded)))
	for _, budget := range []int{1600, 2500, 5500} {
		req := makeReq("explain_change_impact", map[string]any{"max_bytes": budget})
		res := fitToolFreshnessBudget(t.Context(), req, body)
		text := toolResultText(res)
		require.False(t, res.IsError, text)
		require.LessOrEqual(t, len(text), budget)
		require.Contains(t, text, "# "+pending.line())
		sections := gcxSections(t, text)
		require.Equal(t, "HIGH", sections[0].Rows[0]["risk"])
		require.Contains(t, text, "original_rows=80")
		require.Equal(t, strconv.Itoa(len(sections[1].Rows)), sections[0].Header.Meta["by_depth_returned"])
		require.Equal(t, "0", sections[0].Header.Meta["by_depth_offset"])
		require.Equal(t, "true", sections[0].Header.Meta["by_depth_truncated"])
	}
}

func TestTrimGCXSectionsClipsOnlyProse(t *testing.T) {
	payload := "GCX1 tool=a.summary fields=risk,tests,note\nHIGH\tpkg/a_test.go,pkg/b_test.go\t" + strings.Repeat(`dir\\é,`, 80) + "\n" +
		"GCX1 tool=a.rows fields=id\n" + strings.Repeat("pkg/x.go::X\n", 40)
	out := string(trimGCXSections([]byte(payload), 340, true))
	require.LessOrEqual(t, len(out), 340)
	row := gcxSections(t, out)[0].Rows[0]
	require.Equal(t, "HIGH", row["risk"])
	require.Equal(t, "pkg/a_test.go,pkg/b_test.go", row["tests"])
	require.True(t, strings.HasSuffix(row["note"], "…"))
	require.Contains(t, out, "clipped_values=true")

	// A second trim still reports the first one's row count and clipping.
	again := string(trimGCXSections([]byte(out), len(out)-1, false))
	require.Contains(t, again, "original_rows=40 kept_rows=0")
	require.Contains(t, again, "clipped_values=true")
}

func TestLateGCXFitNeverClipsIdentifiers(t *testing.T) {
	id := "pkg/" + strings.Repeat("deep/", 60) + "a.go::Symbol"
	payload := "GCX1 tool=search_symbols fields=id,kind,path,sig\n" + strings.Repeat(id+"\tfunction\tpkg/a.go\tfunc Symbol()\n", 3)
	req := makeReq("get_callers", map[string]any{"max_bytes": 200})
	res := fitToolFreshnessBudget(t.Context(), req, mcplib.NewToolResultText(payload))
	require.True(t, res.IsError, "a cut id cannot be used in a follow-up call")
	require.Contains(t, toolResultText(res), "max_bytes of at least")

	// The size it names is enough.
	var budget, needed int
	_, err := fmt.Sscanf(toolResultText(res), "response does not fit the output budget of %d bytes; retry with max_bytes of at least %d", &budget, &needed)
	require.NoError(t, err)
	req = makeReq("get_callers", map[string]any{"max_bytes": needed})
	res = fitToolFreshnessBudget(t.Context(), req, mcplib.NewToolResultText(payload))
	require.False(t, res.IsError)
	require.Equal(t, id, gcxSections(t, toolResultText(res))[0].Rows[0]["id"])
}

func TestLateJSONFitDoesNotSkipCursorRows(t *testing.T) {
	for tool, list := range map[string]string{"winnow_symbols": "results", "prefetch_context": "candidates", "search_symbols": "results", "diff_context": "files", "contracts": "by_repo"} {
		var rows any = []any{map[string]any{"id": strings.Repeat("x", 900)}}
		if tool == "contracts" {
			rows = map[string]any{"repo": rows} // nested, as the tool sends them
		}
		raw, err := json.Marshal(map[string]any{
			list: rows, "total": 9, "next_cursor": encodeCursor(5),
			"freshness": map[string]any{"graph_freshness": "pending"},
		})
		require.NoError(t, err)
		req := makeReq(tool, map[string]any{"max_bytes": 300})
		text := toolResultText(fitToolFreshnessBudget(t.Context(), req, mcplib.NewToolResultText(string(raw))))
		require.NotContains(t, text, encodeCursor(5), "%s must not point past rows it did not send", tool)
	}
}

func TestLateJSONFitKeepsVerdictFields(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"risk": "HIGH", "total_affected": 80, "complete": false, "truncated": true, "lower_bound": true,
		"barrier_wait_ms": 0, "by_depth_offset": 20, "by_depth_returned": 1, "by_depth_truncated": false,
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
	require.EqualValues(t, 20, got["by_depth_offset"])
	require.EqualValues(t, 0, got["by_depth_returned"], "the dropped rows must be served again")
	require.Equal(t, true, got["by_depth_truncated"])

	// Completeness flags outlive smaller, less important fields.
	for budget := 60; budget < 400; budget++ {
		req = makeReq("explain_change_impact", map[string]any{"max_bytes": budget})
		text := toolResultText(fitToolFreshnessBudget(t.Context(), req, mcplib.NewToolResultText(string(raw))))
		if strings.Contains(text, `"_omitted_fields"`) {
			for _, key := range []string{"risk", "total_affected", "complete", "truncated", "lower_bound"} {
				require.Contains(t, text, `"`+key+`":`, "budget %d", budget)
			}
		}
	}

	req = makeReq("explain_change_impact", map[string]any{"max_bytes": 20})
	res = fitToolFreshnessBudget(t.Context(), req, mcplib.NewToolResultText(string(raw)))
	require.True(t, res.IsError)
	require.Contains(t, toolResultText(res), "max_bytes of at least")
}
