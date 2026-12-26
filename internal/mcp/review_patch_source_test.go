//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

// Register the root without indexing anything or giving the server a graph.
func patchSourceServer(root string) *Server {
	idx := indexer.New(graph.New(), testRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRootPath(root)
	return &Server{indexer: idx}
}

func patchSourceRequest(args map[string]any) mcp.CallToolRequest {
	var req mcp.CallToolRequest
	req.Params.Name = "review_patch"
	req.Params.Arguments = args
	return req
}

func readPatchSource(t *testing.T, ctx context.Context, srv *Server, args map[string]any, wantScope string) (string, string) {
	t.Helper()
	capture, err := srv.reviewPatchSource(ctx, patchSourceRequest(args))
	require.NoError(t, err)
	require.Equal(t, wantScope, capture.scope)
	require.NotEmpty(t, capture.id)
	return capture.text, capture.id
}

func TestReviewPatchSourceGitScopes(t *testing.T) {
	ctx := t.Context()
	const body = "a\nb\nc\nd\ne\nf\nbase\nh\ni\nj\nk\nl\nm\n"
	dir := initReviewDiffGitRepo(t, map[string]string{"sub/a.md": body, "outside.md": "original\n"})
	root := filepath.Join(dir, "sub")
	srv := patchSourceServer(root)
	empty, _ := readPatchSource(t, ctx, srv, nil, "unstaged")
	require.Empty(t, empty)
	runGitT(t, dir, "config", "diff.noprefix", "true")
	runGitT(t, dir, "config", "color.ui", "always")
	write := func(value string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(root, "a.md"), []byte(strings.Replace(body, "base", value, 1)), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "outside.md"), []byte(value+"\n"), 0o644))
	}
	write("index")
	runGitT(t, dir, "add", ".")
	write("working")
	require.NoError(t, os.WriteFile(filepath.Join(root, "untracked.md"), []byte("not in git\n"), 0o644))

	for _, tc := range []struct{ scope, changed string }{
		{"unstaged", "-index\n+working\n"},
		{"staged", "-base\n+index\n"},
		{"all", "-base\n+working\n"},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			text, _ := readPatchSource(t, ctx, srv, map[string]any{"scope": tc.scope}, tc.scope)
			require.True(t, strings.HasPrefix(text, "diff --git a/a.md b/a.md\n"), text)
			require.Contains(t, text, "--- a/a.md\n+++ b/a.md\n@@ -4,7 +4,7 @@")
			require.True(t, strings.HasSuffix(text, " d\n e\n f\n"+tc.changed+" h\n i\n j\n"), text)
			require.NotContains(t, text, "outside.md")
			require.NotContains(t, text, "untracked.md")
		})
	}
	zero, _ := readPatchSource(t, ctx, srv, map[string]any{"context_lines": float64(0)}, "unstaged")
	require.Contains(t, zero, "@@ -7 +7 @@")
	require.True(t, strings.HasSuffix(zero, "\n-index\n+working\n"), zero)
	wide, _ := readPatchSource(t, ctx, srv, map[string]any{"context_lines": 5}, "unstaged")
	require.Contains(t, wide, "@@ -2,11 +2,11 @@")
	_, before := readPatchSource(t, ctx, srv, nil, "unstaged")
	write("another")
	_, after := readPatchSource(t, ctx, srv, nil, "unstaged")
	require.NotEqual(t, before, after, "same paths and ranges but changed bytes")
}

func TestReviewPatchSourceComparePinsBothCommits(t *testing.T) {
	ctx := t.Context()
	dir := initReviewDiffGitRepo(t, map[string]string{"notes.txt": "common\n"})
	srv := patchSourceServer(dir)
	commit := func(value string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(value+"\n"), 0o644))
		runGitT(t, dir, "commit", "-am", value)
	}
	runGitT(t, dir, "checkout", "-b", "topic")
	commit("feature")
	runGitT(t, dir, "checkout", "main")
	commit("main-only")
	args := map[string]any{"base": "main", "head": "topic"}
	text, id := readPatchSource(t, ctx, srv, args, "compare")
	require.Contains(t, text, "-common\n+feature\n")
	require.NotContains(t, text, "main-only")
	_, replay := readPatchSource(t, ctx, srv, map[string]any{"base_ref": "main", "scope": "compare", "head": "topic", "paths": []string{"nothing"}, "context_lines": 3, "format": "gcx", "max_tokens": 100}, "compare")
	require.Equal(t, id, replay)
	_, wider := readPatchSource(t, ctx, srv, map[string]any{"base": "main", "head": "topic", "context_lines": 5}, "compare")
	require.NotEqual(t, id, wider, "context binds even when a short file renders identically")

	runGitT(t, dir, "commit", "--allow-empty", "-m", "move base")
	same, movedBase := readPatchSource(t, ctx, srv, args, "compare")
	require.Equal(t, text, same)
	require.NotEqual(t, id, movedBase)
	runGitT(t, dir, "checkout", "topic")
	runGitT(t, dir, "commit", "--allow-empty", "-m", "move head")
	same, movedHead := readPatchSource(t, ctx, srv, args, "compare")
	require.Equal(t, text, same)
	require.NotEqual(t, movedBase, movedHead)
	for _, implicit := range []map[string]any{{"base": "main"}, {"base_ref": "main"}, {"scope": "compare"}, {"base": "HEAD^^"}} {
		got, _ := readPatchSource(t, ctx, srv, implicit, "compare")
		require.Equal(t, text, got)
	}
}

