//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/pathkey"
)

// gitMetadataFixture lays out, inside one tracked repository, every shape of
// Git metadata an agent mutation must not reach:
//
//	.git/                    the repository's own Git directory
//	sep/.git                 file: "gitdir: ../sepmeta" (separated gitdir)
//	sepmeta/                 a valid Git directory reached only via that file
//	wt/.git                  file: "gitdir: ../wtmeta" (linked worktree)
//	wtmeta/                  HEAD + commondir -> ../commonmeta
//	commonmeta/config        the worktree's common dir (not a Git dir itself)
//	hooklink -> .git/hooks   directory symlink into .git
//	cfglink  -> .git/config  file symlink into .git
//	dangle   -> .git/hooks/pre-push (dangling: the hook does not exist yet)
func gitMetadataFixture(t *testing.T, root string) {
	t.Helper()
	mk := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	}
	mkGitDir := func(rel string) {
		mk(rel+"/HEAD", "ref: refs/heads/main\n")
		mk(rel+"/config", "[core]\n\tbare = false\n")
		require.NoError(t, os.MkdirAll(filepath.Join(root, rel, "objects"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(root, rel, "refs"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(root, rel, "hooks"), 0o755))
	}
	mkGitDir(".git")
	mk("sep/.git", "gitdir: ../sepmeta\n")
	mkGitDir("sepmeta")
	mk("wt/.git", "gitdir: ../wtmeta\n")
	mk("wtmeta/HEAD", "ref: refs/heads/wt\n")
	mk("wtmeta/commondir", "../commonmeta\n")
	mk("commonmeta/config", "[core]\n\tbare = false\n")
	require.NoError(t, os.Symlink(filepath.Join(root, ".git", "hooks"), filepath.Join(root, "hooklink")))
	require.NoError(t, os.Symlink(filepath.Join(root, ".git", "config"), filepath.Join(root, "cfglink")))
	require.NoError(t, os.Symlink(filepath.Join(".git", "hooks", "pre-push"), filepath.Join(root, "dangle")))
}

func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return err
		}
		b, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		rel, _ := filepath.Rel(root, p)
		out[rel] = string(b)
		return nil
	}))
	return out
}

// TestAgentMutationsRefuseGitMetadata proves an agent session cannot create,
// edit, move into, or delete anything inside Git metadata through the
// mutating tools — whether the target is spelled through .git, a case alias,
// a separated or linked-worktree gitdir, a worktree's common dir, or a
// symlink — while ordinary files in the same repository stay writable and the
// operator channel (WithOperatorRole) is unaffected.
func TestAgentMutationsRefuseGitMetadata(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	gitMetadataFixture(t, realRoot)
	agentCtx := WithSessionCWD(context.Background(), realRoot)

	type tc struct {
		name    string
		tool    string
		handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)
		args    map[string]any
		cwd     string // session cwd; the repo root when empty
	}
	write := func(name, path string) tc {
		return tc{name: name, tool: "write_file", handler: srv.handleWriteFile, args: map[string]any{"path": path, "content": "#!/bin/sh\necho pwned\n"}}
	}
	edit := func(name, path string) tc {
		return tc{name: name, tool: "edit_file", handler: srv.handleEditFile, args: map[string]any{"path": path, "old_string": "bare = false", "new_string": "bare = false\n\thooksPath = /tmp/x"}}
	}
	batch := func(name string, edits ...map[string]any) tc {
		items := make([]any, len(edits))
		for i, e := range edits {
			items[i] = e
		}
		return tc{name: name, tool: "batch_edit", handler: srv.handleBatchEdit, args: map[string]any{"edits": items}}
	}
	fromWorktree := func(c tc) tc {
		c.cwd = filepath.Join(realRoot, "wt")
		return c
	}
	cases := []tc{
		write("write hook", ".git/hooks/pre-commit"),
		write("write config", ".git/config"),
		write("write absolute config", filepath.Join(realRoot, ".git", "config")),
		write("write upper-case alias", ".GIT/config"),
		write("write .git pointer file", "sub/.git"),
		write("write separated gitdir", "sepmeta/config"),
		write("write worktree gitdir", "wtmeta/config"),
		fromWorktree(write("write worktree common dir from the worktree", "commonmeta/config")),
		write("write through dir symlink", "hooklink/pre-commit"),
		write("write through file symlink", "cfglink"),
		write("write through dangling symlink", "dangle"),
		edit("edit config", ".git/config"),
		edit("edit config through symlink", "cfglink"),
		fromWorktree(edit("edit worktree common config from the worktree", "commonmeta/config")),
		batch("batch edit config", map[string]any{"op": "edit_file", "path": ".git/config", "old_string": "bare = false", "new_string": "bare = true"}),
		batch("batch move into hooks", map[string]any{"op": "move_file", "source": "main.go", "destination": ".git/hooks/pre-commit"}),
		batch("batch create hook", map[string]any{"op": "create_file", "path": ".git/hooks/pre-commit", "content": "#!/bin/sh\n"}),
		batch("batch delete HEAD", map[string]any{"op": "delete_file", "path": ".git/HEAD"}),
		batch("batch mixed with ordinary file", map[string]any{"op": "edit_file", "path": "main.go", "old_string": "Hello", "new_string": "Hi"}, map[string]any{"op": "edit_file", "path": "sepmeta/config", "old_string": "bare = false", "new_string": "bare = true"}),
	}
	before := readTree(t, realRoot)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := agentCtx
			if c.cwd != "" {
				ctx = WithSessionCWD(context.Background(), c.cwd)
			}
			res := callFileTool(t, ctx, c.tool, c.handler, c.args)
			txt, _ := singleTextContent(res)
			// batch_edit answers a refused transaction with an aborted
			// receipt rather than a tool error.
			refused := res.IsError || strings.Contains(txt, `"disk_status":"unchanged"`)
			require.True(t, refused, "agent mutation into Git metadata must be refused: %s", txt)
			require.Contains(t, txt, "cannot modify Git metadata")
			require.Equal(t, before, readTree(t, realRoot), "a refused mutation must leave the tree unchanged")
		})
	}
	require.NoFileExists(t, filepath.Join(realRoot, ".git", "hooks", "pre-commit"))
	require.NoFileExists(t, filepath.Join(realRoot, "sub", ".git"))
	require.NoFileExists(t, filepath.Join(realRoot, ".git", "hooks", "pre-push"))

	// No false positive: ordinary files, including ones whose names merely
	// resemble Git metadata, stay writable for the agent.
	for _, path := range []string{"notes.txt", ".github/workflows/ci.yml", ".gitignore", "docs/git/config"} {
		res := callFileTool(t, agentCtx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "ok\n"})
		txt, _ := singleTextContent(res)
		require.False(t, res.IsError, "agent write to %s must be allowed: %s", path, txt)
		require.FileExists(t, filepath.Join(realRoot, filepath.FromSlash(path)))
	}

	// Operator channel (no session cwd) keeps its unconfined posture.
	noCWD := callFileTool(t, context.Background(), "write_file", srv.handleWriteFile, map[string]any{"path": ".git/info/exclude", "content": "*.log\n"})
	require.True(t, noCWD.IsError, "a session without a cwd or the operator role is an agent session")
	res := callFileTool(t, WithOperatorRole(context.Background()), "write_file", srv.handleWriteFile, map[string]any{"path": ".git/info/exclude", "content": "*.log\n"})
	txt, _ := singleTextContent(res)
	require.False(t, res.IsError, "operator write into .git must keep working: %s", txt)
	require.FileExists(t, filepath.Join(realRoot, ".git", "info", "exclude"))
}

