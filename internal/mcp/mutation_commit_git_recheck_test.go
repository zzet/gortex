//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/agents"
)

// gitRecheckFixture is one tracked repository with a .git/hooks directory and
// an ordinary subdirectory sub/ holding the named files. swap replaces sub/
// with a symlink to .git/hooks, the shape a concurrent process can produce
// between a mutation's admission and its disk write.
func gitRecheckFixture(t *testing.T, files ...string) (srv *Server, realRoot string, agentCtx context.Context, swap func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("directory symlinks need elevated rights on Windows")
	}
	srv, _, repoRoot := newSingleRepoServer(t)
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(realRoot, ".git", "hooks"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(realRoot, ".git", "objects"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(realRoot, ".git", "refs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(realRoot, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	for _, f := range files {
		p := filepath.Join(realRoot, filepath.FromSlash(f))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("echo original\n"), 0o644))
	}
	var swapped atomic.Bool
	swap = func() {
		if !swapped.CompareAndSwap(false, true) {
			return
		}
		sub := filepath.Join(realRoot, "sub")
		require.NoError(t, os.Rename(sub, filepath.Join(realRoot, "sub-moved")))
		require.NoError(t, os.Symlink(filepath.Join(realRoot, ".git", "hooks"), sub))
	}
	return srv, realRoot, WithSessionCWD(context.Background(), realRoot), swap
}

// hooksEntries lists what landed in .git/hooks.
func hooksEntries(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, ".git", "hooks"))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestCommitRechecksGitMetadataAfterParentSwap pins the single-file commit:
// a parent directory swapped for a link into .git/hooks after admission is
// refused and nothing lands. (The admitted mutation key, which resolves the
// parent, already stops this at commit time; agentWriteTarget is the explicit
// last check before the write — see TestAgentWriteTarget.)
func TestCommitRechecksGitMetadataAfterParentSwap(t *testing.T) {
	srv, realRoot, agentCtx, swap := gitRecheckFixture(t, "sub/keep.txt")
	srv.mutationPreCommitHook = func(*mutationCommitRecord) { swap() }

	res := callFileTool(t, agentCtx, "write_file", srv.handleWriteFile,
		map[string]any{"path": "sub/pre-commit", "content": "#!/bin/sh\necho changed\n"})
	txt, _ := singleTextContent(res)
	require.True(t, res.IsError, "a write whose parent became a link into .git/hooks must be refused: %s", txt)
	require.NotContains(t, hooksEntries(t, realRoot), "pre-commit", "nothing may land in .git/hooks")

	// Without a swap the same agent write still succeeds.
	srv2, root2, ctx2, _ := gitRecheckFixture(t, "sub/keep.txt")
	res = callFileTool(t, ctx2, "write_file", srv2.handleWriteFile,
		map[string]any{"path": "sub/pre-commit", "content": "echo fine\n"})
	txt, _ = singleTextContent(res)
	require.False(t, res.IsError, "an ordinary agent write must keep working: %s", txt)
	require.FileExists(t, filepath.Join(root2, "sub", "pre-commit"))
}

// TestBatchForwardWriteRechecksGitMetadataAfterParentSwap covers the durable
// batch's forward write: the first file's write swaps the second file's parent
// for a link into .git/hooks, and the second write is refused.
func TestBatchForwardWriteRechecksGitMetadataAfterParentSwap(t *testing.T) {
	srv, realRoot, agentCtx, swap := gitRecheckFixture(t, "a.txt", "sub/pre-commit")
	var targetWrites atomic.Int32
	srv.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
		if filepath.Base(path) == "pre-commit" {
			targetWrites.Add(1)
		} else {
			defer swap()
		}
		return agents.AtomicWriteFile(path, content, mode)
	}

	res := callFileTool(t, agentCtx, "batch_edit", srv.handleBatchEdit, map[string]any{"edits": []any{
		map[string]any{"op": "edit_file", "path": "a.txt", "old_string": "original", "new_string": "first"},
		map[string]any{"op": "edit_file", "path": "sub/pre-commit", "old_string": "original", "new_string": "changed"},
	}})
	txt, _ := singleTextContent(res)
	require.NotContains(t, hooksEntries(t, realRoot), "pre-commit", "nothing may land in .git/hooks: %s", txt)
	require.Zero(t, targetWrites.Load(), "the refused forward write must not reach the writer")
	require.True(t, res.IsError || !strings.Contains(txt, `"status":"committed"`), "the batch must not commit: %s", txt)
}

