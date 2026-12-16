package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A bare clone tracks one checkout (web/.worktrees/main) as its root. A path
// typed relative to the workspace that names a sibling checkout must read that
// checkout, not a missing file under main.
func TestResolveFilePath_WorkspaceRelativeNestedWorktree(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	seed := filepath.Join(t.TempDir(), "seed")
	gitInitWorktreeRepo(t, seed)
	gitInit(t, seed, "branch", "feature")
	repo := filepath.Join(workspace, "web")
	gitInit(t, workspace, "clone", "-q", "--bare", "--", seed, filepath.Join(repo, ".git"))
	mainCheckout := filepath.Join(repo, ".worktrees", "main")
	feature := filepath.Join(repo, ".worktrees", "feature")
	gitInit(t, repo, "worktree", "add", "-q", mainCheckout, "main")
	gitInit(t, repo, "worktree", "add", "-q", feature, "feature")
	require.NoError(t, os.WriteFile(filepath.Join(feature, "README.md"), []byte("feature\n"), 0o644))

	prefix, _ := trackRepoPrefix(t, srv, map[string]any{"path": repo, "name": "web"})
	require.Equal(t, "web", prefix)
	root, ok := srv.multiIndexer.RepoRoot(prefix)
	require.True(t, ok)
	require.Equal(t, resolvePath(t, mainCheckout), resolvePath(t, root))
	ctx := WithSessionCWD(context.Background(), workspace)
	// Live precondition: the sibling checkout is readable by absolute path.
	trackRepoPrefix(t, srv, map[string]any{"path": feature, "name": "web-feature"})
	_, _, err := srv.resolveFilePath(ctx, filepath.Join(feature, "README.md"))
	require.NoError(t, err)

	t.Run("sibling checkout file resolves to that checkout", func(t *testing.T) {
		abs, _, err := srv.resolveFilePath(ctx, prefix+"/.worktrees/feature/README.md")
		require.NoError(t, err)
		require.Equal(t, resolvePath(t, filepath.Join(feature, "README.md")), resolvePath(t, abs))
	})

	t.Run("file under the tracked root keeps the root", func(t *testing.T) {
		abs, _, err := srv.resolveFilePath(ctx, prefix+"/lib.go")
		require.NoError(t, err)
		require.Equal(t, resolvePath(t, filepath.Join(mainCheckout, "lib.go")), resolvePath(t, abs))
	})

	t.Run("no session directory keeps the old resolution", func(t *testing.T) {
		abs, _, err := srv.resolveFilePath(context.Background(), prefix+"/.worktrees/feature/README.md")
		require.NoError(t, err)
		require.Equal(t, filepath.Join(root, ".worktrees", "feature", "README.md"), abs)
	})
}
