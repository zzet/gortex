//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

// Every kind of link into a repository survives the replacement of its rows,
// also when the replacement was interrupted and starts again. A link whose
// target is gone keeps its place and stays unresolved.
func TestReplacedRepositoryKeepsIncomingLinksOfEveryKind(t *testing.T) {
	kinds := []graph.EdgeKind{
		graph.EdgeCalls, graph.EdgeReferences, graph.EdgeReads, graph.EdgeWrites, graph.EdgeTypedAs,
		graph.EdgeReturns, graph.EdgeInstantiates, graph.EdgeImplements, graph.EdgeExtends, graph.EdgeComposes,
		graph.EdgeImports, graph.EdgeReExports, graph.EdgeSpawns, graph.EdgeTests, graph.EdgeOverrides,
		graph.EdgeArgOf, graph.EdgeValueFlow, graph.EdgeReturnsTo, graph.EdgeMatches, graph.EdgeConsumes,
		graph.EdgeBridges, graph.EdgeHandlesRoute, graph.EdgeRendersChild, graph.EdgeDependsOn, graph.EdgeMotivates,
	}
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var g graph.Store = graph.New()
			if backend == "sqlite" {
				db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				g = db
			}
			node := func(repo, file, name string, kind graph.NodeKind) *graph.Node {
				id := repo + "/" + file + "::" + name
				return &graph.Node{ID: id, Name: name, Kind: kind, RepoPrefix: repo, FilePath: repo + "/" + file, Language: "java"}
			}
			kept, gone := node("lib", "a.java", "Kept", graph.KindFunction), node("lib", "a.java", "Gone", graph.KindFunction)
			twin := node("lib", "b.java", "Kept", graph.KindFunction)
			lib := []*graph.Node{kept, gone, twin}
			var links []*graph.Edge
			nodes := append([]*graph.Node{}, lib...)
			for i, kind := range kinds {
				from := node("app", "use.java", "from"+string(kind), graph.KindFunction)
				nodes = append(nodes, from)
				for _, to := range lib {
					links = append(links, &graph.Edge{
						From: from.ID, To: to.ID, Kind: kind, FilePath: from.FilePath, Line: i + 1, CrossRepo: true,
						Origin: graph.OriginASTInferred, Confidence: 0.7, ConfidenceLabel: "INFERRED",
						Meta: map[string]any{"k": "v"},
					})
				}
			}
			g.AddBatch(nodes, links)
			mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })

			// The links of kind, by target.
			linksOf := func(kind graph.EdgeKind) map[string]*graph.Edge {
				out := map[string]*graph.Edge{}
				for _, e := range g.GetOutEdges("app/use.java::from" + string(kind)) {
					if e.Kind == kind {
						out[e.To] = e
					}
				}
				return out
			}
			for range 2 {
				_, _, err := evictRepoCurrentGeneration(g, "lib")
				require.NoError(t, err)
			}
			for _, kind := range kinds {
				parked := linksOf(kind)
				require.Len(t, parked, len(lib), kind)
				for to, e := range parked {
					assert.True(t, graph.IsUnresolvedTarget(to), to)
					assert.Empty(t, e.Origin, to)
				}
			}
			g.AddBatch([]*graph.Node{kept, twin}, nil)
			changed, err := mi.resolveReplacedReferences(context.Background(), "lib")
			require.NoError(t, err)
			assert.True(t, changed)
			for _, kind := range kinds {
				after := linksOf(kind)
				require.Len(t, after, len(lib), kind)
				for _, to := range []*graph.Node{kept, twin} {
					e := after[to.ID]
					require.NotNil(t, e, "%s link to %s", kind, to.ID)
					assert.Equal(t, "ast_inferred 0.7 INFERRED true", fmt.Sprint(e.Origin, " ", e.Confidence, " ", e.ConfidenceLabel, " ", e.CrossRepo), kind)
					assert.Equal(t, map[string]any{"k": "v"}, e.Meta, kind)
					delete(after, to.ID)
				}
				for to := range after {
					assert.True(t, graph.IsUnresolvedTarget(to), "%s link to the removed target is at %s", kind, to)
				}
			}
		})
	}
}

