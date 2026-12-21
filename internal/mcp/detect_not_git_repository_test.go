//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A tracked root that is not a git repository cannot be diffed, so detect names
// the reason and points at `ranges` instead of echoing git's usage text.
func TestDetectChangesOnANonGitRootNamesTheReason(t *testing.T) {
	stack := newViewStack(t)
	root := t.TempDir()
	ctx := WithSessionCWD(WithSessionID(context.Background(), "detect-not-git"), stack.repoRoot)
	ctx = withCheckoutControl(ctx, &checkoutControlScope{
		Checkout: store_sqlite.Checkout{
			CheckoutID: viewTestWorktree,
			RootPath:   root,
		},
		RepoPrefix:     "repo",
		CheckoutScoped: true,
	})
	t.Run("selected checkout", func(t *testing.T) {
		requireNonGitDetection(t, stack.srv, ctx, root)
	})
	t.Run("explicit embedded index", func(t *testing.T) {
		srv := critiqueTestServer(t)
		srv.SetEmbeddedIndexRoot(root)
		requireNonGitDetection(t, srv, t.Context(), root)
	})
}

func requireNonGitDetection(t *testing.T, srv *Server, ctx context.Context, root string) {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Name = "detect_changes"
	req.Params.Arguments = map[string]any{"scope": "unstaged", "format": "json"}
	result, err := srv.handleDetectChanges(ctx, req)
	require.NoError(t, err)
	require.True(t, result.IsError)

	body, ok := singleTextContent(result)
	require.True(t, ok, "%+v", result.Content)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &payload), body)
	require.Equal(t, string(ErrCodeNotGitRepository), payload["error_code"])
	require.NotContains(t, body, "usage: git diff")

	data, ok := payload["data"].(map[string]any)
	require.True(t, ok, "%+v", payload)
	require.Equal(t, root, data["repo_root"])
	require.Contains(t, data["hint"], "ranges")
}