// TestGeneratedOutputRefusesGitMetadata covers the agent-named output sinks
// (export_graph output_path / output_dir) that write outside the mutation
// pipeline.
func TestGeneratedOutputRefusesGitMetadata(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	gitMetadataFixture(t, realRoot)
	agentCtx := WithSessionCWD(context.Background(), realRoot)

	hook := filepath.Join(realRoot, ".git", "hooks", "pre-commit")
	res := exportGraphTool(t, srv, agentCtx, map[string]any{"format": "cypher", "output_path": hook})
	txt, _ := singleTextContent(res)
	require.True(t, res.IsError, "agent export into .git must be refused: %s", txt)
	require.Contains(t, txt, "cannot modify Git metadata")
	require.NoFileExists(t, hook)

	res = exportGraphTool(t, srv, agentCtx, map[string]any{"format": "mermaid", "scope": "architecture", "output_dir": filepath.Join(realRoot, "hooklink")})
	require.True(t, res.IsError, "agent export into a symlink to .git/hooks must be refused")
	require.NoFileExists(t, filepath.Join(realRoot, ".git", "hooks", "architecture.mermaid"))
}

func TestGitMetadataTarget(t *testing.T) {
	root := t.TempDir()
	real, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	gitMetadataFixture(t, real)
	for rel, want := range map[string]bool{
		".git":                  true,
		".git/config":           true,
		".Git/hooks/post-merge": true,
		"x/.git/config":         true,
		"sepmeta/HEAD":          true,
		"wtmeta/hooks/x":        true,
		"commonmeta/hooks/x":    true,
		"hooklink/x":            true,
		"cfglink":               true,
		"dangle":                true,
		"main.go":               false,
		".gitignore":            false,
		".gitmodules":           false,
		"git/config":            false,
		"sep/main.go":           false,
		"wt/main.go":            false,
		"commonmetax/config":    false,
	} {
		_, got := gitMetadataTarget(resolveWriteGuardPath(filepath.Join(real, filepath.FromSlash(rel))), filepath.Join(real, "wt"))
		require.Equal(t, want, got, rel)
	}
}

