//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// A caller that spells the discriminator `op` instead of `operation` (`kind`
// for analyze) used to get the facade's default or inferred operation and no
// error, an answer to a question it did not ask. Every facade refuses the
// field and names the one it accepts, on the facade-v1 surface and on the
// legacy surface, where explore, analyze and review keep their legacy names.
func TestFacadeRefusesTopLevelOpField(t *testing.T) {
	// The value under `op` is never dispatched once refused, but keep any
	// operation that does slip through away from GitHub and the real home.
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GORTEX_USE_GH_AUTH", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	for _, surface := range []string{FacadeSurfaceVersion, ""} {
		name := surface
		if name == "" {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("GORTEX_TOOLS", surface)
			srv, _ := setupTestServer(t)
			covered := 0
			for _, facade := range facadeToolNames() {
				// A legacy session blocks the facade-only names outright; only the
				// names a facade shares with a legacy tool are callable there.
				if _, reused := srv.facades.legacy(facade); surface == "" && !reused {
					continue
				}
				covered++
				t.Run(facade, func(t *testing.T) {
					want := "operation"
					if facade == "analyze" {
						want = "kind"
					}
					// A real operation name under the wrong key: the refusal must
					// not depend on the value being unknown.
					op := "help"
					if operations := facadeCanonicalOperationNames(facade); len(operations) > 0 {
						op = operations[0]
					}

					res := callToolByName(t, srv, context.Background(), facade, map[string]any{"op": op})
					text := toolResultText(res)
					require.True(t, res.IsError, "%s accepted op=%q: %.300s", facade, op, text)

					var structured StructuredError
					require.NoError(t, json.Unmarshal([]byte(text), &structured), "%s: %.300s", facade, text)
					require.Equal(t, ErrCodeInvalidArgument, structured.ErrorCode)
					require.Equal(t, "op", structured.Data["field"], "%s: %s", facade, structured.Message)
					require.Equal(t, want, structured.Data["suggested_field"], "%s: %s", facade, structured.Message)
					require.Contains(t, structured.Message, want)
				})
			}
			if surface == "" {
				require.GreaterOrEqual(t, covered, 3, "explore, analyze and review keep their legacy names")
			} else {
				require.Equal(t, len(facadeToolNames()), covered)
			}
		})
	}
}

// Only the top level is refused: `op` is the declared field of an edit batch
// item, and `op` next to a correct `operation` is still a field no facade reads.
func TestRefuseFacadeOpFieldScope(t *testing.T) {
	require.Nil(t, refuseFacadeOpField("edit", map[string]any{
		"operation": "batch",
		"changes": []any{
			map[string]any{"op": "edit_file", "path": "main.go", "old_string": "a", "new_string": "b"},
			map[string]any{"op": "delete_file", "path": "old.go", "expected_sha256": "0"},
		},
	}), "changes[].op belongs to the batch item")
	require.Nil(t, refuseFacadeOpField("search", map[string]any{"operation": "text", "query": "x"}))
	require.Nil(t, refuseFacadeOpField("search", nil))

	refused := refuseFacadeOpField("search", map[string]any{"operation": "text", "op": "text", "query": "x"})
	require.NotNil(t, refused, "op is refused even when operation is also present")
	require.True(t, refused.IsError)
}
