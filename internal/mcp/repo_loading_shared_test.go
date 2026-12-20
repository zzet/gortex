package mcp

import (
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

// newLoadingServer wires a server whose daemon has announced repo as
// configured but not registered it yet.
func newLoadingServer(t *testing.T) (*Server, *indexer.MultiIndexer, string) {
	t.Helper()
	repo := wsRepo(t, "repo-l", "lambda", "LambdaThing")
	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	bm := search.NewNull()
	mi := indexer.NewMultiIndexer(g, testRegistry(), bm, cm, zap.NewNop())
	mi.ExpectRepos([]config.RepoEntry{{Path: repo, Name: "repo-l"}})
	eng := query.NewEngine(g)
	eng.SetSearch(bm)
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{MultiIndexer: mi, ConfigManager: cm})
	return srv, mi, repo
}
