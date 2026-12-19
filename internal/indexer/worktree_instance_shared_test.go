package indexer

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// gitInitRepo initialises a fresh git repo at dir with deterministic
// commit settings, independent of the developer's global git config.
func gitInitRepo(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "commit.gpgsign", "false")
}

// setupCollidingWorktree builds a canonical checkout and a linked git
// worktree that SHARE A BASENAME (the issue's `oas-orm` collision) so
// both would otherwise resolve to the same repo prefix. The worktree is
// checked out on `branch`; when wtWorkspace is non-empty it gets a
// `.gortex.yaml` declaring that workspace. Returns (canonPath, wtPath).
func setupCollidingWorktree(t *testing.T, basename, branch, wtWorkspace string) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	canon := filepath.Join(t.TempDir(), basename)
	gitInitRepo(t, canon)
	writeFile(t, filepath.Join(canon, "lib.go"), "package lib\n\nfunc Canonical() {}\n")
	runGit(t, canon, "add", ".")
	runGit(t, canon, "commit", "-q", "-m", "init")

	wt := filepath.Join(t.TempDir(), basename)
	runGit(t, canon, "worktree", "add", "-q", "-b", branch, wt)
	writeFile(t, filepath.Join(wt, "feature.go"), "package lib\n\nfunc Feature() {}\n")
	if wtWorkspace != "" {
		writeFile(t, filepath.Join(wt, ".gortex.yaml"), "workspace: "+wtWorkspace+"\n")
	}
	return canon, wt
}

func newWorktreeTestIndexer(t *testing.T, repos ...config.RepoEntry) (*graph.Graph, *MultiIndexer, *config.ConfigManager) {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: repos}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	return g, mi, cm
}