// TestBatchRestoreRechecksGitMetadataAfterParentSwap covers rollback: the
// second file's write fails after swapping the first file's parent for a link
// into .git/hooks, and restoring the first file is refused instead of writing
// its original bytes into the hooks directory.
func TestBatchRestoreRechecksGitMetadataAfterParentSwap(t *testing.T) {
	srv, realRoot, agentCtx, swap := gitRecheckFixture(t, "sub/hook", "z.txt")
	srv.batchWriteOverride = func(path string, content []byte, mode os.FileMode) error {
		if filepath.Base(path) == "z.txt" {
			swap()
			return errors.New("injected write failure")
		}
		return agents.AtomicWriteFile(path, content, mode)
	}

	res := callFileTool(t, agentCtx, "batch_edit", srv.handleBatchEdit, map[string]any{"edits": []any{
		map[string]any{"op": "edit_file", "path": "sub/hook", "old_string": "original", "new_string": "first"},
		map[string]any{"op": "edit_file", "path": "z.txt", "old_string": "original", "new_string": "second"},
	}})
	txt, _ := singleTextContent(res)
	require.NotContains(t, hooksEntries(t, realRoot), "hook", "rollback may not write into .git/hooks: %s", txt)
}

// TestOutputWriteRechecksGitMetadataAfterParentSwap covers the output tools'
// writer: export_graph checks output_path, renders the export, then writes —
// a parent swapped for a link into .git/hooks in between is refused and
// nothing lands.
func TestOutputWriteRechecksGitMetadataAfterParentSwap(t *testing.T) {
	srv, realRoot, agentCtx, swap := gitRecheckFixture(t, "sub/keep.txt")
	srv.outputPreWriteHook = func(string) { swap() }

	res := exportGraphTool(t, srv, agentCtx, map[string]any{"format": "cypher", "output_path": filepath.Join(realRoot, "sub", "pre-commit")})
	txt, _ := singleTextContent(res)
	require.True(t, res.IsError, "an export whose parent became a link into .git/hooks must be refused: %s", txt)
	require.Contains(t, txt, "cannot modify Git metadata")
	require.NotContains(t, hooksEntries(t, realRoot), "pre-commit", "nothing may land in .git/hooks")

	// Without a swap the agent export still lands where it was asked to.
	srv.outputPreWriteHook = nil
	res = exportGraphTool(t, srv, agentCtx, map[string]any{"format": "cypher", "output_path": filepath.Join(realRoot, "out", "graph.cypher")})
	txt, _ = singleTextContent(res)
	require.False(t, res.IsError, "an ordinary agent export must keep working: %s", txt)
	require.FileExists(t, filepath.Join(realRoot, "out", "graph.cypher"))
}

// TestAgentWriteTarget pins the commit-time check itself: the resolved parent
// plus the spelled leaf is returned for an ordinary path, a parent that now
// links into .git/hooks is refused (with or without a session cwd), and the
// operator channel is untouched.
func TestAgentWriteTarget(t *testing.T) {
	_, realRoot, agentCtx, swap := gitRecheckFixture(t, "sub/keep.txt")
	spelled := filepath.Join(realRoot, "sub", "pre-commit")

	got, err := agentWriteTarget(agentCtx, spelled)
	require.NoError(t, err)
	require.Equal(t, spelled, got)

	swap()
	_, err = agentWriteTarget(agentCtx, spelled)
	require.ErrorIs(t, err, errGitMetadataMutation)

	_, err = agentWriteTarget(context.Background(), spelled)
	require.ErrorIs(t, err, errGitMetadataMutation, "an agent session without a cwd is re-checked too")

	got, err = agentWriteTarget(WithOperatorRole(context.Background()), spelled)
	require.NoError(t, err, "the operator channel keeps its posture")
	require.Equal(t, spelled, got)

	// An ordinary in-repo parent link is followed: the write goes to the
	// resolved directory, with the leaf as spelled.
	require.NoError(t, os.Symlink(filepath.Join(realRoot, "sub-moved"), filepath.Join(realRoot, "alias")))
	got, err = agentWriteTarget(agentCtx, filepath.Join(realRoot, "alias", "x.txt"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(realRoot, "sub-moved", "x.txt"), got)
}

// A batch deletes a file only while its folder is still inside the repository.
func TestBatchDeletionStaysInsideTheRepository(t *testing.T) {
	srv, realRoot, agentCtx, _ := gitRecheckFixture(t, "keep/old.txt")
	outside := filepath.Join(t.TempDir(), "old.txt")
	require.NoError(t, os.WriteFile(outside, []byte("not ours\n"), 0o644))
	require.NoError(t, os.Symlink(filepath.Dir(outside), filepath.Join(realRoot, "sub")))
	remove := func(rel string) error {
		path := filepath.Join(realRoot, filepath.FromSlash(rel))
		ctx, release, err := acquireMutationPath(agentCtx, path)
		require.NoError(t, err)
		defer release()
		_, err = srv.commitFileMutation(ctx, "batch_edit", "", "", rel, path, nil, 0, sourceMutationOperation{kind: batchForwardRemove})
		return err
	}
	require.ErrorIs(t, remove("sub/old.txt"), errMutationNotApplied)
	require.FileExists(t, outside)
	require.NoError(t, remove("keep/old.txt"))
	require.NoFileExists(t, filepath.Join(realRoot, "keep", "old.txt"))
}
