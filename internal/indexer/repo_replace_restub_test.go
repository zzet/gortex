//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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

type refusedReindexes struct{ *store_sqlite.Store }

func (refusedReindexes) ReindexEdgesApplied([]graph.EdgeReindex) bool { return false }

// A store that is too busy to move the links must not fail the replacement.
func TestReplacedRepositoryParksLinksWhenTheirMoveIsRefused(t *testing.T) {
	db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	target := &graph.Node{ID: "lib/a.java::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "lib", FilePath: "lib/a.java", Language: "java"}
	caller := &graph.Node{ID: "app/b.java::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/b.java", Language: "java"}
	db.AddBatch([]*graph.Node{target, caller}, []*graph.Edge{{From: caller.ID, To: target.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 1}})

	_, _, err = evictRepoCurrentGeneration(refusedReindexes{db}, "lib")
	require.NoError(t, err)
	require.Nil(t, db.GetNode(target.ID))
	links := db.GetOutEdges(caller.ID)
	require.Len(t, links, 1)
	require.Equal(t, "unresolved::lib/a.java::A", links[0].To)
}

type failedParking struct{ refusedReindexes }

func (failedParking) AddBatchChecked([]*graph.Node, []*graph.Edge) error {
	return errors.New("store is closing")
}

// Links that could not be parked at all keep the repository where it is.
func TestReplacedRepositoryStaysWhenItsLinksCannotBeParked(t *testing.T) {
	db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	target := &graph.Node{ID: "lib/a.java::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "lib", FilePath: "lib/a.java", Language: "java"}
	caller := &graph.Node{ID: "app/b.java::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "app", FilePath: "app/b.java", Language: "java"}
	db.AddBatch([]*graph.Node{target, caller}, []*graph.Edge{{From: caller.ID, To: target.ID, Kind: graph.EdgeCalls, FilePath: caller.FilePath, Line: 1}})

	_, _, err = evictRepoCurrentGeneration(failedParking{refusedReindexes{db}}, "lib")
	require.ErrorContains(t, err, "store is closing")
	require.NotNil(t, db.GetNode(target.ID))
	links := db.GetOutEdges(caller.ID)
	require.Len(t, links, 1)
	require.Equal(t, target.ID, links[0].To)
}
