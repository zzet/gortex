package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
	for _, file := range []string{"lib.go", "new.md"} {
		abs, rel, err := srv.resolveFilePath(ctx, ".config/"+file)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(workspace, ".config", file), abs)
		require.Equal(t, "app-config/"+file, rel)
	}
	_, rel, err := srv.resolveFilePath(ctx, ".config")
	require.NoError(t, err)
	require.Equal(t, "web/.config", rel)
	_, _, err = srv.resolveFilePath(ctx, "lib.go")
	require.Error(t, err)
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
		_, rel, err := srv.resolveFilePath(linked, "myproj/lib.go")
		require.NoError(t, err)
		require.Equal(t, "org-myproj/lib.go", rel)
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
		abs, rel, err := srv.resolveFilePath(ctx, "myproj/lib.go")
		require.NoError(t, err)
		require.Equal(t, resolvePath(t, filepath.Join(root, "lib.go")), resolvePath(t, abs))
		require.Equal(t, "org-myproj/lib.go", rel)
	})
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
	trackRepoPrefix(t, srv, map[string]any{"path": linked, "name": "feature"})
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
