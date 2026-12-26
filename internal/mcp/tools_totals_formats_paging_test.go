//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wire "github.com/gortexhq/gcx-go"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestListCheckoutsGCX_IncludesAdminAndBranchFieldsAndHonorsFields(t *testing.T) {
	overview := indexer.FamiliesOverview{
		Families: []indexer.FamilyOverview{
			{
				FamilyID:                "fam-1",
				CommonDir:               "/repo/.git",
				State:                   "active",
				PrimaryEpoch:            3,
				PrimaryGraphID:          "g-1",
				PrimaryRepoPrefix:       "repo",
				DefaultBranch:           "main",
				PrimaryBranch:           "feature",
				PrimaryOffDefaultBranch: true,
				Checkouts: []indexer.CheckoutOverview{
					{
						CheckoutID:      "chk-1",
						AdminName:       "@main",
						RootPath:        "/repo",
						GitDir:          "/repo/.git",
						State:           "ready",
						DesiredMode:     "primary",
						EffectiveMode:   "primary",
						HeadRef:         "refs/heads/feature",
						HeadCommit:      "abc1234",
						GraphID:         "g-1",
						CoordinatorLive: true,
						Locked:          true,
						Prunable:        true,
						Transition:      "promoting",
						LastError:       "index busy",
					},
				},
			},
		},
	}

	raw, err := encodeListCheckouts(overview, nil)
	require.NoError(t, err)
	text := string(raw)
	assert.Contains(t, text, "list_checkouts")
	assert.Contains(t, text, "list_checkouts.checkouts")
	for _, want := range []string{
		"default_branch", "primary_branch", "primary_off_default_branch",
		"head_commit", "locked", "prunable", "transition", "last_error",
		"abc1234", "promoting", "index busy", "feature",
	} {
		assert.Contains(t, text, want)
	}

	dec := wire.NewDecoder(strings.NewReader(text))
	h, err := dec.Header()
	require.NoError(t, err)
	assert.Equal(t, "list_checkouts", h.Tool)
	famRows, err := dec.All()
	require.NoError(t, err)
	require.Len(t, famRows, 1)
	assert.Equal(t, "main", famRows[0]["default_branch"])
	assert.Equal(t, "feature", famRows[0]["primary_branch"])
	assert.Equal(t, "true", famRows[0]["primary_off_default_branch"])

	// Sparse fields follows the JSON/TOON contract: it picks family columns,
	// and keeps every checkout column when "checkouts" is selected.
	narrowed, err := encodeListCheckouts(overview, []string{"family_id", "primary_graph_id", "checkouts"})
	require.NoError(t, err)
	narrowText := string(narrowed)
	assert.Contains(t, narrowText, "family_id")
	assert.Contains(t, narrowText, "primary_graph_id")
	assert.Contains(t, narrowText, "list_checkouts.checkouts")
	assert.Contains(t, narrowText, "last_error")
	assert.Contains(t, narrowText, "root_path")
	assert.NotContains(t, narrowText, "primary_branch")

	// Without "checkouts", the checkout section is omitted.
	famOnly, err := encodeListCheckouts(overview, []string{"family_id", "primary_graph_id"})
	require.NoError(t, err)
	assert.Contains(t, string(famOnly), "family_id")
	assert.NotContains(t, string(famOnly), "list_checkouts.checkouts")
}

func TestHandleListCheckouts_FormatGCXRoundTrip(t *testing.T) {
	f := newCheckoutAdminFixture(t)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "list_checkouts"
	req.Params.Arguments = map[string]any{"format": "gcx"}
	res, err := f.srv.handleListCheckouts(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "%+v", res.Content)
	text := extractTextFromContent(t, res.Content)
	dec := wire.NewDecoder(strings.NewReader(text))
	h, err := dec.Header()
	require.NoError(t, err)
	assert.Equal(t, "list_checkouts", h.Tool)
	assert.Contains(t, text, "list_checkouts.checkouts")
}

func TestEncodeAnalyzeDefUseGCX_KeepsFailedSymbolError(t *testing.T) {
	raw, err := encodeAnalyze("def_use", []defUseItem{
		{Symbol: "pkg/foo.go::Missing", Error: "symbol not found"},
	})
	require.NoError(t, err)
	dec := wire.NewDecoder(strings.NewReader(string(raw)))
	h, err := dec.Header()
	require.NoError(t, err)
	assert.Equal(t, "analyze.def_use", h.Tool)
	rows, err := dec.All()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "pkg/foo.go::Missing", rows[0]["symbol"])
	assert.Equal(t, "symbol not found", rows[0]["error"])
}

