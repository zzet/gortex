//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// change.verify takes its symbol inside source.changes, and agents keep aiming
// target.symbol at it. The refusal carries the request the operation does
// take, and that request, filled in, is answered.
func TestSelectorRefusalShowsTheOperationsRequest(t *testing.T) {
	s, _, _, _ := setupOverlayServer(t)
	call := func(args map[string]any) (bool, string) {
		t.Helper()
		args["output"] = map[string]any{"format": "json"}
		res, err := s.handleFacade(t.Context(), "change", makeReq("change", args))
		require.NoError(t, err)
		return res.IsError, toolResultText(res)
	}

	isErr, text := call(map[string]any{
		"operation": "verify", "target": map[string]any{"symbol": "target.go::Target"},
		"options": map[string]any{"new_signature": "func Target(x int)"},
	})
	require.True(t, isErr, text)
	var refused StructuredError
	require.NoError(t, json.Unmarshal([]byte(text), &refused))
	require.Equal(t, "unsupported_target", refused.Data["reason"])
	example := map[string]any{"operation": "verify", "source": map[string]any{
		"changes": []any{map[string]any{"symbol_id": "<symbol>", "new_signature": "<signature>"}},
	}}
	require.Equal(t, example, refused.Data["example"])
	require.Contains(t, refused.Message, `Send it as {"operation":"verify","source":{"changes":[{"new_signature":"<signature>","symbol_id":"<symbol>"}]}}.`)

	isErr, text = call(map[string]any{"operation": "verify", "source": map[string]any{
		"changes": []any{map[string]any{"symbol_id": "target.go::Target", "new_signature": "func Target(x int)"}},
	}})
	require.False(t, isErr, text)
	require.Contains(t, text, "caller.go::Caller")
}

// The two operations whose published request used to be refused when sent:
// relations.declaration's target.query and explore.localize's task.
func TestPublishedRequestsAreAccepted(t *testing.T) {
	s, _, _, _ := setupOverlayServer(t)
	res, err := s.handleFacade(t.Context(), "relations", makeReq("relations", map[string]any{
		"operation": "declaration", "target": map[string]any{"query": "Target("}, "output": map[string]any{"format": "json"},
	}))
	require.NoError(t, err)
	require.NotContains(t, toolResultText(res), "unsupported_target")

	legacy, ok := s.facades.legacy("explore")
	require.True(t, ok)
	spec := facadeOperationSpec{Facade: "explore", Operation: "localize", Legacy: "explore"}
	shape := facadeRequestShape(spec, legacy.tool.InputSchema.Properties, legacy.tool.InputSchema.Required)
	require.Equal(t, "<task>", shape["task"])
}