type failingEdgeReads struct{ *store_sqlite.Store }

func (failingEdgeReads) GetEdgeCandidatesErr(context.Context, []graph.EdgeEndpoint, []graph.EdgeSite) (graph.EdgeCandidateSet, error) {
	return graph.EdgeCandidateSet{}, errors.New("disk I/O error")
}

// Links that could not be read are not parked, so their repository must stay.
func TestReplacedRepositoryStaysWhenItsIncomingLinksCannotBeRead(t *testing.T) {
	db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	target := &graph.Node{ID: "lib/a.java::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "lib", FilePath: "lib/a.java", Language: "java"}
	caller := &graph.Node{ID: "app/b.java::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/b.java", Language: "java"}
	db.AddBatch([]*graph.Node{target, caller}, []*graph.Edge{{From: caller.ID, To: target.ID, Kind: graph.EdgeSpawns, FilePath: caller.FilePath, Line: 1}})

	_, _, err = evictRepoCurrentGeneration(failingEdgeReads{db}, "lib")
	require.ErrorContains(t, err, "disk I/O error")
	require.NotNil(t, db.GetNode(target.ID))
	require.Len(t, db.GetInEdges(target.ID), 1)
}

// rereadWhileParking reads a caller's file again after its links were read and
// before they are parked, as another repository's save can.
type rereadWhileParking struct {
	*store_sqlite.Store
	reread func()
}

func (s *rereadWhileParking) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	if s.reread != nil {
		s.reread()
		s.reread = nil
	}
	return s.Store.ReindexEdgesApplied(batch)
}

func TestParkRepoIncoming_TakesTheStoredCall(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	node := func(id, repo, file string) *graph.Node {
		return &graph.Node{ID: id, Kind: graph.KindFunction, Name: id[strings.LastIndex(id, ":")+1:], RepoPrefix: repo, FilePath: file, Language: "go"}
	}
	call := func(from, to, file string) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: 3}
	}
	store.AddBatch([]*graph.Node{
		node("lib/lib.go::Old", "lib", "lib/lib.go"),
		node("app/a.go::A", "app", "app/a.go"), node("app/b.go::B", "app", "app/b.go"), node("app/c.go::C", "app", "app/c.go"),
	}, []*graph.Edge{call("app/a.go::A", "lib/lib.go::Old", "app/a.go"), call("app/b.go::B", "lib/lib.go::Old", "app/b.go"), call("app/c.go::C", "lib/lib.go::Old", "app/c.go")})

	_, err = parkRepoIncoming(&rereadWhileParking{Store: store, reread: func() {
		store.EvictFile("app/a.go")
		store.AddBatch([]*graph.Node{node("app/a.go::A", "app", "app/a.go")}, []*graph.Edge{call("app/a.go::A", "unresolved::*.New", "app/a.go")})
		// The same call again, with something else recorded about it.
		again := call("app/c.go::C", "lib/lib.go::Old", "app/c.go")
		again.Origin, again.Meta = graph.OriginLSPResolved, map[string]any{"call_args": "3", "semantic_source": "go-types"}
		store.EvictFile("app/c.go")
		store.AddBatch([]*graph.Node{node("app/c.go::C", "app", "app/c.go")}, []*graph.Edge{again})
	}}, "lib")
	require.NoError(t, err)
	targets := func(from string) (out []string) {
		for _, e := range store.GetOutEdges(from) {
			out = append(out, e.To)
		}
		return out
	}
	require.Equal(t, []string{"unresolved::*.New"}, targets("app/a.go::A"))
	require.Equal(t, []string{"unresolved::lib/lib.go::Old"}, targets("app/b.go::B"))

	require.Equal(t, []string{"unresolved::lib/lib.go::Old"}, targets("app/c.go::C"))
	parked := store.GetOutEdges("app/c.go::C")[0]
	require.Equal(t, "3", parked.Meta["call_args"])
	require.Equal(t, "go-types", parked.Meta["semantic_source"])
	graph.RebindReplacedTarget(parked)
	require.Equal(t, "lib/lib.go::Old", parked.To)
	require.Equal(t, graph.OriginLSPResolved, parked.Origin)
}

