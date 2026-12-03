package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Any symbol join would consult the stale selected/base graph and incorrectly
// imply that it describes the currently pending checkout. Other reader calls
// also fail because the embedded interface deliberately has no implementation.
type pendingDetectReader struct {
	graph.Reader
	reads int
}

func (r *pendingDetectReader) GetFileNodes(string) []*graph.Node {
	r.reads++
	panic("pending checkout detection must not read graph symbols")
}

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
	var req mcp.CallToolRequest
	req.Params.Name = "detect_changes"
	req.Params.Arguments = map[string]any{"scope": "staged", "format": "json"}
	result, err := stack.srv.handleDetectChanges(ctx, req)
	require.NoError(t, err)
	require.False(t, result.IsError)
	payload := lifecycleResultPayload(t, result)
	require.Equal(t, false, payload["complete"])
	require.Equal(t, "UNKNOWN", payload["risk"])
	require.Equal(t, "pending", payload["graph_status"])
	require.Equal(t, root, payload["repo_root"])
	require.Equal(t, []any{"edit.go"}, payload["changed_files"])
	require.Empty(t, payload["changed_symbols"])
	require.Zero(t, reader.reads)
}

func detectChangesFacade(t *testing.T, srv *Server, scope string) *mcp.CallToolResult {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Name = "change"
	req.Params.Arguments = map[string]any{"operation": "detect", "options": map[string]any{"scope": scope, "format": "json"}}
	result, err := srv.handleFacade(context.Background(), "change", req)
	require.NoError(t, err)
	return result
}

// A tracked root without Git metadata can still be edited, so detection has to
// say why it cannot list the change instead of forwarding Git's usage text.
func TestDetectChangesNonGitRoot(t *testing.T) {
	srv, root := setupTestServer(t)
	if _, inside := gitWorkTreeOf(root); inside {
		t.Skipf("temporary directory %s is inside a git work tree", root)
	}
	for _, scope := range []string{"unstaged", "staged"} {
		t.Run(scope, func(t *testing.T) {
			result := detectChangesFacade(t, srv, scope)
			require.True(t, result.IsError)
			text := resultText(result)
			require.Contains(t, text, "capability_unavailable")
			require.Contains(t, text, `change(operation:"receipt", receipt:"<mutation_receipt>")`)
			require.Contains(t, text, root)
			require.NotContains(t, text, "usage:")
			require.NotContains(t, text, "git diff failed")
		})
	}

	// An argument Gortex rejects before Git runs is still reported as such.
	var req mcp.CallToolRequest
	req.Params.Name = "change"
	req.Params.Arguments = map[string]any{"operation": "detect", "options": map[string]any{"scope": "compare", "base_ref": "-bad"}}
	result, err := srv.handleFacade(context.Background(), "change", req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, resultText(result), "invalid git revision")
	require.NotContains(t, resultText(result), "capability_unavailable")
}

func TestDetectChangesGitRootStillDiffs(t *testing.T) {
	srv, root := setupTestServer(t)
	checkoutMutationGit(t, root, "init")
	checkoutMutationGit(t, root, "add", "main.go")
	checkoutMutationGit(t, root, "-c", "commit.gpgSign=false", "commit", "-m", "baseline")
	path := filepath.Join(root, "main.go")
	source, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(source, []byte("\nfunc added() {}\n")...), 0o644))

	payload := resultJSON(t, detectChangesFacade(t, srv, "unstaged"))
	require.Equal(t, []any{"main.go"}, payload["changed_files"])

	var req mcp.CallToolRequest
	req.Params.Name = "change"
	req.Params.Arguments = map[string]any{"operation": "detect", "options": map[string]any{"scope": "compare", "base_ref": "no-such-branch"}}
	result, err := srv.handleFacade(context.Background(), "change", req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, resultText(result), "git diff failed", "a Git failure inside a work tree keeps Git's own error")
	require.NotContains(t, resultText(result), "capability_unavailable")
}

func TestGitWorkTreeOf(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	if _, inside := gitWorkTreeOf(base); inside {
		t.Skipf("temporary directory %s is inside a git work tree", base)
	}
	main := filepath.Join(base, "main")
	nested := filepath.Join(main, "pkg", "nested")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	checkoutMutationGit(t, main, "init")
	require.NoError(t, os.WriteFile(filepath.Join(main, "a.txt"), []byte("a\n"), 0o644))
	checkoutMutationGit(t, main, "add", "a.txt")
	checkoutMutationGit(t, main, "-c", "commit.gpgSign=false", "commit", "-m", "baseline")
	linked := filepath.Join(base, "linked")
	checkoutMutationGit(t, main, "worktree", "add", "--quiet", linked)
	plain := filepath.Join(base, "plain")
	require.NoError(t, os.MkdirAll(plain, 0o755))

	for _, dir := range []string{main, nested, linked} {
		_, inside := gitWorkTreeOf(dir)
		require.True(t, inside, "%s is a repository, a subdirectory of one, or a linked worktree", dir)
	}
	abs, inside := gitWorkTreeOf(plain)
	require.False(t, inside)
	require.Equal(t, plain, abs)
}
