//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// With answer_deadline, detect_changes answers by that time with the tree it
// diffs even while git is still running, and an answer ready before it is
// returned whole (#1655).
func TestDetectChangesAnswersByDeadline(t *testing.T) {
	stack := newViewStack(t)
	root := stack.worktreeRoot
	require.NoError(t, os.MkdirAll(root, 0o755))
	checkoutMutationGit(t, root, "init")
	path := filepath.Join(root, "edit.go")
	require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc Before() {}\n"), 0o644))
	checkoutMutationGit(t, root, "add", ".")
	checkoutMutationGit(t, root, "commit", "-m", "baseline")
	require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc After() {}\n"), 0o644))

	ctx := WithSessionCWD(WithSessionID(context.Background(), "detect-answer-by"), stack.repoRoot)
	ctx = withCheckoutControl(ctx, &checkoutControlScope{
		Checkout:       store_sqlite.Checkout{CheckoutID: viewTestWorktree, RootPath: root},
		RepoPrefix:     "repo",
		CheckoutScoped: true,
	})
	detect := func(answerBy time.Duration) (map[string]any, time.Duration) {
		var req mcp.CallToolRequest
		req.Params.Name = "detect_changes"
		req.Params.Arguments = map[string]any{
			"scope": "all", "format": "json",
			"answer_deadline": time.Now().Add(answerBy).UTC().Format(time.RFC3339Nano),
		}
		started := time.Now()
		result, err := stack.srv.handleDetectChanges(ctx, req)
		require.NoError(t, err)
		require.False(t, result.IsError)
		return lifecycleResultPayload(t, result), time.Since(started)
	}

	full, _ := detect(10 * time.Second)
	require.Nil(t, full["files_pending"], "an answer ready before the deadline is returned whole")
	require.Equal(t, []any{"edit.go"}, full["changed_files"])
	require.Equal(t, root, full["repo_root"])

	blockedGit(t)
	payload, took := detect(200 * time.Millisecond)
	require.Less(t, took, 2*time.Second, "the answer waited for git")
	require.Equal(t, true, payload["files_pending"])
	require.Equal(t, "pending", payload["graph_status"])
	require.Equal(t, []any{}, payload["impact_seed_ids"])
	require.Equal(t, false, payload["complete"])
	require.Empty(t, payload["changed_files"])
	require.Equal(t, full["repo_root"], payload["repo_root"], "the early answer names a different tree than the full one")
	require.Equal(t, full["repo"], payload["repo"])
}

// An answer_deadline later than wait_deadline lets an answer whose relations
// lag arrive as the labelled partial, file list included, rather than as
// files_pending. (The Stop hook's own ordering of the two is pinned in
// internal/hooks.) A real stall on the same primary checkout names the same
// tree.
func TestDetectChangesLabelledPartialBeatsAnswerDeadline(t *testing.T) {
	s, root := newRelationFixture(t)
	pendingFreshnessReceipt(s, "receipt-answer-by", "",
		writeUnindexed(t, root, "caller.go", "package p\n\nfunc Caller() {\n\tTarget()\n\tTarget()\n}\n"), 12)
	started := time.Now()
	var req mcp.CallToolRequest
	req.Params.Name = "detect_changes"
	req.Params.Arguments = map[string]any{
		"format":          "json",
		"wait_deadline":   started.Add(150 * time.Millisecond).UTC().Format(time.RFC3339Nano),
		"answer_deadline": started.Add(5 * time.Second).UTC().Format(time.RFC3339Nano),
	}
	result, err := s.handleDetectChanges(context.Background(), req)
	require.NoError(t, err)
	payload := lifecycleResultPayload(t, result)
	require.Nil(t, payload["files_pending"], "the labelled partial lost to answer_deadline: %v", payload)
	require.Equal(t, "pending", payload["graph_freshness"])
	require.Equal(t, []any{"caller.go"}, payload["changed_files"], "%v", payload)

	// On a primary checkout too, a stalled call names the tree the full
	// answer diffed.
	blockedGit(t)
	req.Params.Arguments = map[string]any{
		"format":          "json",
		"answer_deadline": time.Now().Add(200 * time.Millisecond).UTC().Format(time.RFC3339Nano),
	}
	result, err = s.handleDetectChanges(context.Background(), req)
	require.NoError(t, err)
	stalled := lifecycleResultPayload(t, result)
	require.Equal(t, true, stalled["files_pending"], "%v", stalled)
	require.Equal(t, payload["repo_root"], stalled["repo_root"])
	require.Equal(t, payload["repo"], stalled["repo"])
}

