//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// An agent that names a symbol and its file as two selectors is told the one
// selector that works, and that selector resolves.
func TestSelectorPairSuggestsTheFileScopedSymbol(t *testing.T) {
	s, _, _, _ := setupOverlayServer(t)
	call := func(target map[string]any) (bool, string) {
		t.Helper()
		res, err := s.handleFacade(t.Context(), "read", makeReq("read", map[string]any{
			"operation": "symbol", "target": target, "output": map[string]any{"format": "json"},
		}))
		require.NoError(t, err)
		return res.IsError, toolResultText(res)
	}
	suggestion := func(text string) any {
		t.Helper()
		var refused StructuredError
		require.NoError(t, json.Unmarshal([]byte(text), &refused))
		require.Contains(t, refused.Message, "target must contain exactly one selector")
		return refused.Data["suggested_target"]
	}

	for _, target := range []map[string]any{
		{"file": "target.go", "symbol": "Target"},
		{"file": "target.go", "symbol": "target.go::Target"},
		{"file": "target.go", "symbol": " Target ", "query": ""}, // an empty selector is absent
	} {
		isErr, text := call(target)
		require.True(t, isErr, text)
		require.Contains(t, text, `target.symbol \"target.go::Target\"`)
		suggested, ok := suggestion(text).(map[string]any)
		require.True(t, ok, text)
		require.Equal(t, map[string]any{"symbol": "target.go::Target"}, suggested)

		isErr, text = call(suggested)
		require.False(t, isErr, text)
		require.Contains(t, text, "func Target()")
	}

	isErr, text := call(map[string]any{"file": "target.go", "query": "Target"})
	require.True(t, isErr, text)
	require.Nil(t, suggestion(text), "only a file and symbol pair has a file-scoped form")
}
