package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// TestStoredCheckoutReadsOnlyItsOwnWorktree stores the checkout row first, as
// an older version left it, and changes the folder afterwards.
func TestStoredCheckoutReadsOnlyItsOwnWorktree(t *testing.T) {
	const content = "made-up content"
	for name, tc := range map[string]struct {
		arrange func(t *testing.T, v *viewStack)
		served  bool
	}{
		"linked": {arrange: func(*testing.T, *viewStack) {}, served: true},
		"linked with a relative path": {served: true, arrange: func(t *testing.T, v *viewStack) {
			writeWorktreeGitFile(t, v, "gitdir: ../repo/.git/worktrees/wt\n")
		}},
		"no .git": {arrange: func(t *testing.T, v *viewStack) {
			require.NoError(t, os.Remove(filepath.Join(v.worktreeRoot, ".git")))
		}},
		".git is a folder": {arrange: func(t *testing.T, v *viewStack) {
			require.NoError(t, os.Remove(filepath.Join(v.worktreeRoot, ".git")))
			require.NoError(t, os.Mkdir(filepath.Join(v.worktreeRoot, ".git"), 0o755))
		}},
		"another repository": {arrange: func(t *testing.T, v *viewStack) {
			linkViewWorktree(t, v.worktreeRoot, filepath.Join(v.otherRoot, ".git", "worktrees", "wt"))
		}},
		"unreadable content": {arrange: func(t *testing.T, v *viewStack) {
			writeWorktreeGitFile(t, v, "")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			v := newViewStack(t)
			file := filepath.Join(v.worktreeRoot, "notes.txt")
			require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
			tc.arrange(t, v)
			read := func(cwd string, view map[string]any) string {
				args := map[string]any{"path": file}
				if view != nil {
					args["view"] = view
				}
				req := mcplib.CallToolRequest{}
				req.Params.Name = "read_file"
				req.Params.Arguments = args
				res, err := v.srv.wrapToolHandler(v.srv.handleReadFile)(sessionCtx("s-"+t.Name(), cwd), req)
				require.NoError(t, err)
				return viewResultText(t, res)
			}
			for way, text := range map[string]string{
				"by checkout id": read(v.repoRoot, map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}),
				"by path":        read(v.repoRoot, map[string]any{"kind": "worktree", "path": v.worktreeRoot}),
				"from inside":    read(v.worktreeRoot, nil),
				"absolute path":  read(v.repoRoot, nil),
			} {
				if tc.served {
					require.Contains(t, text, content, way)
				} else {
					require.NotContains(t, text, content, way)
				}
			}
		})
	}
}

func writeWorktreeGitFile(t *testing.T, v *viewStack, text string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(v.worktreeRoot, ".git"), []byte(text), 0o644))
}

// A checkout whose folder is refused stays in the catalog: the request is
// refused, and the row is the reconciler's to change.
func TestRefusedCheckoutKeepsItsRow(t *testing.T) {
	v := newViewStack(t)
	require.NoError(t, os.Remove(filepath.Join(v.worktreeRoot, ".git")))
	_, _, err := v.srv.registeredCheckoutForPath(context.Background(), v.worktreeRoot)
	require.Equal(t, graphview.CodeCheckoutInaccessible, graphview.CodeOf(err))
	require.ErrorContains(t, err, "has no .git file")
	row, found, err := v.store.Catalog().GetCheckout(context.Background(), viewTestWorktree)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.CheckoutStateReady, row.State)
}
