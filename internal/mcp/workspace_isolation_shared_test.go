package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// wsRepo writes a minimal Go repo under a temp dir with a `.gortex.yaml`
// declaring the given workspace slug, plus one source file whose only
// symbol is uniquely named so cross-workspace leakage is observable.
func wsRepo(t *testing.T, name, workspace, symbol string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"),
		[]byte("workspace: "+workspace+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"),
		[]byte("package main\n\nfunc "+symbol+"() {}\n"), 0o644))
	return dir
}

// newIsolationServer indexes two repos in two different workspaces
// (alpha → repo-a, beta → repo-b) and returns a Server wired to that
// multi-repo graph, along with the two repo roots.
func newIsolationServer(t *testing.T) (srv *Server, repoA, repoB string) {
	t.Helper()
	repoA = wsRepo(t, "repo-a", "alpha", "AlphaThing")
	repoB = wsRepo(t, "repo-b", "beta", "BetaThing")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "repo-a"},
			{Path: repoB, Name: "repo-b"},
		},
	}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	reg := testRegistry()
	bm := search.NewNull()
	mi := indexer.NewMultiIndexer(g, reg, bm, cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm) // index every configured repo

	eng := query.NewEngine(g)
	eng.SetSearch(bm)
	srv = NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:  mi,
		ConfigManager: cm,
	})
	return srv, repoA, repoB
}

func sessionCtx(id, cwd string) context.Context {
	return WithSessionCWD(WithSessionID(context.Background(), id), cwd)
}

func symbolIDByName(t *testing.T, srv *Server, name string) string {
	t.Helper()
	for _, n := range srv.graph.AllNodes() {
		if n.Name == name {
			return n.ID
		}
	}
	t.Fatalf("symbol %q not found", name)
	return ""
}
