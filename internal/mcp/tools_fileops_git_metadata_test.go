package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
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
}

func callFileTool(t *testing.T, ctx context.Context, name string, handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error), args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = name, args
	res, err := handler(ctx, req)
	require.NoError(t, err)
	return res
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
// operator channel (no session cwd) is unaffected.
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
		edit("edit config", ".git/config"),
		edit("edit config through symlink", "cfglink"),
		fromWorktree(edit("edit worktree common config from the worktree", "commonmeta/config")),
		batch("batch edit config", map[string]any{"op": "edit_file", "path": ".git/config", "old_string": "bare = false", "new_string": "bare = true"}),
		batch("batch move into hooks", map[string]any{"op": "move_file", "source": "main.go", "destination": ".git/hooks/pre-commit"}),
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

	// No false positive: ordinary files, including ones whose names merely
	// resemble Git metadata, stay writable for the agent.
	for _, path := range []string{"notes.txt", ".github/workflows/ci.yml", ".gitignore", "docs/git/config"} {
		res := callFileTool(t, agentCtx, "write_file", srv.handleWriteFile, map[string]any{"path": path, "content": "ok\n"})
		txt, _ := singleTextContent(res)
		require.False(t, res.IsError, "agent write to %s must be allowed: %s", path, txt)
		require.FileExists(t, filepath.Join(realRoot, filepath.FromSlash(path)))
	}

	// Operator channel (no session cwd) keeps its unconfined posture.
	res := callFileTool(t, context.Background(), "write_file", srv.handleWriteFile, map[string]any{"path": ".git/info/exclude", "content": "*.log\n"})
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
		"main.go":               false,
		".gitignore":            false,
		".gitmodules":           false,
		"git/config":            false,
		"sep/main.go":           false,
		"wt/main.go":            false,
		"commonmetax/config":    false,
	} {
		_, got := gitMetadataTarget(filepath.Join(real, filepath.FromSlash(rel)), filepath.Join(real, "wt"))
		require.Equal(t, want, got, rel)
	}
}