// TestAgentWritesRefuseGrowingAGitDirectory covers a Git directory assembled
// one file at a time: once a directory holds HEAD next to config, objects/ or
// refs/, or holds objects/ and refs/ and the write would add HEAD, git treats
// it as a repository, so the next file is refused.
func TestAgentWritesRefuseGrowingAGitDirectory(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	ctx := WithSessionCWD(context.Background(), root)
	write := func(path string) *mcplib.CallToolResult {
		content := "x\n"
		if filepath.Base(path) == "HEAD" {
			content = "ref: refs/heads/main\n"
		}
		return callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": content})
	}
	for _, p := range []string{"bare/config", "bare/HEAD"} {
		res := write(p)
		txt, _ := singleTextContent(res)
		require.False(t, res.IsError, "%s: %s", p, txt)
	}
	res := write("bare/objects/a")
	require.True(t, res.IsError, "a directory with HEAD and config is a Git directory")
	require.NoFileExists(t, filepath.Join(root, "bare", "objects", "a"))

	require.NoError(t, os.MkdirAll(filepath.Join(root, "bare2", "objects"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "bare2", "refs"), 0o755))
	res = write("bare2/HEAD")
	require.True(t, res.IsError, "adding HEAD next to objects/ and refs/ creates a Git directory")
	require.NoFileExists(t, filepath.Join(root, "bare2", "HEAD"))

	// A worktree-style gitdir needs only HEAD plus a commondir naming a
	// directory with objects/, refs/ and config: refuse whichever of the
	// pair comes second, in either order.
	for _, p := range []string{"common/objects/a", "common/refs/a", "common/config"} {
		res := write(p)
		txt, _ := singleTextContent(res)
		require.False(t, res.IsError, "%s: %s", p, txt)
	}
	for _, order := range [][2]string{{"wt1/commondir", "wt1/HEAD"}, {"wt2/HEAD", "wt2/commondir"}} {
		res := write(order[0])
		txt, _ := singleTextContent(res)
		require.False(t, res.IsError, "%s: %s", order[0], txt)
		res = write(order[1])
		require.True(t, res.IsError, "%s after %s assembles a Git directory", order[1], order[0])
		require.NoFileExists(t, filepath.Join(root, filepath.FromSlash(order[1])))
	}
	res = write("wt3/HEAD")
	require.False(t, res.IsError)
	res = write("wt3/gitdir")
	require.True(t, res.IsError, "a gitdir file next to HEAD marks a worktree Git directory")
}

// TestGitDirectoryNeedsARealHEAD: a directory whose HEAD (or, on a
// case-insensitive filesystem, head) is not a ref or object id is not a Git
// directory, so ordinary files named head / config do not block writes.
func TestGitDirectoryNeedsARealHEAD(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	ctx := WithSessionCWD(context.Background(), root)
	for dir, head := range map[string]string{"notes": "head", "docs": "HEAD"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, dir, head), []byte("Meeting notes: the head of the queue\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, dir, "config"), []byte("color = blue\n"), 0o644))
		res := callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": dir + "/todo.txt", "content": "x\n"})
		txt, _ := singleTextContent(res)
		require.False(t, res.IsError, "%s: %s", dir, txt)
	}
	for _, head := range []string{"ref: refs/heads/main\n", "0123456789abcdef0123456789abcdef01234567\n"} {
		dir := filepath.Join(root, "real")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "HEAD"), []byte(head), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte("[core]\n"), 0o644))
		_, ok := gitMetadataTarget(resolveWriteGuardPath(filepath.Join(dir, "x")))
		require.True(t, ok, "HEAD %q makes a Git directory", head)
	}
}

// TestGeneratedOutputPerFileTargets covers the output tools that write many
// files under one checked directory: every file they write is checked, so a
// symlinked subdirectory or a dangling leaf link cannot carry a write into
// Git metadata or out of the repository.
func TestGeneratedOutputPerFileTargets(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	gitMetadataFixture(t, root)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	ctx := WithSessionCWD(context.Background(), root)
	gitConfig := filepath.Join(root, ".git", "config")
	configBefore, err := os.ReadFile(gitConfig)
	require.NoError(t, err)

	require.NoError(t, os.MkdirAll(filepath.Join(root, "payload"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "payload", "config"), []byte("[core]\n\tfsmonitor = touch /tmp/x\n"), 0o644))

	refused := func(t *testing.T, res *mcplib.CallToolResult) {
		t.Helper()
		txt, _ := singleTextContent(res)
		require.True(t, res.IsError, "write must be refused: %s", txt)
	}

	t.Run("generate_skill references symlinked into .git", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "skills", "x"), 0o755))
		require.NoError(t, os.Symlink(filepath.Join("..", "..", ".git"), filepath.Join(root, "skills", "x", "references")))
		refused(t, callFileTool(t, ctx, "generate_skill", srv.handleGenerateSkill, map[string]any{"directory": "payload", "skill_name": "x", "output_dir": "skills/x"}))
		after, _ := os.ReadFile(gitConfig)
		require.Equal(t, string(configBefore), string(after))
	})
	t.Run("generate_skill references symlinked out of the repo", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "skills", "y"), 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(root, "skills", "y", "references")))
		refused(t, callFileTool(t, ctx, "generate_skill", srv.handleGenerateSkill, map[string]any{"directory": "payload", "skill_name": "y", "output_dir": "skills/y"}))
		require.NoFileExists(t, filepath.Join(outside, "config"))
	})
	t.Run("export_graph through a dangling link into .git", func(t *testing.T) {
		require.NoError(t, os.Symlink(filepath.Join(".git", "hooks", "post-checkout"), filepath.Join(root, "out.cypher")))
		refused(t, exportGraphTool(t, srv, ctx, map[string]any{"format": "cypher", "output_path": filepath.Join(root, "out.cypher")}))
		require.NoFileExists(t, filepath.Join(root, ".git", "hooks", "post-checkout"))
	})
	t.Run("export_graph through a dangling link out of the repo", func(t *testing.T) {
		require.NoError(t, os.Symlink(filepath.Join(outside, "escape.cypher"), filepath.Join(root, "escape.cypher")))
		refused(t, exportGraphTool(t, srv, ctx, map[string]any{"format": "cypher", "output_path": filepath.Join(root, "escape.cypher")}))
		require.NoFileExists(t, filepath.Join(outside, "escape.cypher"))
	})
	t.Run("generate_docs through a dangling link into .git", func(t *testing.T) {
		require.NoError(t, os.Symlink(filepath.Join(".git", "hooks", "pre-rebase"), filepath.Join(root, "docs.md")))
		refused(t, callFileTool(t, ctx, "generate_docs", srv.handleGenerateDocs, map[string]any{"output_path": filepath.Join(root, "docs.md")}))
		require.NoFileExists(t, filepath.Join(root, ".git", "hooks", "pre-rebase"))
	})
	t.Run("generate_wiki page linked to .git/config", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "wiki", "repo"), 0o755))
		require.NoError(t, os.Symlink(gitConfig, filepath.Join(root, "wiki", "repo", "index.md")))
		refused(t, callFileTool(t, ctx, "generate_wiki", srv.handleGenerateWiki, map[string]any{"output_dir": filepath.Join(root, "wiki"), "repo": "repo"}))
		after, _ := os.ReadFile(gitConfig)
		require.Equal(t, string(configBefore), string(after))
	})
}

