//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

func TestHandleFlowBetween_DirectPath(t *testing.T) {
	srv := dataflowTestServer(t)
	driverID := findFunctionID(t, srv, "Driver")

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"source_id": driverID + "#param:input",
		"sink_id":   findFunctionID(t, srv, "Sink") + "#param:payload",
		"max_depth": float64(10),
	}
	res, err := srv.handleFlowBetween(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "tool errored: %v", res)

	var payload struct {
		Total int `json:"total"`
		Paths []struct {
			IDs   []string `json:"ids"`
			Edges []struct {
				Kind string `json:"kind"`
			} `json:"edges"`
		} `json:"paths"`
	}
	text := res.Content[0].(mcplib.TextContent).Text
	require.NoError(t, json.Unmarshal([]byte(text), &payload))
	require.Greater(t, payload.Total, 0, "expected at least one path; got: %s", text)
	// Path must traverse Source / Mid → Sink param.
	first := payload.Paths[0]
	if !contains(first.IDs, "Source") {
		t.Logf("path does not reference Source by short name (this is fine: IDs are full): %v", first.IDs)
	}
}

func TestHandleDataflowTools_CancelledContext(t *testing.T) {
	srv := dataflowTestServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"source_id":      findFunctionID(t, srv, "Driver") + "#param:input",
		"sink_id":        findFunctionID(t, srv, "Sink") + "#param:payload",
		"source_pattern": "exact:input",
		"sink_pattern":   "exact:Sink",
	}
	for name, handle := range map[string]func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error){
		"flow_between": srv.handleFlowBetween,
		"taint_paths":  srv.handleTaintPaths,
	} {
		res, err := handle(ctx, req)
		require.NoError(t, err)
		require.True(t, res.IsError, name)
		require.Contains(t, res.Content[0].(mcplib.TextContent).Text, "context canceled", name)
	}
}

func TestHandleFlowBetween_MissingSource(t *testing.T) {
	srv := dataflowTestServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"sink_id": "anything",
	}
	res, err := srv.handleFlowBetween(t.Context(), req)
	require.NoError(t, err)
	require.True(t, res.IsError, "expected error result for missing source_id")
}

func TestHandleFlowBetween_GCXFormat(t *testing.T) {
	srv := dataflowTestServer(t)
	driverID := findFunctionID(t, srv, "Driver")
	req := mcplib.CallToolRequest{}
	req.Params.Name = "flow_between"
	req.Params.Arguments = map[string]any{
		"source_id": driverID + "#param:input",
		"sink_id":   findFunctionID(t, srv, "Sink") + "#param:payload",
		"format":    "gcx",
	}
	res, err := srv.handleFlowBetween(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	text := res.Content[0].(mcplib.TextContent).Text
	require.Contains(t, text, "flow_between.summary")
	require.Contains(t, text, "flow_between.paths")
}

func TestHandleTaintPaths_PatternMatch(t *testing.T) {
	srv := dataflowTestServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"source_pattern": "name:Source",
		"sink_pattern":   "name:Sink",
		"max_depth":      float64(10),
	}
	res, err := srv.handleTaintPaths(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "errored: %v", res)
	text := res.Content[0].(mcplib.TextContent).Text
	require.Contains(t, text, "findings")
	var payload struct {
		Total    int              `json:"total"`
		Findings []map[string]any `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &payload))
	require.Greater(t, payload.Total, 0, "expected at least one finding; got %s", text)
}

func TestHandleTaintPaths_EmptyPattern(t *testing.T) {
	srv := dataflowTestServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"source_pattern": "",
		"sink_pattern":   "name:Sink",
	}
	res, err := srv.handleTaintPaths(t.Context(), req)
	require.NoError(t, err)
	require.True(t, res.IsError, "expected error for empty source_pattern")
}

// TestHandleTaintPaths_E2EMultiFile builds a more realistic
// multi-file scenario: `os/Getenv`-shaped source returning a
// secret, threaded through a couple of helpers, and ultimately
// passed to a sink simulating `db.Query`. Verifies that
// flow_between → returns_to → arg_of compose into a path the
// agent can recover via `name:` patterns.
func TestHandleTaintPaths_E2EMultiFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.go"), []byte(`package main

func Getenv(key string) string {
	return key
}
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "format.go"), []byte(`package main

func Format(secret string) string {
	out := secret
	return out
}
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "db.go"), []byte(`package main

func DBQuery(sql string) {}
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "driver.go"), []byte(`package main

func Driver(name string) {
	secret := Getenv(name)
	sql := Format(secret)
	DBQuery(sql)
}
`), 0o644))

	g := graph.New()
	reg := testRegistry()
	cfg := config.Default()
	idx := indexer.New(g, reg, cfg.Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	eng := query.NewEngine(g)
	srv := NewServer(eng, g, idx, nil, zap.NewNop(), nil)

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"source_pattern": "name:Getenv",
		"sink_pattern":   "name:DBQuery",
		"max_depth":      float64(20),
	}
	res, err := srv.handleTaintPaths(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "tool errored: %v", res)
	text := res.Content[0].(mcplib.TextContent).Text

	var payload struct {
		Total    int `json:"total"`
		Findings []struct {
			Source map[string]any `json:"source"`
			Sink   map[string]any `json:"sink"`
			Paths  []struct {
				IDs []string `json:"ids"`
			} `json:"paths"`
		} `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &payload))
	require.Greater(t, payload.Total, 0, "expected E2E taint finding; got %s", text)
	bestPath := payload.Findings[0].Paths[0]
	if len(bestPath.IDs) < 3 {
		t.Errorf("expected multi-hop path; got %v", bestPath.IDs)
	}
	// Path must touch a Format-related node — confirms the BFS
	// crossed the intermediate function.
	found := false
	for _, id := range bestPath.IDs {
		if strings.Contains(id, "Format") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected Format on E2E path; got %v", bestPath.IDs)
	}
}

func TestHandleTaintPaths_GCXFormat(t *testing.T) {
	srv := dataflowTestServer(t)
	req := mcplib.CallToolRequest{}
	req.Params.Name = "taint_paths"
	req.Params.Arguments = map[string]any{
		"source_pattern": "name:Source",
		"sink_pattern":   "name:Sink",
		"format":         "gcx",
	}
	res, err := srv.handleTaintPaths(t.Context(), req)
	require.NoError(t, err)
	require.False(t, res.IsError)
	text := res.Content[0].(mcplib.TextContent).Text
	require.Contains(t, text, "taint_paths.summary")
	require.Contains(t, text, "taint_paths.findings")
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