func TestReviewPatchSourcePasted(t *testing.T) {
	var spawns atomic.Int64
	ctx := gitcmd.WithSpawnCounter(t.Context(), &spawns)
	const diff = "--- a/none\r\n+++ b/none\r\n@@ -1 +1 @@ heading\r\n-old  \r\n+new \t\r\n\\ No newline at end of file"
	args := map[string]any{"diff": diff}
	text, _ := readPatchSource(t, ctx, &Server{}, args, "pasted")
	require.Equal(t, diff, text)
	// A non-existent repository root cannot be opened, but its source
	// identity still applies to an otherwise self-contained pasted patch.
	srv := patchSourceServer(filepath.Join(t.TempDir(), "missing"))
	text, id := readPatchSource(t, ctx, srv, args, "pasted")
	require.Equal(t, diff, text)
	_, other := readPatchSource(t, ctx, srv, map[string]any{"diff": diff + "\n"}, "pasted")
	require.NotEqual(t, id, other)
	view := &requestView{rider: &graphview.ViewRider{Exact: true, CheckoutID: "linked"}, answerIdentity: &worktreeAnswerIdentity{incarnation: "first"}}
	routed := withRequestView(ctx, view)
	_, checkout := readPatchSource(t, routed, srv, args, "pasted")
	require.NotEqual(t, id, checkout)
	view.answerIdentity.dirtyGenerationID++
	_, refreshed := readPatchSource(t, routed, srv, args, "pasted")
	require.Equal(t, checkout, refreshed)
	view.answerIdentity.incarnation = "replacement"
	_, replacement := readPatchSource(t, routed, srv, args, "pasted")
	require.NotEqual(t, checkout, replacement)
	require.Zero(t, spawns.Load())
}

func TestReviewPatchSourceRoutingAndAccess(t *testing.T) {
	ctx := t.Context()
	primary := initReviewDiffGitRepo(t, map[string]string{"notes.txt": "common\n"})
	linked := filepath.Join(t.TempDir(), "linked")
	runGitT(t, primary, "worktree", "add", "--detach", linked, "HEAD")
	srv := patchSourceServer(primary)
	require.NoError(t, os.WriteFile(filepath.Join(primary, "notes.txt"), []byte("primary-only\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(linked, "notes.txt"), []byte("linked-only\n"), 0o644))
	routed := withRequestView(ctx, &requestView{viewRoot: linked, rider: &graphview.ViewRider{Exact: true, CheckoutID: "linked"}})
	text, _ := readPatchSource(t, routed, srv, nil, "unstaged")
	require.Contains(t, text, "+linked-only\n")
	require.NotContains(t, text, "primary-only")
	for _, view := range []*requestView{{files: &refViewFiles{}}, {rider: &graphview.ViewRider{CheckoutID: "missing", FallbackReason: "unavailable"}}} {
		got, err := srv.reviewPatchSource(withRequestView(ctx, view), patchSourceRequest(nil))
		require.Error(t, err)
		require.Empty(t, got.text)
		require.Empty(t, got.id)
	}
	multi, g := setupContractMultiRepoServer(t, "one", "two")
	const diff = "--- a/a\n+++ b/a\n@@ -1 +1 @@\n-x\n+y\n"
	_, first := readPatchSource(t, ctx, multi, map[string]any{"repo": "one", "diff": diff}, "pasted")
	_, second := readPatchSource(t, ctx, multi, map[string]any{"repo": "two", "diff": diff}, "pasted")
	require.NotEqual(t, first, second)
	bound := withRequestView(ctx, &requestView{baseNarrowed: true, reader: newBaseGraphReader(g, "one")})
	for _, repo := range []string{"two", "unknown"} {
		_, err := multi.reviewPatchSource(bound, patchSourceRequest(map[string]any{"repo": repo, "diff": diff}))
		require.ErrorContains(t, err, "not accessible")
	}
}

func TestReviewPatchSourceSelectorErrors(t *testing.T) {
	var spawns atomic.Int64
	ctx := gitcmd.WithSpawnCounter(t.Context(), &spawns)
	srv := patchSourceServer(t.TempDir())
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"diff": nil}, "diff"},
		{map[string]any{"diff": " \r\n"}, "diff"},
		{map[string]any{"diff": false}, "diff"},
		{map[string]any{"scope": "bogus"}, "scope"},
		{map[string]any{"scope": "all", "base": "HEAD"}, "scope"},
		{map[string]any{"scope": "staged", "base_ref": "HEAD"}, "scope"},
		{map[string]any{"scope": "unstaged", "head": "HEAD"}, "head"},
		{map[string]any{"base": "main", "base_ref": "topic"}, "base_ref"},
		{map[string]any{"base": "--output=proof"}, "revision"},
		{map[string]any{"base": "HEAD", "head": "--output=proof"}, "revision"},
		{map[string]any{"scope": "compare", "head": ""}, "head"},
		{map[string]any{"base_ref": 42}, "base_ref"},
		{map[string]any{"context_lines": -1}, "context_lines"},
		{map[string]any{"context_lines": 1.5}, "context_lines"},
		{map[string]any{"context_lines": "0"}, "context_lines"},
		{map[string]any{"repo": "unknown"}, "repo"},
	} {
		_, err := srv.reviewPatchSource(ctx, patchSourceRequest(tc.args))
		require.ErrorContains(t, err, tc.want, "%v", tc.args)
	}
	for _, key := range []string{"base", "head", "base_ref", "scope", "context_lines"} {
		_, err := srv.reviewPatchSource(ctx, patchSourceRequest(map[string]any{"diff": "raw", key: 0}))
		require.ErrorContains(t, err, "cannot be combined")
	}
	require.Zero(t, spawns.Load())
}