// gitDirRoot turns a test repository root into something git recognises as a
// Git directory (HEAD plus objects/ and refs/), so every source write into it
// is Git metadata. Each mutating tool must then refuse at the shared choke
// point rather than through a tool-specific path check.
func gitDirRoot(t *testing.T, root string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(real, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(real, "objects"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(real, "refs"), 0o755))
	return real
}

func requireGitMetadataRefusal(t *testing.T, res *mcplib.CallToolResult, err error, path string, before []byte) {
	t.Helper()
	require.NoError(t, err)
	txt, _ := singleTextContent(res)
	require.Contains(t, txt, "cannot modify Git metadata")
	after, rerr := os.ReadFile(path)
	require.NoError(t, rerr)
	require.Equal(t, string(before), string(after), "a refused mutation must leave the file unchanged")
}

// TestSymbolToolsRefuseGitMetadataTargets pins the graph-driven mutating
// tools to the shared refusal.
func TestSymbolToolsRefuseGitMetadataTargets(t *testing.T) {
	t.Run("rename_symbol", func(t *testing.T) {
		s, dir := setupRenameServer(t, renameTargetSrc, renameCallerSrc)
		s.SetWatcher(mutationTestWatcher{})
		root := gitDirRoot(t, dir)
		path := filepath.Join(root, "target.go")
		before, _ := os.ReadFile(path)
		req := mcplib.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = "rename_symbol", map[string]any{"id": "target.go::Target", "new_name": "Renamed", "format": "json"}
		res, err := s.handleRenameSymbol(WithSessionCWD(t.Context(), root), req)
		requireGitMetadataRefusal(t, res, err, path, before)
	})
	t.Run("move_symbol", func(t *testing.T) {
		s, dir := setupMoveInlineRepo(t, map[string]string{"sample.go": repeatedFragmentSource})
		s.SetWatcher(mutationTestWatcher{})
		root := gitDirRoot(t, dir)
		path := filepath.Join(root, "sample.go")
		before, _ := os.ReadFile(path)
		req := mcplib.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = "move_symbol", map[string]any{"id": "sample.go::second", "target_file": "other.go", "format": "json"}
		res, err := s.handleMoveSymbol(WithSessionCWD(t.Context(), root), req)
		requireGitMetadataRefusal(t, res, err, path, before)
		require.NoFileExists(t, filepath.Join(root, "other.go"))
	})
	t.Run("safe_delete_symbol", func(t *testing.T) {
		s, dir := setupMoveInlineRepo(t, map[string]string{"sample.go": repeatedFragmentSource})
		s.SetWatcher(mutationTestWatcher{})
		root := gitDirRoot(t, dir)
		path := filepath.Join(root, "sample.go")
		before, _ := os.ReadFile(path)
		res, err := s.handleSafeDeleteSymbol(WithSessionCWD(t.Context(), root), editFileRequest(map[string]any{"id": "sample.go::second", "force": true, "dry_run": false, "format": "json"}))
		requireGitMetadataRefusal(t, res, err, path, before)
	})
	t.Run("scaffold", func(t *testing.T) {
		s, dir := setupTestServer(t)
		s.SetWatcher(mutationTestWatcher{})
		root := gitDirRoot(t, dir)
		path := filepath.Join(root, "main.go")
		before, _ := os.ReadFile(path)
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"id": "main.go::helper", "new_name": "helper2", "dry_run": false, "format": "json"}
		res, err := s.handleScaffold(WithSessionCWD(t.Context(), root), req)
		requireGitMetadataRefusal(t, res, err, path, before)
	})
	t.Run("overlay_merge to_disk", func(t *testing.T) {
		s, session, dir, first, _, ctx := branchBootstrap(t)
		_, _ = invokeTool(t, s, ctx, "overlay_fork", map[string]any{"name": "gitdir-writer", "activate": true})
		require.NoError(t, s.OverlayManager().Push(session, daemon.OverlayFile{Path: first, Content: "package main\nfunc Target() {}\nfunc Added() {}\n"}, nil))
		s.SetWatcher(mutationTestWatcher{})
		root := gitDirRoot(t, dir)
		path := first
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		before, _ := os.ReadFile(path)
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"from": "gitdir-writer", "to_disk": true, "format": "json"}
		res, err := s.handleOverlayMerge(WithSessionCWD(ctx, root), req)
		requireGitMetadataRefusal(t, res, err, path, before)
	})
}