func TestWinnowSymbols_PipelineWeightsAndCompactNextCursor(t *testing.T) {
	srv := buildWinnowGraph(t)
	eng := query.NewEngine(srv.graph)
	pipeline := rerank.NewDefault()
	pipeline.SetWeight("bm25", 9.25)
	eng.SetRerank(pipeline)
	srv.engine = eng

	req := mcplib.CallToolRequest{}
	req.Params.Name = "winnow_symbols"
	req.Params.Arguments = map[string]any{
		"kind":  "function",
		"limit": 1,
	}
	res, err := srv.handleWinnowSymbols(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "%+v", res.Content)
	var out struct {
		Total      int                `json:"total"`
		Truncated  bool               `json:"truncated"`
		NextCursor string             `json:"next_cursor"`
		Weights    map[string]float64 `json:"weights"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
	assert.Greater(t, out.Total, 1)
	assert.True(t, out.Truncated)
	assert.NotEmpty(t, out.NextCursor)
	assert.Equal(t, 9.25, out.Weights["bm25"])

	compactReq := mcplib.CallToolRequest{}
	compactReq.Params.Name = "winnow_symbols"
	compactReq.Params.Arguments = map[string]any{
		"kind":    "function",
		"limit":   1,
		"compact": true,
	}
	compactRes, err := srv.handleWinnowSymbols(context.Background(), compactReq)
	require.NoError(t, err)
	require.False(t, compactRes.IsError, "%+v", compactRes.Content)
	compactText := compactRes.Content[0].(mcplib.TextContent).Text
	assert.Contains(t, compactText, "next_cursor=")
}

// TestWinnowSymbols_WeightsFollowContributions: the weights are reported with
// the contributions they explain, not with a projection that leaves those out.
func TestWinnowSymbols_WeightsFollowContributions(t *testing.T) {
	srv := buildWinnowGraph(t)
	for fields, want := range map[string]bool{"": true, "id,contributions": true, "id,weights": true, "id,name": false} {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "winnow_symbols"
		req.Params.Arguments = map[string]any{"kind": "function", "format": "json", "fields": fields}
		res, err := srv.handleWinnowSymbols(context.Background(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res.Content)
		var out map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
		require.NotEmpty(t, out["results"])
		_, got := out["weights"]
		assert.Equal(t, want, got, "fields=%q", fields)
	}
}

func TestChurnRate_TotalReflectsPreLimitCount(t *testing.T) {
	s := seedChurnGraph(t)
	out := callChurnHandler(t, s, map[string]any{"limit": 1})
	symbols, _ := out["symbols"].([]any)
	require.Len(t, symbols, 1)
	assert.Equal(t, float64(2), out["total"])
	assert.Equal(t, true, out["truncated"])
}

func TestAnalyzeRefFacts_ExactLimitNotTruncated(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "root", Kind: graph.KindFunction, Name: "root", FilePath: "x.go"})
	g.AddNode(&graph.Node{ID: "a", Kind: graph.KindFunction, Name: "a", FilePath: "x.go"})
	g.AddNode(&graph.Node{ID: "b", Kind: graph.KindFunction, Name: "b", FilePath: "x.go"})
	g.AddEdge(&graph.Edge{From: "root", To: "a", Kind: graph.EdgeCalls, FilePath: "x.go", Line: 1})
	g.AddEdge(&graph.Edge{From: "root", To: "b", Kind: graph.EdgeCalls, FilePath: "x.go", Line: 2})

	srv := &Server{graph: g}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "analyze"
	req.Params.Arguments = map[string]any{"symbol": "root", "limit": 2}
	res, err := srv.handleAnalyzeRefFacts(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	var out struct {
		Facts     []any `json:"facts"`
		Truncated bool  `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
	assert.Len(t, out.Facts, 2)
	assert.False(t, out.Truncated)
}

func TestLevelMatches_ErrorSkipsStderrButKeepsErr(t *testing.T) {
	assert.False(t, levelMatches("error", "Stderr"))
	assert.False(t, levelMatches("error", "os.Stderr"))
	assert.True(t, levelMatches("error", "Err"))
	assert.True(t, levelMatches("error", "log.Err"))
	assert.True(t, levelMatches("error", "logger.Error"))
}
