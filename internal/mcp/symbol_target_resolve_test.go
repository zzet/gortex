//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/graph"
)

// addDuplicateNamedSymbols adds two definitions sharing the bare name "Dup",
// so a bare-name lookup is ambiguous.
func addDuplicateNamedSymbols(srv *Server) {
	srv.graph.AddNode(&graph.Node{ID: "a.go::Dup", Kind: graph.KindFunction, Name: "Dup", FilePath: "a.go"})
	srv.graph.AddNode(&graph.Node{ID: "b.go::Dup", Kind: graph.KindFunction, Name: "Dup", FilePath: "b.go"})
}

// The subgraph tools accept a bare symbol name the same way get_callers does.
func TestSubgraphTools_ResolveBareName(t *testing.T) {
	srv, _ := setupTestServer(t)
	for _, tc := range []struct {
		tool, id string
	}{
		{"get_dependents", "helper"},
		{"get_dependencies", "main"},
		{"find_usages", "helper"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			out := decodeJSONResult(t, callTool(t, srv, tc.tool, map[string]any{"id": tc.id}))
			edges, _ := out["edges"].([]any)
			assert.NotEmpty(t, edges, "%s(%q) must resolve the bare name, got %v", tc.tool, tc.id, out)
		})
	}
}

// A bare name matching several definitions returns the candidates instead of
// an empty traversal.
func TestSubgraphTools_AmbiguousBareName(t *testing.T) {
	srv, _ := setupTestServer(t)
	addDuplicateNamedSymbols(srv)
	for _, tool := range []string{"get_dependents", "get_dependencies", "find_usages"} {
		t.Run(tool, func(t *testing.T) {
			out := decodeJSONResult(t, callTool(t, srv, tool, map[string]any{"id": "Dup"}))
			assert.Equal(t, true, out["ambiguous"], "%s: %v", tool, out)
			cands, _ := out["candidates"].([]any)
			assert.Len(t, cands, 2)
		})
	}
}

// An id that is not in the index reports symbol_not_found instead of an
// empty success that reads as "nothing depends on this".
func TestSubgraphTools_MissingSymbolNotFound(t *testing.T) {
	srv, _ := setupTestServer(t)
	for _, tool := range []string{"get_dependents", "get_dependencies", "find_usages"} {
		for _, id := range []string{"DoesNotExistXYZ", "main.go::DoesNotExistXYZ"} {
			t.Run(tool+"/"+id, func(t *testing.T) {
				out := decodeJSONResult(t, callTool(t, srv, tool, map[string]any{"id": id}))
				assert.Equal(t, string(ErrCodeSymbolNotFound), out["condition"], "%s(%q): %v", tool, id, out)
				assert.Equal(t, true, out["recoverable"])
			})
		}
	}
}

func TestExplainChangeImpact_ResolvesBareName(t *testing.T) {
	srv, _ := setupTestServer(t)
	out := decodeJSONResult(t, callTool(t, srv, "explain_change_impact", map[string]any{"ids": "helper"}))
	assert.EqualValues(t, 1, out["total_affected"], "%v", out)
	_, hasUnresolved := out["unresolved_ids"]
	assert.False(t, hasUnresolved)
}

func TestExplainChangeImpact_AmbiguousBareName(t *testing.T) {
	srv, _ := setupTestServer(t)
	addDuplicateNamedSymbols(srv)
	out := decodeJSONResult(t, callTool(t, srv, "explain_change_impact", map[string]any{"ids": "Dup"}))
	assert.Equal(t, true, out["ambiguous"], "%v", out)
}

// When no id resolves, the answer lists them and is neither complete nor LOW.
func TestExplainChangeImpact_AllUnresolved(t *testing.T) {
	srv, _ := setupTestServer(t)
	out := decodeJSONResult(t, callTool(t, srv, "explain_change_impact", map[string]any{"ids": "DoesNotExistXYZ"}))
	assert.Equal(t, []any{"DoesNotExistXYZ"}, out["unresolved_ids"], "%v", out)
	assert.Equal(t, false, out["complete"])
	assert.NotEqual(t, "LOW", out["risk"])
}

// A partially resolved request still answers for the ids it found, but lists
// the rest and is never reported as complete or LOW risk.
func TestExplainChangeImpact_PartiallyUnresolved(t *testing.T) {
	srv, _ := setupTestServer(t)
	out := decodeJSONResult(t, callTool(t, srv, "explain_change_impact", map[string]any{
		"ids": "main.go::Config,DoesNotExistXYZ",
	}))
	assert.Equal(t, []any{"DoesNotExistXYZ"}, out["unresolved_ids"], "%v", out)
	assert.Equal(t, false, out["complete"])
	assert.NotEqual(t, "LOW", out["risk"])
}