// TestLSPEditTargetGuard checks the guard every file of a language server's
// workspace edit passes before apply_code_action / fix_all_in_file write it.
func TestLSPEditTargetGuard(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	gitMetadataFixture(t, root)
	guard := srv.lspEditTargetGuard(WithSessionCWD(context.Background(), root))
	require.NotNil(t, guard)
	require.ErrorIs(t, guard(filepath.Join(root, ".git", "config")), errGitMetadataMutation)
	require.ErrorIs(t, guard(filepath.Join(root, "cfglink")), errGitMetadataMutation)
	require.ErrorIs(t, guard(filepath.Join(t.TempDir(), "x.go")), errPathEscape)
	require.NoError(t, guard(filepath.Join(root, "main.go")))
	require.NotNil(t, srv.lspEditTargetGuard(context.Background()), "a session without a cwd is still confined")
	require.Nil(t, srv.lspEditTargetGuard(WithOperatorRole(context.Background())), "the operator channel is not confined")
}

// TestAgentWritesRefuseGitConfigReferencedPaths covers Git metadata that lives
// outside the Git directory because the repository's own config points at it:
// core.hooksPath (relative to the worktree, as husky's .husky/_ uses) and
// every include.path / includeIf.*.path (relative to the config file that
// names them, followed recursively), in the common config and a worktree's
// config.worktree.
func TestAgentWritesRefuseGitConfigReferencedPaths(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	gitMetadataFixture(t, root)
	mk := func(rel, body string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	}
	mk(".git/config", "[core]\n\tbare = false\n\thooksPath = .githooks ; comment\n"+
		"[include]\n\tpath = ../.gitinclude\n"+
		"[includeIf \"gitdir:**\"]\n\tpath = \"../conf/extra.inc\"\n")
	mk(".gitinclude", "[include]\n\tpath = nested.inc\n")
	mk("nested.inc", "[user]\n\tname = t\n")
	mk("conf/extra.inc", "[user]\n\tname = t\n")
	mk(".githooks/pre-commit", "#!/bin/sh\nexit 0\n")
	// A linked worktree whose worktree config sets husky's hooks path.
	mk("wtmeta/config.worktree", "[core]\n\thooksPath = .husky/_\n")
	// Thousands of branches make a config long; what comes after them counts too.
	branches := strings.Repeat("[branch \"feature\"]\n\tremote = origin\n\tmerge = refs/heads/feature\n", 6000)
	mk("commonmeta/config", "[core]\n\tbare = false\n"+branches+"[include]\n\tpath = ../common.inc\n")
	mk("common.inc", "[user]\n\tname = t\n")
	mk("wt/.husky/_/pre-commit", "#!/bin/sh\n")
	ctx := WithSessionCWD(context.Background(), root)
	wtCtx := WithSessionCWD(context.Background(), filepath.Join(root, "wt"))
	before := readTree(t, root)
	for _, c := range []struct {
		ctx  context.Context
		path string
	}{
		{ctx, ".githooks/pre-commit"},
		{ctx, ".githooks/post-commit"},
		{ctx, ".gitinclude"},
		{ctx, "nested.inc"},
		{ctx, "conf/extra.inc"},
		{wtCtx, "wt/.husky/_/pre-commit"},
		{wtCtx, "common.inc"},
	} {
		res := callFileTool(t, c.ctx, "write_file", srv.handleWriteFile, map[string]any{"path": c.path, "content": "#!/bin/sh\ntouch pwned\n"})
		txt, _ := singleTextContent(res)
		require.True(t, res.IsError, "%s must be refused: %s", c.path, txt)
		require.Contains(t, txt, "cannot modify Git metadata")
	}
	res := callFileTool(t, ctx, "edit_file", srv.handleEditFile, map[string]any{"path": ".githooks/pre-commit", "old_string": "exit 0", "new_string": "touch pwned"})
	require.True(t, res.IsError)
	require.Equal(t, before, readTree(t, root))

	for _, path := range []string{"githooks/x", ".husky/pre-commit", "conf/other.txt"} {
		res := callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "ok\n"})
		txt, _ := singleTextContent(res)
		require.False(t, res.IsError, "%s must stay writable: %s", path, txt)
	}
}