func TestEmbeddedDetectChanges(t *testing.T) {
	mainRepo := initReviewDiffGitRepo(t, map[string]string{"source.go": "package demo\n", "dir/inside.go": "package dir\n"})
	tree := filepath.Join(t.TempDir(), "linked")
	gitInit(t, mainRepo, "worktree", "add", "-b", "feature", tree)
	tree = resolvePath(t, tree)
	require.NoError(t, os.WriteFile(filepath.Join(tree, "source.go"), []byte("package demo\nfunc Added() {}\n"), 0o644))

	srv := critiqueTestServer(t)
	srv.SetEmbeddedIndexRoot(tree)
	srv.graph.AddNode(&graph.Node{ID: "source.go::Added", Name: "Added", Kind: graph.KindFunction, FilePath: "source.go", StartLine: 2, EndLine: 2})
	for _, args := range []map[string]any{
		{"format": "json"},
		{"format": "json", "repo": tree, "answer_deadline": time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)},
	} {
		res, err := srv.handleDetectChanges(t.Context(), makeReq("detect_changes", args))
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		payload := lifecycleResultPayload(t, res)
		require.Equal(t, tree, payload["repo_root"])
		require.Equal(t, []any{"source.go"}, payload["changed_files"])
		requireChangedSymbol(t, payload, "source.go::Added")
	}

	for _, repo := range []string{mainRepo, ".", "unknown"} {
		_, err := srv.resolveDetectTarget(t.Context(), makeReq("detect_changes", map[string]any{"repo": repo}))
		require.ErrorContains(t, err, "does not match")
	}
	t.Run("stalled Git discovery", func(t *testing.T) {
		blockedGit(t)
		started := time.Now()
		res, err := srv.handleDetectChanges(t.Context(), makeReq("detect_changes", map[string]any{
			"format":          "json",
			"answer_deadline": started.Add(200 * time.Millisecond).UTC().Format(time.RFC3339Nano),
		}))
		require.Less(t, time.Since(started), 2*time.Second, "the answer waited for Git discovery")
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		payload := lifecycleResultPayload(t, res)
		require.Equal(t, true, payload["files_pending"])
		require.Equal(t, false, payload["complete"])
		require.Equal(t, tree, payload["repo_root"])
	})
}

func requireChangedSymbol(t *testing.T, payload map[string]any, id string) {
	t.Helper()
	require.Len(t, payload["changed_symbols"], 1, "%v", payload)
	require.Equal(t, id, payload["changed_symbols"].([]any)[0].(map[string]any)["id"])
}

func TestEmbeddedDetectChangesInSubfolder(t *testing.T) {
	tree := resolvePath(t, initReviewDiffGitRepo(t, map[string]string{"outside.go": "package demo\n", "dir/inside.go": "package dir\n"}))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "outside.go"), []byte("package demo\nfunc Outside() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "dir", "inside.go"), []byte("package dir\nfunc Inside() {}\n"), 0o644))
	srv := critiqueTestServer(t)
	srv.SetEmbeddedIndexRoot(filepath.Join(tree, "dir"))
	srv.graph.AddNode(&graph.Node{ID: "inside.go::Inside", Name: "Inside", Kind: graph.KindFunction, FilePath: "inside.go", StartLine: 2, EndLine: 2})
	detect := func(t *testing.T) {
		t.Helper()
		res, err := srv.handleDetectChanges(t.Context(), makeReq("detect_changes", map[string]any{"format": "json"}))
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		payload := lifecycleResultPayload(t, res)
		require.Equal(t, []any{"inside.go"}, payload["changed_files"])
		requireChangedSymbol(t, payload, "inside.go::Inside")
	}
	detect(t)
	t.Run("own Git index", func(t *testing.T) {
		if _, ok := gitstate.ResolveFamilyDirsFromMarker(tree); !ok {
			t.Skip("checkout metadata cannot establish the index on this host")
		}
		for _, index := range []string{filepath.Join(tree, ".git", "index"), filepath.Join(".git", "index")} {
			t.Setenv("GIT_INDEX_FILE", index)
			detect(t)
		}
	})
}

func TestEmbeddedDetectChangesRejectsForeignWorkTree(t *testing.T) {
	tree := resolvePath(t, initReviewDiffGitRepo(t, map[string]string{"base.go": "package demo\n"}))
	gitInit(t, tree, "config", "core.worktree", t.TempDir())
	srv := critiqueTestServer(t)
	srv.SetEmbeddedIndexRoot(tree)
	res, err := srv.handleDetectChanges(t.Context(), makeReq("detect_changes", nil))
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, toolResultText(res), "outside the Git working tree")
}

func TestEmbeddedDetectChangesWaitsForGitSlot(t *testing.T) {
	tree := resolvePath(t, initReviewDiffGitRepo(t, map[string]string{"base.go": "package demo\n"}))
	srv := critiqueTestServer(t)
	srv.SetEmbeddedIndexRoot(tree)

	// StartOwned keeps a permit while prepare runs; 32 is the largest configurable limit.
	release, admitted := make(chan struct{}), make(chan struct{}, 32)
	var holders sync.WaitGroup
	t.Cleanup(holders.Wait)
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	for range cap(admitted) {
		holders.Go(func() {
			_ = gitcmd.StartOwned(context.Background(), tree, nil, func() error {
				admitted <- struct{}{}
				<-release
				return context.Canceled
			})
		})
	}
	for full := false; !full; {
		select {
		case <-admitted:
		case <-time.After(200 * time.Millisecond):
			full = true
		}
	}
	const held = 3500 * time.Millisecond
	timer := time.AfterFunc(held, free)
	defer timer.Stop()
	started := time.Now()
	res, err := srv.handleDetectChanges(t.Context(), makeReq("detect_changes", map[string]any{"format": "json"}))
	require.NoError(t, err)
	require.False(t, res.IsError, toolResultText(res))
	require.GreaterOrEqual(t, time.Since(started), held, "discovery did not wait for a git slot")
}

