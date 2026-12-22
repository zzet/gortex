//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"slices"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// limitedOrderCalls is a two-level call tree. Rewriting a file can store the
// same calls in another order, and a limited list must not notice.
var limitedOrderCalls = [][2]string{
	{"root", "a"}, {"root", "b"},
	{"a", "a1"}, {"a", "a2"}, {"a", "a3"},
	{"b", "b1"}, {"b", "b2"}, {"b", "b3"},
}

func limitedOrderGraph(calls [][2]string) *graph.Graph {
	g := graph.New()
	for _, id := range []string{"root", "a", "b", "a1", "a2", "a3", "b1", "b2", "b3"} {
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: "x.go"})
	}
	for _, c := range calls {
		g.AddEdge(&graph.Edge{From: c[0], To: c[1], Kind: graph.EdgeCalls, FilePath: "x.go", Line: 1})
	}
	return g
}

func reversedCalls() [][2]string {
	calls := slices.Clone(limitedOrderCalls)
	slices.Reverse(calls)
	return calls
}

func TestGraphQueryLimitIgnoresStoredEdgeOrder(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		limit       int
		want        []string
	}{
		{"one hop", "nodes name~^a$ | traverse calls out", 2, []string{"a1", "a2"}},
		{"uncut hop feeds a cut one", "nodes name~^root$ | traverse calls out | traverse calls out", 2, []string{"a1", "a2"}},
		{"several seeds", "nodes name~^[ab]$ | traverse calls out", 4, []string{"a1", "a2", "a3", "b1"}},
		{"both directions", "nodes name~^b$ | traverse calls both", 2, []string{"b1", "b2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stages, err := parseGraphQuery(tc.query)
			require.NoError(t, err)
			for _, calls := range [][][2]string{limitedOrderCalls, reversedCalls()} {
				sg, err := evalGraphQuery(query.NewEngine(limitedOrderGraph(calls)), stages, tc.limit)
				require.NoError(t, err)
				var got []string
				for _, n := range sg.Nodes {
					got = append(got, n.ID)
				}
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestAnalyzeRefFactsLimitIgnoresStoredOrder(t *testing.T) {
	facts := func(calls [][2]string, args map[string]any) [][2]string {
		srv := &Server{graph: limitedOrderGraph(calls)}
		req := mcplib.CallToolRequest{}
		req.Params.Name = "analyze"
		req.Params.Arguments = args
		res, err := srv.handleAnalyzeRefFacts(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError)
		var out struct {
			Facts     []struct{ From, To string }
			Truncated bool
		}
		require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
		require.True(t, out.Truncated)
		var got [][2]string
		for _, f := range out.Facts {
			got = append(got, [2]string{f.From, f.To})
		}
		return got
	}

	want := [][2]string{{"a", "a1"}, {"a", "a2"}, {"a", "a3"}, {"b", "b1"}}
	for _, calls := range [][][2]string{limitedOrderCalls, reversedCalls()} {
		require.Equal(t, want, facts(calls, map[string]any{"limit": float64(4)}))
		require.Equal(t, want, facts(calls, map[string]any{"limit": float64(4), "id": "x.go"}))
	}
}