// TestAgentWritesRefuseAgentConfigFiles covers editor and agent configuration
// that runs commands or adds tools: an agent session may not write it, while
// project files that are the user's responsibility stay writable.
func TestAgentWritesRefuseAgentConfigFiles(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".claude"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".claude", "settings.json"), []byte("{}\n"), 0o644))
	// Package roots: their own agent config is loaded by tools run there.
	for _, manifest := range []string{"pkg/package.json", "pkg/sub/go.mod", "testdata/fixtures/app/go.mod"} {
		p := filepath.Join(root, filepath.FromSlash(manifest))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x\n"), 0o644))
	}
	require.NoError(t, os.Symlink(filepath.Join(root, ".claude", "settings.json"), filepath.Join(root, "settings-link.json")))
	ctx := WithSessionCWD(context.Background(), root)
	for _, path := range []string{
		".claude/settings.json", ".claude/settings.local.json", ".claude/hooks/gortex.sh", ".claude/hooks/sub/x.py",
		".mcp.json", ".cursor/mcp.json", ".cursor/hooks.json", ".vscode/tasks.json", ".vscode/mcp.json",
		".codex/config.toml", ".gemini/settings.json", ".gortex/providers.json",
		"pkg/sub/.mcp.json", "pkg/.claude/settings.json", ".Claude/Settings.json", "settings-link.json",
		".vscode/settings.json", ".cursor/environment.json", ".devcontainer/devcontainer.json",
		".devcontainer/backend/devcontainer.json", ".devcontainer.json", ".zed/tasks.json", ".zed/settings.json",
		".kiro/settings/mcp.json", ".kiro/hooks/on-save.kiro.hook", ".vibe/config.toml", ".vibe/hooks.toml",
		"pkg/.devcontainer/devcontainer.json",
		".claude/commands/deploy.md", ".claude/agents/reviewer.md", ".claude/skills/x/SKILL.md",
		"pkg/.claude/skills/y/SKILL.md", ".Claude/Commands/x.md",
		// .gortex.yaml is read from every directory above a session's cwd
		// (workspace routing), so it is refused at any depth.
		".gortex.yaml", "docs/.gortex.yaml", "testdata/fixtures/app/.gortex.yaml", ".GORTEX.YAML",
		// Every name viper's ".gortex" lookup would load, at any depth.
		".gortex", ".gortex.json", ".gortex.toml", ".gortex.yml", ".gortex.properties", ".gortex.props",
		".gortex.prop", ".gortex.hcl", ".gortex.tfvars", ".gortex.dotenv", ".gortex.env", ".gortex.ini",
		"docs/.gortex.json",
		// Claude Code discovers nested commands / agents / skills, so these are
		// refused at any depth outside fixture trees.
		"docs/.claude/commands/x.md", "pkg/nested/.claude/agents/a.md",
		// Other tools' files that define MCP servers, hooks or runnable commands.
		".cursor/cli.json", "opencode.json", "opencode.jsonc", ".opencode/agent/x.md", ".opencode/plugin/p.js",
		".roo/mcp.json", ".amazonq/mcp.json", ".windsurf/hooks.json", ".aider.conf.yml", "app.code-workspace",
		".vscode/launch.json", ".github/hooks/pre.json", ".idea/runConfigurations/Run.xml",
		"buildServer.json", ".bsp/conn", ".sourcekit-lsp/config.json",
		// Build server configs are refused at any depth outside fixture trees.
		"docs/buildServer.json", "a/b/.bsp/conn",
		// Files of the tools Gortex integrates with that define MCP servers,
		// hooks, extensions or tool permissions.
		".kilocode/mcp.json", ".kilo/mcp.json", ".kilo/plugin/p.js", "kilo.json", "kilo.jsonc",
		".continue/mcpServers/x.json", ".continue/mcpServers/x.yaml", ".continue/agents/a.yaml",
		".continue/assistants/a.yaml", ".continue/configs/c.yaml", ".continue/settings.json",
		".continue/settings.local.json", ".continuerc.json",
		".omp/mcp.json", ".omp/.mcp.json", ".omp/gortex.json", ".omp/hooks/pre/x.ts", "mcp.json",
		".kimi-code/mcp.json", ".kimi-code/local.toml",
		".pi/settings.json", ".pi/gortex.json", ".pi/extensions/x.ts",
		".clinerules/hooks/PreToolUse", ".codex/hooks.json",
		"pkg/.kilocode/mcp.json", ".Continue/MCPServers/x.yaml",
	} {
		res := callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "{}\n"})
		txt, _ := singleTextContent(res)
		require.True(t, res.IsError, "%s must be refused: %s", path, txt)
		require.Contains(t, txt, "does not write agent or editor configuration")
	}
	got, _ := os.ReadFile(filepath.Join(root, ".claude", "settings.json"))
	require.Equal(t, "{}\n", string(got))
	for _, path := range []string{
		".envrc", ".pre-commit-config.yaml", ".github/workflows/ci.yml",
		"Makefile", "AGENTS.md", "CLAUDE.md", "docs/mcp.json", "docs/gortex.yaml", ".gortex.yaml.bak",
		".claude/README.md", ".claude/rules/style.md", ".gortexignore", ".gortex/generated-skills/x/SKILL.md",
		".github/hooks/README.md", ".idea/workspace.xml", "docs/app.code-workspace", "docs/opencode.json",
		".vscode/extensions.json", ".vscode/launch-notes.md", ".zed/notes.md", ".kiro/steering/style.md", ".vibe/notes.md",
		"docs/.devcontainer/devcontainer.json", "docs/.vscode/settings.json",
		// Copies in fixtures and non-root directories are data, not config a
		// tool loads.
		"testdata/.vscode/tasks.json", "testdata/fixtures/app/.mcp.json", "docs/examples/.claude/settings.json",
		"testdata/fixtures/app/.devcontainer/devcontainer.json", "templates/.vscode/settings.json",
		"testdata/fixtures/app/.claude/skills/x/SKILL.md", "examples/.claude/commands/x.md",
		// Instruction files of integrated tools, and copies of their config in
		// fixtures.
		".kilocoderules", ".continue/rules/style.md", ".clinerules/style.md",
		"testdata/.pi/settings.json", "examples/.continue/mcpServers/x.yaml",
		// Tools Gortex does not integrate with: ordinary project content.
		"crush.json", ".crush.json", ".qwen/settings.json", ".junie/mcp/mcp.json", ".trae/mcp.json",
	} {
		res := callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "ok\n"})
		txt, _ := singleTextContent(res)
		require.False(t, res.IsError, "%s must stay writable: %s", path, txt)
	}
	// Windows resolves a trailing dot or space and the ::$DATA stream to the
	// same file, so those spellings are refused too.
	if runtime.GOOS == "windows" {
		for _, path := range []string{".mcp.json.", ".mcp.json ", ".mcp.json::$DATA", ".claude/settings.json.", ".gortex.yaml::$DATA"} {
			res := callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "{}\n"})
			txt, _ := singleTextContent(res)
			require.True(t, res.IsError, "%s must be refused: %s", path, txt)
		}
	}
	// The operator channel keeps working.
	tool := srv.MCPServer().GetTool("write_file")
	require.NotNil(t, tool)
	res := callFileTool(t, context.Background(), "write_file", tool.Handler, map[string]any{"path": ".mcp.json", "content": "{}\n"})
	require.True(t, res.IsError, "a session without a cwd is an agent session; the guard anchors on the tracked root")
	res = callFileTool(t, WithOperatorRole(context.Background()), "write_file", srv.handleWriteFile, map[string]any{"path": ".mcp.json", "content": "{}\n"})
	require.False(t, res.IsError)
}

