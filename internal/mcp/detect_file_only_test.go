//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestDetectChangesPendingCheckoutDoesNotReadGraph(t *testing.T) {
	stack := newViewStack(t)
	root := stack.worktreeRoot
	require.NoError(t, os.MkdirAll(root, 0o755))
	checkoutMutationGit(t, root, "init")
	checkoutMutationGit(t, root, "config", "user.name", "Gortex Test")
	checkoutMutationGit(t, root, "config", "user.email", "test@gortex.invalid")
	path := filepath.Join(root, "edit.go")
	require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc Before() {}\n"), 0o644))
	checkoutMutationGit(t, root, "add", ".")
	checkoutMutationGit(t, root, "commit", "-m", "baseline")
	require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc After() {}\n"), 0o644))
	checkoutMutationGit(t, root, "add", "edit.go")

	ctx := WithSessionCWD(WithSessionID(context.Background(), "detect-file-only"), stack.repoRoot)
	ctx = withCheckoutControl(ctx, &checkoutControlScope{
		Checkout: store_sqlite.Checkout{
			CheckoutID: viewTestWorktree,
			RootPath:   root,
		},
		RepoPrefix:     "repo",
		CheckoutScoped: true,
	})
	reader := &pendingDetectReader{}
	ctx = withRequestView(ctx, &requestView{reader: reader})
	for _, tc := range []struct{ name, path string }{{"repo", ""}, {"file", "edit.go"}} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"scope": "staged", "format": "json"}
			if tc.path != "" {
				args["path"] = tc.path
			}
			var req mcp.CallToolRequest
			req.Params.Name, req.Params.Arguments = "detect_changes", args
			result, err := stack.srv.handleDetectChanges(ctx, req)
			require.NoError(t, err)
			require.False(t, result.IsError)
			payload := lifecycleResultPayload(t, result)
			require.Equal(t, false, payload["complete"])
			require.Equal(t, "UNKNOWN", payload["risk"])
			require.Equal(t, "pending", payload["graph_status"])
			require.Equal(t, root, payload["repo_root"])
			require.Equal(t, []any{"edit.go"}, payload["changed_files"])
			require.Equal(t, []any{}, payload["changed_symbols"])
			require.Equal(t, []any{}, payload["impact_seed_ids"])
			require.EqualValues(t, 0, payload["counts"].(map[string]any)["seed_symbols"])
			require.Zero(t, reader.reads)
		})
	}
}