// A save reads a file's links, and a replacement of their repository clears the
// targets before the save is written. The links must not come back bound. When the
// replacement is refused, the targets stay, and so do the links.
func TestReplacedRepositoryTakesLinksOfAConcurrentSave(t *testing.T) {
	for _, c := range []struct {
		name            string
		refuse, overlap bool
	}{{name: "cleared"}, {name: "refused before the save", refuse: true}, {name: "refused during the save", refuse: true, overlap: true}} {
		t.Run(c.name, func(t *testing.T) { replaceRepositoryDuringSave(t, c.refuse, c.overlap) })
	}
}

func replaceRepositoryDuringSave(t *testing.T, refuse, overlap bool) {
	idx, store := newSQLiteIndexer(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "use.py")
	require.NoError(t, os.WriteFile(file, []byte("def run():\n    helper()\n"), 0o600))
	idx.SetRepoPrefix("app")
	_, err := idx.IndexCtx(context.Background(), dir)
	require.NoError(t, err)

	helper := &graph.Node{ID: "lib/lib.py::helper", Kind: graph.KindFunction, Name: "helper", RepoPrefix: "lib", FilePath: "lib/lib.py", Language: "python"}
	store.AddNode(helper)
	calls := func() (out []*graph.Edge) {
		for _, e := range store.GetOutEdges("app/use.py::run") {
			if e.Kind == graph.EdgeCalls {
				out = append(out, e)
			}
		}
		return out
	}
	require.Len(t, calls(), 1)
	bound := *calls()[0]
	old := bound.To
	bound.To, bound.Origin, bound.CrossRepo = helper.ID, graph.OriginASTResolved, true
	store.ReindexEdges([]graph.EdgeReindex{{Edge: &bound, OldTo: old}})
	require.Equal(t, helper.ID, calls()[0].To)

	refused := errors.New("refused")
	parking, done := make(chan struct{}), make(chan struct{})
	replace := func() {
		defer close(done)
		_, _, err := store.EvictRepoForShadowReplacement(context.Background(), "lib", func() error {
			close(parking)
			if overlap {
				assert.Eventually(t, func() bool { return store.GetNode("app/use.py::more") != nil }, 20*time.Second, time.Millisecond)
			}
			if refuse {
				return refused
			}
			_, err := parkRepoIncoming(store, "lib")
			return err
		})
		if refuse {
			assert.ErrorIs(t, err, refused)
		} else {
			assert.NoError(t, err)
		}
	}
	replaced := false
	defer SetStructuralReplaceHookForTest(func(writer string, _ []string) {
		if writer != "structuralBatch" || replaced {
			return
		}
		replaced = true
		go replace()
		<-parking
		if !overlap {
			<-done
		}
	})()
	require.NoError(t, os.WriteFile(file, []byte("def run():\n    helper()\n\n\ndef more():\n    pass\n"), 0o600))
	_, err = idx.IncrementalReindexPaths(dir, []string{file})
	require.NoError(t, err)
	require.True(t, replaced)
	<-done
	require.NotNil(t, store.GetNode("app/use.py::more"))
	require.Len(t, calls(), 1)
	if overlap {
		// The save couldn't know how the clearing ends. The pass over the
		// repositories, which follows a save, finds the target.
		resolver.NewCrossRepo(store).ResolveForRepo("app")
	}
	if refuse {
		require.Equal(t, helper.ID, calls()[0].To)
	} else {
		require.True(t, graph.IsUnresolvedTarget(calls()[0].To), calls()[0].To)
	}
}