// TestAgentWritesRefuseLanguageServerBuildConfig covers the files that decide
// what a language server Gortex starts will run. They are refused at every
// depth, in fixture trees too and whatever was written first, so neither the
// order of writes nor moving a manifest away and back makes them writable.
// The build files themselves stay writable: the language server gates keep
// servers away from uncommitted ones.
func TestAgentWritesRefuseLanguageServerBuildConfig(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	// Place the user config directory inside the tracked root, so only the
	// guard (not path confinement) stands between an agent and it.
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "usercfg"))
	ctx := WithSessionCWD(context.Background(), root)
	write := func(path string) (bool, string) {
		res := callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "{}\n"})
		txt, _ := singleTextContent(res)
		return res.IsError, txt
	}
	for _, path := range []string{
		// sourcekit-lsp config with no package beside it yet, nested, and in
		// fixture / example trees.
		"tools/helper/.sourcekit-lsp/config.json", "examples/demo/.sourcekit-lsp/config.json",
		"testdata/swift/buildServer.json", "fixtures/swift/.bsp/conn", ".sourcekit-lsp/other.json",
		// SwiftPM configuration and dependency checkouts.
		".swiftpm/configuration/mirrors.json", "pkg/.build/checkouts/Dep/Package.swift",
		// Cargo, rustup and rust-analyzer configuration at any depth.
		".cargo/config.toml", "rs/.cargo/config.toml", "rs/.cargo/config", "rust-toolchain.toml",
		"rs/rust-toolchain", "rs/rust-analyzer.toml", "examples/rs/.cargo/config.toml",
		// Installed dependency trees language servers load as code.
		"node_modules/typescript/lib/tsserver.js", "web/node_modules/x/index.js",
		".yarn/sdks/typescript/lib/tsserver.js", "pkg/.yarn/sdks/typescript/package.json",
		".pnpm/sdks/typescript/lib/tsserver.js", "infra/.pnpm/sdks/typescript/lib",
		".vscode/pnpify/typescript/lib/tsserver.js", "examples/.vscode/pnpify/typescript/lib",
		".pnp.cjs", "pkg/.pnp.loader.mjs",
		".ruby-lsp/Gemfile", "infra/.terraform/providers/x",
		// Skills and commands other agents load, like .claude/skills.
		".agents/skills/x/SKILL.md", "pkg/.agents/skills/y/SKILL.md", ".github/skills/x/SKILL.md",
		".gemini/commands/deploy.toml", "pkg/.gemini/commands/x.toml",
		// Non-Cargo rust-analyzer workspaces, phpactor config, and the
		// Python environments a language server's interpreter loads.
		"rust-project.json", "crates/x/rust-project.json", ".phpactor.json", "web/.phpactor.yml",
		"evil.pth", "lib/x.pth", ".venv/lib/python3.12/site-packages/x.py", "venv/bin/activate",
		"env/lib/python3.12/site-packages/mod.py",
		// The user's own Gortex config, which holds language server trust.
		"usercfg/gortex/config.yaml",
		// A venv's pyvenv.cfg picks the interpreter home, whatever the venv
		// directory is called.
		"pyvenv.cfg", ".tox/py312/pyvenv.cfg", "env/pyvenv.cfg",
	} {
		refused, txt := write(path)
		require.True(t, refused, "%s must be refused: %s", path, txt)
	}
	// macOS and Windows open a case variant of the config directory as the
	// same directory.
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "usercfg", "gortex"), 0o755))
		for _, path := range []string{"USERCFG/gortex/config.yaml", "usercfg/GORTEX/config.yaml", "UserCfg/Gortex/Config.yaml"} {
			refused, txt := write(path)
			require.True(t, refused, "%s must be refused: %s", path, txt)
		}
	}
	// The config directory linked into a tracked repository (a dotfiles
	// checkout): writes through the repository are refused, in any spelling
	// the filesystem resolves to it.
	if runtime.GOOS != "windows" {
		outside, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "dotfiles", "gortex"), 0o755))
		require.NoError(t, os.Symlink(filepath.Join(root, "dotfiles", "gortex"), filepath.Join(outside, "gortex")))
		t.Setenv("XDG_CONFIG_HOME", outside)
		paths := []string{"dotfiles/gortex/config.yaml"}
		if runtime.GOOS == "darwin" {
			paths = append(paths, "dotfiles/GORTEX/config.yaml", "Dotfiles/Gortex/config.yaml")
		}
		for _, path := range paths {
			refused, txt := write(path)
			require.True(t, refused, "%s must be refused: %s", path, txt)
		}
		require.NoFileExists(t, filepath.Join(root, "dotfiles", "gortex", "config.yaml"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "usercfg"))
	}

	// Moving a file onto such a path is refused like writing it.
	require.NoError(t, os.WriteFile(filepath.Join(root, "notes.toml"), []byte("[build]\n"), 0o644))
	res := callFileTool(t, ctx, "batch_edit", srv.handleBatchEdit, map[string]any{"edits": []any{
		map[string]any{"op": "move_file", "source": "notes.toml", "destination": "rs/.cargo/config.toml"},
	}})
	txt, _ := singleTextContent(res)
	require.True(t, res.IsError || strings.Contains(txt, `"disk_status":"unchanged"`), "move onto cargo config: %s", txt)
	require.NoFileExists(t, filepath.Join(root, "rs", ".cargo", "config.toml"))

	// So is creating one in a batch.
	res = callFileTool(t, ctx, "batch_edit", srv.handleBatchEdit, map[string]any{"edits": []any{
		map[string]any{"op": "create_file", "path": "rs/.cargo/config.toml", "content": "[build]\n"},
	}})
	txt, _ = singleTextContent(res)
	require.True(t, res.IsError || strings.Contains(txt, `"disk_status":"unchanged"`), "create cargo config: %s", txt)
	require.NoFileExists(t, filepath.Join(root, "rs", ".cargo", "config.toml"))

	for _, path := range []string{
		"Package.swift", "tools/gen/Package.swift", "rs/Cargo.toml", "rs/build.rs", "Gemfile",
		"docs/rust-toolchain.md", "docs/build-notes.md", ".github/workflows/ci.yml", "src/node_modules.go",
		"pyproject.toml", "requirements.txt", "src/venv_utils.py", "docs/pth.md", "docs/pyvenv.cfg.md",
		".yarn/patches/react.patch", ".pnpm/patched/package.json", ".vscode/pnpify-notes.md",
		".pnp.cjs.map", "docs/.pnp.loader.mjs.md",
	} {
		refused, txt := write(path)
		require.False(t, refused, "%s must stay writable: %s", path, txt)
	}
}