func TestEmbeddedDetectChangesPreservesDirectoryNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces from directory names")
	}
	parent := resolvePath(t, t.TempDir())
	plain := filepath.Join(parent, "tree")
	spaced := plain + " "
	for _, root := range []string{plain, spaced} {
		require.NoError(t, os.Mkdir(root, 0o755))
		checkoutMutationGit(t, root, "init")
	}
	srv := critiqueTestServer(t)
	srv.SetEmbeddedIndexRoot(plain)
	_, err := srv.resolveDetectTarget(t.Context(), makeReq("detect_changes", map[string]any{"repo": spaced}))
	require.ErrorContains(t, err, "does not match")

	alias := filepath.Join(parent, "alias")
	require.NoError(t, os.Symlink(spaced, alias))
	srv.SetEmbeddedIndexRoot(spaced)
	for _, selector := range []string{"", spaced, alias} {
		req := makeReq("detect_changes", map[string]any{"repo": selector, "format": "json"})
		res, err := srv.handleDetectChanges(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolResultText(res))
		require.Equal(t, spaced, lifecycleResultPayload(t, res)["repo_root"])
	}
}

func TestEmbeddedDetectChangesReportsDiscoveryFailures(t *testing.T) {
	plain := resolvePath(t, t.TempDir())
	t.Setenv("GIT_INDEX_FILE", filepath.Join(plain, "index"))
	srv := critiqueTestServer(t)
	srv.SetEmbeddedIndexRoot(plain)
	requireText := func(t *testing.T, want string) {
		t.Helper()
		res, err := srv.handleDetectChanges(t.Context(), makeReq("detect_changes", nil))
		require.NoError(t, err)
		require.True(t, res.IsError)
		require.Contains(t, toolResultText(res), want)
	}
	requireText(t, string(ErrCodeNotGitRepository))

	require.NoError(t, os.WriteFile(filepath.Join(plain, ".git"), []byte("broken"), 0o644))
	requireText(t, "git repository discovery failed")
}

func TestEmbeddedDetectChangesRejectsForeignGitIndex(t *testing.T) {
	mainRepo := initReviewDiffGitRepo(t, map[string]string{"base.go": "package demo\n"})
	tree := filepath.Join(t.TempDir(), "linked")
	gitInit(t, mainRepo, "worktree", "add", "-b", "feature", tree)
	tree = resolvePath(t, tree)
	for root, file := range map[string]string{mainRepo: "main_only.go", tree: "linked_only.go"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte("package demo\n"), 0o644))
		gitInit(t, root, "add", file)
	}
	srv := critiqueTestServer(t)
	srv.SetEmbeddedIndexRoot(tree)
	detect := func(t *testing.T) *mcp.CallToolResult {
		t.Helper()
		res, err := srv.handleDetectChanges(t.Context(), makeReq("detect_changes", map[string]any{
			"scope": "staged", "format": "json",
		}))
		require.NoError(t, err)
		return res
	}

	for key, override := range map[string]string{
		"GIT_DIR":              filepath.Join(mainRepo, ".git"),
		"GIT_WORK_TREE":        mainRepo,
		"GIT_COMMON_DIR":       filepath.Join(mainRepo, ".git"),
		"GIT_OBJECT_DIRECTORY": filepath.Join(mainRepo, ".git", "objects"),
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, override)
			res := detect(t)
			require.True(t, res.IsError)
			require.Contains(t, toolResultText(res), key)
			require.NotContains(t, toolResultText(res), "main_only.go")
		})
	}

	t.Run("foreign index", func(t *testing.T) {
		t.Setenv("GIT_INDEX_FILE", filepath.Join(mainRepo, ".git", "index"))
		res := detect(t)
		require.True(t, res.IsError)
		require.Contains(t, toolResultText(res), "GIT_INDEX_FILE")
		require.NotContains(t, toolResultText(res), "main_only.go")
	})

	t.Run("matching index", func(t *testing.T) {
		marker, ok := gitstate.ResolveFamilyDirsFromMarker(tree)
		if !ok {
			t.Skip("checkout metadata cannot establish the linked index on this host")
		}
		t.Setenv("GIT_INDEX_FILE", filepath.Join(marker.GitDir, "index"))
		res := detect(t)
		require.False(t, res.IsError, toolResultText(res))
		require.Equal(t, []any{"linked_only.go"}, lifecycleResultPayload(t, res)["changed_files"])
	})

	res := detect(t)
	require.False(t, res.IsError, toolResultText(res))
	require.Equal(t, []any{"linked_only.go"}, lifecycleResultPayload(t, res)["changed_files"])
}
