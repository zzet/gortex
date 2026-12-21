package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// callAnalyzeBottlenecks invokes the analyze handler for kind=bottlenecks
// and returns the decoded rows keyed by symbol id. A high cognitive
// metric is stamped on the fixture functions so every node clears the
// "at least one reason" emit gate and shows up in the result — that lets
// the test read each function's transitive_loop_depth directly, even for
// nodes whose own loop depth is zero.
func callAnalyzeBottlenecks(t *testing.T, srv *Server, extra map[string]any) map[string]map[string]any {
	t.Helper()
	args := map[string]any{"kind": "bottlenecks"}
	for k, v := range extra {
		args[k] = v
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "analyze"
	req.Params.Arguments = args
	res, err := srv.handleAnalyze(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "analyze bottlenecks must not error: %+v", res.Content)
	text := res.Content[0].(mcplib.TextContent).Text
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out), "json: %s", text)

	byID := map[string]map[string]any{}
	rows, _ := out["functions"].([]any)
	for _, r := range rows {
		row := r.(map[string]any)
		byID[row["id"].(string)] = row
	}
	return byID
}

// addBottleneckFn drops one function node with the given loop depth into
// the graph. cognitive is stamped so the node always emits a row.
func addBottleneckFn(g graph.Store, id, file string, loopDepth, cognitive int) {
	g.AddNode(&graph.Node{
		ID: id, Kind: graph.KindFunction, Name: id,
		FilePath: file, StartLine: 1, EndLine: 5,
		Meta: map[string]any{
			"loop_depth": float64(loopDepth),
			"cognitive":  float64(cognitive),
		},
	})
}

func addBottleneckCall(g graph.Store, from, to, file string) {
	g.AddEdge(&graph.Edge{
		From: from, To: to,
		Kind: graph.EdgeCalls, FilePath: file, Line: 1,
	})
}
