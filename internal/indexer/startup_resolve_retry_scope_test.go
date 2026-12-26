//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// writeCatchupScopeRepo writes a small Go module whose test calls a production
// function that satisfies an interface: the shared derived passes (tests,
// implements) have a link to emit in it, and so does every other repository.
func writeCatchupScopeRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	tag := strings.ReplaceAll(strings.ToUpper(name[:1])+name[1:], "-", "")
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/"+name+"\n\ngo 1.22\n")
	writeFile(t, filepath.Join(dir, "main.go"), `package main

type Greeter`+tag+` interface {
	Greet`+tag+`() string
}

type EnglishGreeter`+tag+` struct{}

func (e EnglishGreeter`+tag+`) Greet`+tag+`() string { return "hello from `+name+`" }

func RunGreet`+tag+`(g Greeter`+tag+`) string { return g.Greet`+tag+`() }
`)
	writeFile(t, filepath.Join(dir, "main_test.go"), `package main

import "testing"

func TestRunGreet`+tag+`(t *testing.T) {
	if RunGreet`+tag+`(EnglishGreeter`+tag+`{}) == "" {
		t.Fatalf("want a greeting")
	}
}
`)
	return dir
}

// derivedCatchupPrefixes is the set of repositories a late startup catch-up
// must leave alone when the startup named the repositories it resolved.
var derivedCatchupEdgeKinds = []graph.EdgeKind{
	graph.EdgeTests, graph.EdgeImplements, graph.EdgeOverrides,
}

// newDerivedCatchupWorkspace indexes two repositories and then drops every
// derived link, leaving the state a startup ends in when its derived pass was
// refused: the references are bound, the derived links are missing.
func newDerivedCatchupWorkspace(t *testing.T) (*MultiIndexer, graph.Store) {
	t.Helper()
	repoA := writeCatchupScopeRepo(t, "repo-a")
	repoB := writeCatchupScopeRepo(t, "repo-b")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{
		Repos: []config.RepoEntry{
			{Path: repoA, Name: "repo-a"},
			{Path: repoB, Name: "repo-b"},
		},
	}
	pinRepoYAMLSlugs(gc)
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())

	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	g := graph.New()
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

	_, err = mi.IndexAll()
	require.NoError(t, err)
	require.NotEmpty(t, derivedEdgesInRepo(g, "repo-a", graph.EdgeTests),
		"fixture: the cold index must derive repo-a's test links")
	require.NotEmpty(t, derivedEdgesInRepo(g, "repo-b", graph.EdgeTests),
		"fixture: the cold index must derive repo-b's test links")

	graph.EvictEdgesByKinds(g, derivedCatchupEdgeKinds)
	require.Empty(t, derivedEdgesInRepo(g, "repo-a", graph.EdgeTests), "fixture: the derived links are missing")
	require.Empty(t, derivedEdgesInRepo(g, "repo-b", graph.EdgeTests), "fixture: the derived links are missing")
	return mi, g
}

// derivedEdgesInRepo counts the links of one kind whose source node lives in
// the named repository.
func derivedEdgesInRepo(g graph.Store, prefix string, kind graph.EdgeKind) []string {
	var out []string
	for edge := range g.EdgesByKind(kind) {
		if edge != nil && strings.HasPrefix(edge.From, prefix+"/") {
			out = append(out, edge.From+" -> "+edge.To)
		}
	}
	return out
}

// A late catch-up that knows which repositories still need it repeats the
// derived passes over those repositories only, so the pass an edit waits for
// never walks the rest of the workspace.
func TestRetryStartupResolveScopedDerivesOnlyTheScopedRepositories(t *testing.T) {
	mi, g := newDerivedCatchupWorkspace(t)

	require.NoError(t, mi.RetryStartupResolveScoped(context.Background(), false,
		map[string]struct{}{"repo-a": {}}))

	assert.NotEmpty(t, derivedEdgesInRepo(g, "repo-a", graph.EdgeTests),
		"the scoped catch-up must re-derive the repository it was given")
	assert.Empty(t, derivedEdgesInRepo(g, "repo-b", graph.EdgeTests),
		"the scoped catch-up must not re-derive a repository outside its scope")
	assert.Empty(t, derivedEdgesInRepo(g, "repo-b", graph.EdgeImplements),
		"the scoped catch-up must not re-derive implements links outside its scope")
}

// The unscoped retry keeps the complete pass: a startup that could not name
// its repositories, or a retry handed no scope, still derives every repository.
func TestRetryStartupResolveWithoutScopeDerivesEveryRepository(t *testing.T) {
	for name, scope := range map[string]map[string]struct{}{
		"no scope":    nil,
		"empty scope": {},
	} {
		t.Run(name, func(t *testing.T) {
			mi, g := newDerivedCatchupWorkspace(t)
			require.NoError(t, mi.RetryStartupResolveScoped(context.Background(), false, scope))
			assert.NotEmpty(t, derivedEdgesInRepo(g, "repo-a", graph.EdgeTests),
				"an unscoped catch-up must derive repo-a")
			assert.NotEmpty(t, derivedEdgesInRepo(g, "repo-b", graph.EdgeTests),
				"an unscoped catch-up must derive repo-b")
		})
	}
}
