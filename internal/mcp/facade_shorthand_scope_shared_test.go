package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// shorthandNameReads records the name reads a shorthand resolution makes:
// the every-repository FindNodesByName, and the repositories the
// repository-scoped finder was asked about.
type shorthandNameReads struct {
	mu        sync.Mutex
	storeWide int
	repos     []string
}

func (r *shorthandNameReads) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.storeWide, r.repos = 0, nil
}

// shorthandLegacyStore has no repository-scoped name finder, so the
// resolver's answer over it is the one every session got before.
type shorthandLegacyStore struct {
	graph.Store
	reads *shorthandNameReads
}

func (s shorthandLegacyStore) FindNodesByName(name string) []*graph.Node {
	s.reads.mu.Lock()
	s.reads.storeWide++
	s.reads.mu.Unlock()
	return s.Store.FindNodesByName(name)
}

// shorthandScopedStore is shorthandLegacyStore with the finder.
type shorthandScopedStore struct{ shorthandLegacyStore }

func (s shorthandScopedStore) FindNodesByNamesInRepo(names []string, repoPrefix string) map[string][]*graph.Node {
	s.reads.mu.Lock()
	s.reads.repos = append(s.reads.repos, repoPrefix)
	s.reads.mu.Unlock()
	return s.Store.(graph.RepoNamesNodeFinder).FindNodesByNamesInRepo(names, repoPrefix)
}

type shorthandScopeFixture struct {
	g             *graph.Graph
	mi            *indexer.MultiIndexer
	cm            *config.ConfigManager
	parent, repoA string
}

// newShorthandScopeFixture tracks repo-a (workspace alpha, Twin defined
// twice) and repo-b (workspace beta) side by side under one untracked
// parent, and adds forty repositories no session here can see, each holding
// every name the test resolves, plus one synthetic global external. repo-a
// also defines Signal, which an external and a stdlib stub share, and an
// external shares the name Twin.
func newShorthandScopeFixture(t *testing.T) shorthandScopeFixture {
	t.Helper()
	write := func(path, body string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
	parent := t.TempDir()
	repoA := filepath.Join(parent, "repo-a")
	repoB := filepath.Join(parent, "repo-b")
	write(filepath.Join(repoA, ".gortex.yaml"), "workspace: alpha\n")
	write(filepath.Join(repoA, "main.go"), "package main\n\nfunc Needle() {}\n\nfunc Twin() {}\n\nfunc Signal() {}\n")
	write(filepath.Join(repoA, "sub", "sub.go"), "package sub\n\nfunc Twin() {}\n")
	write(filepath.Join(repoB, ".gortex.yaml"), "workspace: beta\n")
	write(filepath.Join(repoB, "main.go"), "package main\n\nfunc Needle() {}\n\nfunc Twin() {}\n")

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repoA, Name: "repo-a"}, {Path: repoB, Name: "repo-b"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	g := graph.New()
	mi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)
	for i := range 40 {
		repo := fmt.Sprintf("far-%02d", i)
		for _, name := range []string{"Needle", "Twin", "Shared"} {
			g.AddNode(&graph.Node{ID: repo + "/x.go::" + name, Name: name, Kind: graph.KindFunction,
				RepoPrefix: repo, WorkspaceID: repo, FilePath: repo + "/x.go"})
		}
	}
	g.AddNode(&graph.Node{ID: "ext::go:dep::Shared", Name: "Shared", Kind: graph.KindFunction, FilePath: "external::go:dep"})
	g.AddNode(&graph.Node{ID: "ext::go:os::Signal", Name: "Signal", Kind: graph.KindFunction, FilePath: "external::go:os"})
	g.AddNode(&graph.Node{ID: "ext::go:dep::Twin", Name: "Twin", Kind: graph.KindFunction, FilePath: "external::go:dep"})
	g.AddNode(&graph.Node{ID: "repo-a::stdlib::syscall::Signal", Name: "Signal", Kind: graph.KindFunction, RepoPrefix: "repo-a", WorkspaceID: "alpha"})
	return shorthandScopeFixture{g: g, mi: mi, cm: cm, parent: parent, repoA: repoA}
}

// server reads through store. wrapped puts the contract-core wrapper the
// daemon installs in front of every request reader.
func (f shorthandScopeFixture) server(store graph.Store, wrapped bool) *Server {
	eng := query.NewEngine(store)
	eng.SetSearch(search.NewNull())
	srv := NewServer(eng, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{MultiIndexer: f.mi, ConfigManager: f.cm})
	if wrapped {
		srv.contractAnalysisRuntime = &ContractAnalysisRuntime{}
	}
	return srv
}
