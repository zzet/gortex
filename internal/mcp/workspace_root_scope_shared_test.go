package mcp

import (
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

// containedFixture is the layout from gortexhq/gortex#418: two tracked
// repos side by side under one parent the user never tracked, each its
// own workspace by default, plus a third tracked repo OUTSIDE the parent
// that deliberately shares one of those workspace slugs.
//
// The outsider is what makes the fixture worth having: a session bound at
// the parent must see the two repos underneath it and NOT the outsider,
// which proves the boundary is containment rather than slug membership.
type containedFixture struct {
	srv      *Server
	parent   string
	repoA    string // under parent, workspace "alpha"
	repoB    string // under parent, workspace "beta"
	outsider string // outside parent, workspace "alpha"
}

func newContainedFixture(t *testing.T) containedFixture {
	t.Helper()

	mk := func(dir, workspace, symbol string) string {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"),
			[]byte("workspace: "+workspace+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"),
			[]byte("package main\n\nfunc "+symbol+"() {}\n"), 0o644))
		return dir
	}

	parent := t.TempDir()
	repoA := mk(filepath.Join(parent, "repo-a"), "alpha", "AlphaThing")
	repoB := mk(filepath.Join(parent, "repo-b"), "beta", "BetaThing")
	outsider := mk(filepath.Join(t.TempDir(), "repo-c"), "alpha", "OutsiderThing")

	tmpCfg := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "repo-a"},
			{Path: repoB, Name: "repo-b"},
			{Path: outsider, Name: "repo-c"},
		},
	}
	gc.SetConfigPath(tmpCfg)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(tmpCfg)
	require.NoError(t, err)

	g := graph.New()
	bm := search.NewNull()
	mi := indexer.NewMultiIndexer(g, testRegistry(), bm, cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)

	eng := query.NewEngine(g)
	eng.SetSearch(bm)
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:  mi,
		ConfigManager: cm,
	})
	return containedFixture{srv: srv, parent: parent, repoA: repoA, repoB: repoB, outsider: outsider}
}