func TestReviewPatchSourceGitErrors(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{"notes.txt": "common\n"})
	srv := patchSourceServer(dir)
	for _, field := range []string{"base", "head"} {
		_, err := srv.reviewPatchSource(t.Context(), patchSourceRequest(map[string]any{"scope": "compare", field: "does-not-exist"}))
		require.ErrorContains(t, err, field)
	}
	// Both refs exist but have no merge base: the diff itself must fail.
	runGitT(t, dir, "checkout", "--orphan", "unrelated")
	runGitT(t, dir, "commit", "-m", "other root")
	got, err := srv.reviewPatchSource(t.Context(), patchSourceRequest(map[string]any{"base": "main"}))
	require.ErrorContains(t, err, "git diff failed")
	require.Empty(t, got.text)
	require.Empty(t, got.id)
}

func TestReviewPatchGitUnmergedAndNonUTF8(t *testing.T) {
	dir := initReviewDiffGitRepo(t, map[string]string{"a-conflict.txt": "base\n", "b-latin.txt": "old\n", "c-ok.txt": "original\n"})
	write := func(name, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}
	runGitT(t, dir, "checkout", "-b", "topic")
	write("a-conflict.txt", "theirs\n")
	runGitT(t, dir, "commit", "-am", "topic")
	runGitT(t, dir, "checkout", "main")
	write("a-conflict.txt", "ours\n")
	runGitT(t, dir, "commit", "-am", "main")
	require.Error(t, exec.Command("git", "-C", dir, "merge", "--no-edit", "topic").Run())
	write("b-latin.txt", "caf\xe9\n")
	write("c-ok.txt", "review me\n")
	srv := patchSourceServer(dir)
	t.Cleanup(srv.indexer.Close)
	call := func(args map[string]any) patchPage {
		t.Helper()
		args["format"] = "json"
		res, err := srv.handleReviewPatch(t.Context(), patchSourceRequest(args))
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))
		var page patchPage
		require.NoError(t, json.Unmarshal([]byte(toolText(res)), &page))
		return page
	}
	mixed := call(map[string]any{"scope": "unstaged"})
	require.Equal(t, 2, mixed.Patch.UnavailableFiles)
	require.Len(t, mixed.Patch.Files, 3)
	require.Equal(t, "a-conflict.txt", mixed.Patch.Files[0].File)
	require.Contains(t, mixed.Patch.Files[0].UnavailableReason, "resolve the conflict")
	require.Equal(t, "b-latin.txt", mixed.Patch.Files[1].File)
	require.Contains(t, mixed.Patch.Files[1].UnavailableReason, "UTF-8")
	require.Contains(t, mixed.Patch.Files[2].Hunks[0].Diff, "+review me")
	for _, scope := range []string{"unstaged", "all"} {
		clean := call(map[string]any{"scope": scope, "exclude_paths": []string{"a-*", "b-*"}})
		require.True(t, clean.Patch.Complete)
		require.Len(t, clean.Patch.Files, 1)
		require.Equal(t, "c-ok.txt", clean.Patch.Files[0].File)
		if scope == "unstaged" {
			require.Equal(t, mixed.Patch.Files[2], clean.Patch.Files[0])
		}
	}
}
