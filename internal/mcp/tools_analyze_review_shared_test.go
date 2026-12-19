package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// callAnalyzeReview runs analyze kind=review and decodes the JSON
// payload. A tool-level error fails the test.
func callAnalyzeReview(t *testing.T, srv *Server, extra map[string]any) map[string]any {
	t.Helper()
	args := map[string]any{"kind": "review"}
	for k, v := range extra {
		args[k] = v
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "analyze"
	req.Params.Arguments = args
	res, err := srv.handleAnalyze(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "analyze review must not error: %+v", res.Content)
	text := res.Content[0].(mcplib.TextContent).Text
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out), "json: %s", text)
	return out
}

func addFnNode(srv *Server, file, name string, start, end int, meta map[string]any) string {
	id := file + "::" + name
	srv.graph.AddNode(&graph.Node{
		ID: id, Kind: graph.KindFunction, Name: name,
		FilePath: file, Language: "go", StartLine: start, EndLine: end, Meta: meta,
	})
	return id
}
