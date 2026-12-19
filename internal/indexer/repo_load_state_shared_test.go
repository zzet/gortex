package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

func newRepoLoadTestMulti(t *testing.T) *MultiIndexer {
	t.Helper()
	cm, err := config.NewConfigManager("")
	require.NoError(t, err)
	return NewMultiIndexer(graph.New(), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
}

func writeRepoLoadSource(t *testing.T, root string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc LoadProbe() {}\n"), 0o644))
}

// linkedWorktreeLayout lays out a main checkout and one linked worktree the
// way git does, without running git: ResolveWorktree reads only files.
func linkedWorktreeLayout(t *testing.T) (main, worktree string) {
	t.Helper()
	base := t.TempDir()
	main = filepath.Join(base, "main")
	worktree = filepath.Join(base, "wt")
	admin := filepath.Join(main, ".git", "worktrees", "wt")
	require.NoError(t, os.MkdirAll(admin, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(worktree, "pkg"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(admin, "commondir"), []byte("../..\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+admin+"\n"), 0o644))
	return main, worktree
}
