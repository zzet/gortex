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
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// reviewRulepackFixture is a Go source the `go-unchecked-type-assertion`
// review detector fires on. It is deliberately not an N+1 / check-then-act
// shape so the graph-grounding post-pass keeps the match unconditionally.
const reviewRulepackFixture = `package pkg

func Widen(v any) string {
	s := v.(string)
	return s
}
`

// prefixedServerOver indexes an existing directory through the MultiIndexer
// under the given repo name, so every graph node carries a repo prefix — the
// daemon's shape, where file nodes are keyed "<prefix>/<rel>" while git emits
// repo-relative paths. Returns the server and the graph repo prefix.
func prefixedServerOver(t *testing.T, dir, name string) (*Server, string) {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: name}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())

	g := graph.New()
	mi := indexer.NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
	for _, entry := range cm.Global().ReposSnapshot() {
		_, err := mi.TrackRepoCtx(context.Background(), entry)
		require.NoError(t, err)
	}

	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		ConfigManager: cm,
		MultiIndexer:  mi,
	})
	srv.RunAnalysis()

	// Precondition: the graph really is prefixed, otherwise these tests would
	// pass for the wrong reason — the pre-fix join worked in unprefixed mode,
	// which is exactly why the bug reached a release.
	var prefix string
	for n := range g.NodesByKind(graph.KindFile) {
		require.NotEmpty(t, n.RepoPrefix, "file node %q must carry a repo prefix", n.ID)
		prefix = n.RepoPrefix
	}
	require.NotEmpty(t, prefix, "fixture repo produced no indexed file nodes")
	return srv, prefix
}

// setupPrefixedReviewServer writes the given repo-relative sources into a fresh
// directory and indexes it prefixed.
func setupPrefixedReviewServer(t *testing.T, files map[string]string) (*Server, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo-a")
	for rel, src := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	}
	return prefixedServerOver(t, dir, "repo-a")
}
