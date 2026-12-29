//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/pathkey"
)

func TestResolveFilePath_WorkspaceFolderAlias(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	for name, prefix := range map[string]string{".config": "app-config", "web": "web"} {
		root := filepath.Join(workspace, name)
		gitInitWorktreeRepo(t, root)
		trackRepoPrefix(t, srv, map[string]any{"path": root, "name": prefix})
	}
	ctx := WithSessionCWD(context.Background(), workspace)

	require.NoError(t, os.WriteFile(filepath.Join(workspace, "web", ".config"), []byte("x"), 0o644))
	for _, file := range []string{"lib.go", "new.md", "migrations/0001.py"} {
		abs, rel, err := srv.resolveFilePath(ctx, ".config/"+file)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(workspace, ".config", file), abs)
		require.Equal(t, "app-config/"+file, rel)
	}
	_, rel, err := srv.resolveFilePath(ctx, ".config")
	require.NoError(t, err)
	require.Equal(t, "web/.config", rel)
	_, _, err = srv.resolveFilePath(ctx, "lib.go")
	require.ErrorIs(t, err, errPathUnresolved)

	committed := withRequestView(ctx, &requestView{files: &refViewFiles{}})
	_, _, err = srv.resolveFilePath(committed, ".config/lib.go")
	require.ErrorIs(t, err, errPathUnresolved)

	if runtime.GOOS == "windows" {
		_, rel, err := srv.resolveFilePath(ctx, `.config\lib.go`)
		require.NoError(t, err)
		require.Equal(t, "app-config/lib.go", rel)
	}

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": ".config/migrations/0001.py", "content": "x = 1\n"}
	result, err := srv.handleWriteFile(ctx, req)
	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	require.FileExists(t, filepath.Join(workspace, ".config", "migrations", "0001.py"))
}

func TestResolveFilePath_ExplicitPrefixPrecedesWorkspaceAlias(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	for name, prefix := range map[string]string{"web": "web-ui", "other": "web"} {
		root := filepath.Join(workspace, name)
		gitInitWorktreeRepo(t, root)
		trackRepoPrefix(t, srv, map[string]any{"path": root, "name": prefix})
	}
	ctx := WithSessionCWD(context.Background(), workspace)
	abs, rel, err := srv.resolveFilePath(ctx, "web/lib.go")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(workspace, "other", "lib.go"), abs)
	require.Equal(t, "web/lib.go", rel)
}

// The folder myproj is tracked as org-myproj and also holds a myproj/ package.
func TestResolveFilePath_WorkspaceFolderAliasCollision(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	root := filepath.Join(workspace, "myproj")
	gitInitWorktreeRepo(t, root)
	pkg := filepath.Join(root, "myproj")
	require.NoError(t, os.MkdirAll(pkg, 0o755))
	for _, file := range []string{filepath.Join(root, "both.py"), filepath.Join(pkg, "both.py"), filepath.Join(pkg, "models.py")} {
		require.NoError(t, os.WriteFile(file, []byte("x = 1\n"), 0o644))
	}
	trackRepoPrefix(t, srv, map[string]any{"path": root, "name": "org-myproj"})
	ctx := WithSessionCWD(context.Background(), workspace)

	if pathkey.CaseInsensitivePaths {
		_, _, err := srv.resolveFilePath(ctx, "MYPROJ/both.py")
		require.ErrorIs(t, err, errPathUnresolved)
	}

	t.Run("symlink to workspace", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(workspace, link); err != nil {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		linked := WithSessionCWD(ctx, link)
		_, _, err := srv.resolveFilePath(linked, "myproj/both.py")
		require.ErrorIs(t, err, errPathUnresolved)
		_, _, err = srv.resolveFilePath(linked, "myproj/lib.go")
		require.ErrorIs(t, err, errPathUnresolved)
	})

	for name, path := range map[string]string{
		"both files exist":                   "myproj/both.py",
		"new file, both folders exist":       "myproj/new.py",
		"new file in a missing subdirectory": "myproj/api/models.py",
	} {
		t.Run(name, func(t *testing.T) {
			abs, rel, err := srv.resolveFilePath(ctx, path)
			require.ErrorIs(t, err, errPathUnresolved)
			require.Empty(t, abs)
			require.Empty(t, rel)
		})
	}

	t.Run("only the package file exists", func(t *testing.T) {
		abs, rel, err := srv.resolveFilePath(ctx, "myproj/models.py")
		require.NoError(t, err)
		require.Equal(t, resolvePath(t, filepath.Join(pkg, "models.py")), resolvePath(t, abs))
		require.Equal(t, "org-myproj/myproj/models.py", rel)
	})

	t.Run("only the folder file exists", func(t *testing.T) {
		_, _, err := srv.resolveFilePath(ctx, "myproj/lib.go")
		require.ErrorIs(t, err, errPathUnresolved)
	})

	t.Run("write cannot overwrite the existing alias", func(t *testing.T) {
		note := filepath.Join(root, "README.md")
		require.NoError(t, os.WriteFile(note, []byte("original"), 0o644))
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"path": "myproj/README.md", "content": "replacement"}
		result, err := srv.handleWriteFile(ctx, req)
		require.NoError(t, err)
		require.True(t, result.IsError)
		require.Contains(t, extractTextFromContent(t, result.Content), errPathUnresolved.Error())
		data, err := os.ReadFile(note)
		require.NoError(t, err)
		require.Equal(t, "original", string(data))
		require.NoFileExists(t, filepath.Join(pkg, "README.md"))
	})
}

