package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// A bare clone tracks web/.worktrees/main as its root; a workspace-relative path into a sibling must reach that sibling.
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

	t.Run("read tool returns the sibling checkout file", func(t *testing.T) {
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"path": prefix + "/.worktrees/feature/README.md"}
		result, err := srv.handleReadFile(ctx, req)
		require.NoError(t, err)
		require.False(t, result.IsError, "%+v", result.Content)
		require.Contains(t, extractTextFromContent(t, result.Content), "feature")
	})

	t.Run("new file in the sibling checkout resolves to that checkout", func(t *testing.T) {
		abs, _, err := srv.resolveFilePath(ctx, prefix+"/.worktrees/feature/absent.md")
		require.NoError(t, err)
		require.Equal(t, resolvePath(t, feature)+"/absent.md", resolvePath(t, filepath.Dir(abs))+"/"+filepath.Base(abs))
	})

	t.Run("move inside the sibling checkout keeps both ends there", func(t *testing.T) {
		require.NoError(t, os.WriteFile(filepath.Join(feature, "move-src.md"), []byte("move\n"), 0o644))
		t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
		req := mcplib.CallToolRequest{}
		req.Params.Name = "batch_edit"
		req.Params.Arguments = map[string]any{"edits": []any{map[string]any{
			"op":          "move_file",
			"source":      prefix + "/.worktrees/feature/move-src.md",
			"destination": prefix + "/.worktrees/feature/RENAMED.md",
		}}}
		res, err := srv.handleBatchEdit(ctx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, "%+v", res.Content)
		require.FileExists(t, filepath.Join(feature, "RENAMED.md"))
		require.NoFileExists(t, filepath.Join(feature, "move-src.md"))
		require.NoDirExists(t, filepath.Join(mainCheckout, ".worktrees"))
	})

	t.Run("path into the bare clone folder keeps the tracked root", func(t *testing.T) {
		abs, _, err := srv.resolveFilePath(ctx, prefix+"/stray/README.md")
		require.NoError(t, err)
		require.Equal(t, filepath.Join(root, "stray", "README.md"), abs)
	})

	t.Run("path escaping the tracked root is still refused", func(t *testing.T) {
		_, _, err := srv.resolveFilePath(ctx, prefix+"/../../README.md")
		require.ErrorIs(t, err, errPathEscape)
	})

	t.Run("file under the tracked root keeps the root", func(t *testing.T) {
		abs, _, err := srv.resolveFilePath(ctx, prefix+"/lib.go")
		require.NoError(t, err)
		require.Equal(t, resolvePath(t, filepath.Join(mainCheckout, "lib.go")), resolvePath(t, abs))
	})

	t.Run("routed view keeps answering for its repository", func(t *testing.T) {
		routed := WithSessionCWD(withRequestView(context.Background(), &requestView{
			kind: requestViewKindWorktree, viewRoot: root,
		}), workspace)
		abs, _, err := srv.resolveFilePath(routed, prefix+"/.worktrees/feature/README.md")
		require.NoError(t, err)
		require.Equal(t, resolvePath(t, root), resolvePath(t, abs)[:len(resolvePath(t, root))])
		require.NotContains(t, resolvePath(t, abs), resolvePath(t, feature))
	})

	t.Run("session directory inside the sibling keeps prefixed paths on the root", func(t *testing.T) {
		inside := WithSessionCWD(context.Background(), feature)
		abs, _, err := srv.resolveFilePath(inside, prefix+"/lib.go")
		require.NoError(t, err)
		require.Equal(t, resolvePath(t, filepath.Join(mainCheckout, "lib.go")), resolvePath(t, abs))
	})

	t.Run("worktree of another repository is not treated as a sibling", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "other")
		gitInitWorktreeRepo(t, other)
		foreign := filepath.Join(repo, ".worktrees", "foreign")
		gitInit(t, other, "worktree", "add", "-q", "-b", "foreign", foreign)
		abs, _, err := srv.resolveFilePath(ctx, prefix+"/.worktrees/foreign/lib.go")
		require.NoError(t, err)
		require.Equal(t, filepath.Join(root, ".worktrees", "foreign", "lib.go"), abs)
	})

	t.Run("no session directory keeps the old resolution", func(t *testing.T) {
		abs, _, err := srv.resolveFilePath(context.Background(), prefix+"/.worktrees/feature/README.md")
		require.NoError(t, err)
		require.Equal(t, filepath.Join(root, ".worktrees", "feature", "README.md"), abs)
	})
}

func TestResolveFilePath_WorkspaceRelativeAlias(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	for name, prefix := range map[string]string{".ai": "ai-docs", "web": "web"} {
		root := filepath.Join(workspace, name)
		gitInitWorktreeRepo(t, root)
		trackRepoPrefix(t, srv, map[string]any{"path": root, "name": prefix})
	}
	ctx := WithSessionCWD(context.Background(), workspace)
	for _, file := range []string{"lib.go", "new.md"} {
		abs, rel, err := srv.resolveFilePath(ctx, ".ai/"+file)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(workspace, ".ai", file), abs)
		require.Equal(t, "ai-docs/"+file, rel)
	}
	_, _, err := srv.resolveFilePath(ctx, "lib.go")
	require.Error(t, err)
}