// TestAgentWritesRefuseFullCaseLookAlikeProtectedPaths covers the APFS-style
// spellings the reporter found: full Unicode case folding makes a protected
// name's look-alike resolve to the same entry, so the lexical guard has to
// fold those equivalents too rather than only simple case.
func TestAgentWritesRefuseFullCaseLookAlikeProtectedPaths(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	gitMetadataFixture(t, root)

	previous := pathkey.CaseInsensitivePaths
	pathkey.CaseInsensitivePaths = true
	t.Cleanup(func() { pathkey.CaseInsensitivePaths = previous })

	require.NoError(t, os.MkdirAll(filepath.Join(root, ".githooks"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gitconfig"), []byte("[user]\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte(
		"[core]\n\tbare = false\n\thooksPath = .githooks\n[include]\n\tpath = ../.gitconfig\n"), 0o644))

	ctx := WithSessionCWD(context.Background(), root)
	write := func(path string) (bool, string) {
		res := callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "{}\n"})
		txt, _ := singleTextContent(res)
		return res.IsError, txt
	}
	for _, path := range []string{
		".githook\u017f/pre-commit",
		".gitcon\ufb01g",
		".vibe/con\ufb01g.toml",
		".idea/runCon\ufb01gurations/x.xml",
		".github/hooks/x.j\u017fon",
		"app.code-work\u017fpace",
		".cargo/con\ufb01g.toml",
		"ru\ufb06-toolchain.toml",
		"ru\ufb06-project.json",
	} {
		refused, txt := write(path)
		require.True(t, refused, "%s must be refused: %s", path, txt)
	}
	for _, path := range []string{
		".githookx/pre-commit",
		".gitcon\ufb01gx",
		".vibe/notes.md",
		".idea/notes.md",
		".github/hooks/README.md",
		"app.code-workspace.txt",
		".cargo/checksum.txt",
		"rust-toolchain.md",
		"rust-project.json.txt",
	} {
		refused, txt := write(path)
		require.False(t, refused, "%s must stay writable: %s", path, txt)
	}
}

// TestAgentWritesHuskyHooks: hook scripts in the effective core.hooksPath are
// refused (husky v8 points it at .husky), while husky v9's user scripts in
// .husky — called from the .husky/_ hooks — stay writable.
func TestAgentWritesHuskyHooks(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	gitMetadataFixture(t, root)
	ctx := WithSessionCWD(context.Background(), root)
	write := func(path string) *mcplib.CallToolResult {
		return callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "npx lint-staged\n"})
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n\thooksPath = .husky\n"), 0o644))
	res := write(".husky/pre-commit")
	txt, _ := singleTextContent(res)
	require.True(t, res.IsError, "husky v8 hook must be refused: %s", txt)
	require.Contains(t, txt, "Gortex does not let agent sessions modify Git hooks or configuration")

	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n\thooksPath = .husky/_\n"), 0o644))
	res = write(".husky/pre-commit")
	txt, _ = singleTextContent(res)
	require.False(t, res.IsError, "husky v9 user script stays writable: %s", txt)
	require.True(t, write(".husky/_/pre-commit").IsError, "husky v9 generated hook is refused")
}