// project also has a .config folder, without the file that is read.
func TestReadFile_WorkspaceFolderAliasWithOnlyTheFolderElsewhere(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	config, project := filepath.Join(workspace, ".config"), filepath.Join(workspace, "project")
	for prefix, root := range map[string]string{"app-config": config, "project": project} {
		gitInitWorktreeRepo(t, root)
		trackRepoPrefix(t, srv, map[string]any{"path": root, "name": prefix})
	}
	other := filepath.Join(project, ".config")
	require.NoError(t, os.MkdirAll(other, 0o755))
	for _, file := range []string{filepath.Join(config, "settings.md"), filepath.Join(config, "both.md"), filepath.Join(other, "both.md")} {
		require.NoError(t, os.WriteFile(file, []byte("from "+filepath.Base(filepath.Dir(filepath.Dir(file)))), 0o644))
	}
	ctx := WithSessionCWD(context.Background(), workspace)
	read := func(path string) (*mcplib.CallToolResult, error) {
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"path": path}
		return srv.handleReadFile(ctx, req)
	}

	result, err := read(".config/settings.md")
	require.NoError(t, err)
	require.False(t, result.IsError, "%+v", result.Content)
	require.Contains(t, extractTextFromContent(t, result.Content), "app-config/settings.md")

	for _, path := range []string{".config/both.md", ".config/missing.md"} {
		result, err = read(path)
		require.NoError(t, err)
		require.True(t, result.IsError, path)
		require.Contains(t, extractTextFromContent(t, result.Content), errPathUnresolved.Error())
	}

	// A write may be meant for a new file in project.
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": ".config/settings.md", "content": "replacement"}
	result, err = srv.handleWriteFile(ctx, req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.NoFileExists(t, filepath.Join(other, "settings.md"))

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		require.NoError(t, os.Chmod(other, 0o600))
		t.Cleanup(func() { _ = os.Chmod(other, 0o755) })
		result, err = read(".config/settings.md")
		require.NoError(t, err)
		require.True(t, result.IsError, "a folder that can't be searched may hold the file")
	}
}

func TestResolveFilePath_WorkspaceFolderAliasDoesNotSwitchCheckouts(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	root := filepath.Join(workspace, "docs")
	linked := filepath.Join(t.TempDir(), "feature")
	gitInitWorktreeRepo(t, root)
	gitInit(t, root, "worktree", "add", "-q", "-b", "feature", linked)
	note := filepath.Join(linked, "note.md")
	require.NoError(t, os.WriteFile(note, []byte("feature"), 0o644))
	trackRepoPrefix(t, srv, map[string]any{"path": root, "name": "app-docs"})
	trackRepoPrefix(t, srv, map[string]any{"path": linked, "name": "feature", "as_worktree": true})
	ctx := WithSessionCWD(context.Background(), workspace)

	abs, rel, err := srv.resolveFilePath(ctx, "docs/note.md")
	require.ErrorIs(t, err, errPathAmbiguousCheckout)
	require.Empty(t, abs)
	require.Empty(t, rel)
}

func TestResolveFilePath_WorkspaceFolderAliasNeedsRootAsFirstSegment(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	for prefix, root := range map[string]string{
		"app": filepath.Join(workspace, "group", "app"),
		"web": filepath.Join(workspace, "web"),
	} {
		gitInitWorktreeRepo(t, root)
		trackRepoPrefix(t, srv, map[string]any{"path": root, "name": prefix})
	}
	ctx := WithSessionCWD(context.Background(), workspace)

	_, _, err := srv.resolveFilePath(ctx, "group/app/lib.go")
	require.ErrorIs(t, err, errPathUnresolved)
}

// Repository order is random, so one existing reading must win whichever repository comes first.
func TestResolveFilePath_WorkspaceFolderAliasExistingFileWinsInAnyOrder(t *testing.T) {
	srv, _ := newWorktreeMCPServer(t)
	workspace := t.TempDir()
	for name, root := range map[string]string{
		"app-docs": filepath.Join(workspace, "docs"),
		"holder":   filepath.Join(workspace, "holder"),
		"folder":   filepath.Join(workspace, "folder"),
	} {
		gitInitWorktreeRepo(t, root)
		if name != "app-docs" {
			require.NoError(t, os.MkdirAll(filepath.Join(root, "docs"), 0o755))
		}
		if name == "holder" {
			require.NoError(t, os.WriteFile(filepath.Join(root, "docs", "a.md"), []byte("a\n"), 0o644))
		}
		trackRepoPrefix(t, srv, map[string]any{"path": root, "name": name})
	}
	ctx := WithSessionCWD(context.Background(), workspace)

	for range 50 {
		_, rel, err := srv.resolveFilePath(ctx, "docs/a.md")
		require.NoError(t, err)
		require.Equal(t, "holder/docs/a.md", rel)
	}
}
