package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// gitInit runs git in dir, failing the test on error. Kept local so the
// fileops worktree test doesn't depend on a helper from another package.
func gitInit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
	)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %v: %s", args, string(out))
}

// resolvePath evaluates symlinks so a macOS /var -> /private/var alias
// can't break a filesystem-path equality assertion.
func resolvePath(t *testing.T, p string) string {
	t.Helper()
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// setupWorktreePair builds a real git repo with one linked worktree.
// The main checkout and the worktree each hold the same repo-relative
// file (shared.go) plus their own file. Returns the main checkout path,
// the worktree path, and a Server whose MultiIndexer tracks both.
func setupWorktreePair(t *testing.T) (mainRepo, worktree string, srv *Server) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}

	mainRepo = filepath.Join(t.TempDir(), "main-checkout")
	require.NoError(t, os.MkdirAll(mainRepo, 0o755))
	gitInit(t, mainRepo, "init", "-q", "-b", "main")
	gitInit(t, mainRepo, "config", "user.email", "test@example.com")
	gitInit(t, mainRepo, "config", "user.name", "Test")
	gitInit(t, mainRepo, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(mainRepo, "shared.go"),
		[]byte("package main\n\nfunc Shared() string { return \"main\" }\n"), 0o644))
	gitInit(t, mainRepo, "add", ".")
	gitInit(t, mainRepo, "commit", "-q", "-m", "init")

	// A linked worktree on its own branch. `git worktree add` checks
	// out shared.go into it; the test then gives the worktree its own
	// distinct copy so a misrooted write is unambiguous.
	worktree = filepath.Join(t.TempDir(), "feature-worktree")
	gitInit(t, mainRepo, "worktree", "add", "-q", "-b", "feature", worktree)
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "shared.go"),
		[]byte("package main\n\nfunc Shared() string { return \"worktree\" }\n"), 0o644))

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: mainRepo, Name: "main-checkout"},
		{Path: worktree, Name: "feature-worktree"},
	}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())

	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)
	require.True(t, mi.IsMultiRepo())

	eng := query.NewEngine(g)
	srv = NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	return mainRepo, worktree, srv
}
