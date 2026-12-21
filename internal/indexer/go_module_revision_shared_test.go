package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func revisionColdGraph(t *testing.T, backend string, repos []config.RepoEntry) graph.Store {
	t.Helper()
	var g graph.Store = graph.New()
	if backend == "sqlite" {
		db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		g = db
	}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos(repos)
	reg := newTestRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err := mi.IndexAll()
	require.NoError(t, err)
	return g
}

func revisionCallTargets(g graph.Store, caller string, kind graph.EdgeKind) []string {
	var targets []string
	for _, e := range g.GetOutEdges(caller) {
		if e.Kind == kind {
			targets = append(targets, e.To)
		}
	}
	return targets
}
