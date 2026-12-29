//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

// TestTrackRepository_WorktreeAutoInstance exercises the issue #47 flow
// end-to-end through the MCP track_repository tool: a worktree whose
// `.gortex.yaml` declares a different workspace is auto-tracked as an
// independent instance, and the tool reports the derived prefix.
func TestTrackRepository_WorktreeAutoInstance(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	canon := filepath.Join(t.TempDir(), "oas-orm")
	gitInitWorktreeRepo(t, canon)

	// A placeholder repo keeps the indexer in multi-repo (prefixed) mode.
	placeholder := filepath.Join(t.TempDir(), "placeholder")
	require.NoError(t, os.MkdirAll(placeholder, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(placeholder, "p.go"),
		[]byte("package p\n\nfunc P() {}\n"), 0o644))

	srv, mi := newWorktreeMCPServer(t,
		config.RepoEntry{Path: canon},
		config.RepoEntry{Path: placeholder},
	)
	require.NotNil(t, mi.GetMetadata("oas-orm"))

	// Linked worktree, colliding basename, declaring a distinct workspace.
	wt := filepath.Join(t.TempDir(), "oas-orm")
	gitInit(t, canon, "worktree", "add", "-q", "-b", "task", wt)
	require.NoError(t, os.WriteFile(filepath.Join(wt, ".gortex.yaml"),
		[]byte("workspace: task-ws\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "feature.go"),
		[]byte("package lib\n\nfunc Feature() {}\n"), 0o644))

	prefix, status := trackRepoPrefix(t, srv, map[string]any{"path": wt, "as_worktree": true})
	assert.Equal(t, "tracked", status)
	assert.Equal(t, "oas-orm@task-ws", prefix, "worktree must get a derived instance prefix")

	assert.NotNil(t, mi.GetMetadata("oas-orm@task-ws"), "worktree instance tracked")
	assert.NotNil(t, mi.GetMetadata("oas-orm"), "canonical must remain tracked")
}

// TestTrackRepository_WorktreeForcedFlag covers the explicit
// `as_worktree` directive on a worktree that declares no workspace: the
// branch name (sanitised) becomes the instance tag.
func TestTrackRepository_WorktreeForcedFlag(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	canon := filepath.Join(t.TempDir(), "oas-orm")
	gitInitWorktreeRepo(t, canon)

	placeholder := filepath.Join(t.TempDir(), "placeholder")
	require.NoError(t, os.MkdirAll(placeholder, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(placeholder, "p.go"),
		[]byte("package p\n\nfunc P() {}\n"), 0o644))

	srv, mi := newWorktreeMCPServer(t,
		config.RepoEntry{Path: canon},
		config.RepoEntry{Path: placeholder},
	)

	wt := filepath.Join(t.TempDir(), "oas-orm")
	gitInit(t, canon, "worktree", "add", "-q", "-b", "feature/login", wt)
	require.NoError(t, os.WriteFile(filepath.Join(wt, "feature.go"),
		[]byte("package lib\n\nfunc Feature() {}\n"), 0o644))

	prefix, status := trackRepoPrefix(t, srv, map[string]any{"path": wt, "as_worktree": true})
	assert.Equal(t, "tracked", status)
	assert.Equal(t, "oas-orm@feature-login", prefix,
		"forced worktree without a declared workspace is tagged by its sanitised branch")
	assert.NotNil(t, mi.GetMetadata("oas-orm@feature-login"))
	assert.NotNil(t, mi.GetMetadata("oas-orm"))
}
