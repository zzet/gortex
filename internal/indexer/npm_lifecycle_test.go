//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func TestTrackedNpmImportsSurviveEviction(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, mode := range []string{"file", "batch", "replace", "untrack"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, db.Close()) })
					g = db
				}
				nodes := []*graph.Node{
					{ID: "lib/index.ts", Kind: graph.KindFile, FilePath: "lib/index.ts", RepoPrefix: "lib"},
					{ID: "lib/index.ts::f", Kind: graph.KindFunction, Name: "f", FilePath: "lib/index.ts", RepoPrefix: "lib"},
				}
				g.AddBatch(nodes, []*graph.Edge{
					{From: "app/a.ts", To: "lib/index.ts", Kind: graph.EdgeImports, FilePath: "app/a.ts", Line: 1, CrossRepo: true, Meta: map[string]any{"npm_import": "p", graph.JSImportSourceMeta: "p"}},
					{From: "app/a.ts", To: "lib/index.ts::f", Kind: graph.EdgeImports, FilePath: "app/a.ts", Line: 1, CrossRepo: true, Meta: map[string]any{"npm_import": "p::f"}},
					{From: "app/a.ts", To: "lib/index.ts", Kind: graph.EdgeImports, FilePath: "app/a.ts", Line: 2},
				})
				switch mode {
				case "file":
					idx := New(g, newTestRegistry(), config.IndexConfig{}, zap.NewNop())
					consumers, err := idx.restubIncomingRefs("lib/index.ts")
					require.NoError(t, err)
					assert.Equal(t, []string{"app/a.ts"}, consumers)
					g.EvictFile("lib/index.ts")
				case "batch":
					stages := []*incrementalBatchStage{{graphPath: "lib/index.ts", priorNodes: nodes}}
					_, consumers, err := restubIncomingRefsFromView(g, stages, loadIncrementalPriorView(g, stages), nil)
					require.NoError(t, err)
					assert.Equal(t, []string{"app/a.ts"}, consumers)
					g.EvictFile("lib/index.ts")
				case "replace":
					_, _, err := evictRepoCurrentGeneration(g, "lib")
					require.NoError(t, err)
				case "untrack":
					mi := &MultiIndexer{graph: g}
					_, _, err := mi.purgeRepositoryPayload("lib", nil)
					require.NoError(t, err)
				}
				var targets []string
				for _, e := range g.GetOutEdges("app/a.ts") {
					if e.Line == 2 && (mode == "replace" || mode == "untrack") {
						assert.Equal(t, "unresolved::lib/index.ts", e.To, "an unmarked import waits for its target")
						continue
					}
					require.Equal(t, 1, e.Line, "unmarked relative import must still be removed")
					targets = append(targets, e.To)
					assert.False(t, e.CrossRepo)
				}
				assert.ElementsMatch(t, []string{"external::p", "external::p::f"}, targets)
			})
		}
	}
}

func TestTrackedNpmRepoParkingIsScoped(t *testing.T) {
	for _, marked := range []bool{false, true} {
		t.Run(map[bool]string{false: "not npm provider", true: "npm provider"}[marked], func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "lib/index.ts", Kind: graph.KindFile, FilePath: "lib/index.ts", Language: "typescript", RepoPrefix: "lib"})
			g.AddNode(&graph.Node{ID: "lib/index.ts::f", Kind: graph.KindFunction, Name: "f", RepoPrefix: "lib"})
			meta := map[string]any{}
			if marked {
				meta["npm_import"] = "p::f"
			}
			g.AddEdge(&graph.Edge{From: "app/a.ts", To: "lib/index.ts::f", Kind: graph.EdgeImports, FilePath: "app/a.ts", Meta: meta})
			g.AddEdge(&graph.Edge{From: "app/a.ts::run", To: "lib/index.ts::f", Kind: graph.EdgeCalls, FilePath: "app/a.ts", CrossRepo: true})
			g.AddEdge(&graph.Edge{From: "other/a.ts::run", To: "lib/index.ts::f", Kind: graph.EdgeCalls, FilePath: "other/a.ts", CrossRepo: true})
			g.AddEdge(&graph.Edge{From: "app/a.ts::run", To: "lib/index.ts::f", Kind: graph.EdgeReferences, FilePath: "app/a.ts", CrossRepo: true})
			_, _, err := evictRepoCurrentGeneration(g, "lib")
			require.NoError(t, err)
			// Only the calls of the file with the marked import go back to the
			// npm name; every other link waits for the target it had.
			targets := map[string]string{}
			for _, from := range []string{"app/a.ts::run", "other/a.ts::run"} {
				for _, e := range g.GetOutEdges(from) {
					targets[from+" "+string(e.Kind)] = e.To
					assert.False(t, e.CrossRepo)
				}
			}
			call := "unresolved::lib/index.ts::f"
			if marked {
				call = "unresolved::f"
			}
			assert.Equal(t, map[string]string{
				"app/a.ts::run calls":      call,
				"app/a.ts::run references": "unresolved::lib/index.ts::f",
				"other/a.ts::run calls":    "unresolved::lib/index.ts::f",
			}, targets)
		})
	}
}

type npmRestubCountingStore struct {
	*graph.Graph
	incomingReads int
}

func (g *npmRestubCountingStore) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	g.incomingReads++
	return g.Graph.GetInEdgesByNodeIDs(ids)
}

func TestNonNpmEvictionDoesNotHydrateIncoming(t *testing.T) {
	for _, withImport := range []bool{false, true} {
		t.Run(map[bool]string{false: "calls only", true: "unmarked import"}[withImport], func(t *testing.T) {
			g := &npmRestubCountingStore{Graph: graph.New()}
			g.AddBatch([]*graph.Node{
				{ID: "lib/a.go", Kind: graph.KindFile, RepoPrefix: "lib"},
				{ID: "lib/a.go::f", Kind: graph.KindFunction, Name: "f", RepoPrefix: "lib"},
			}, []*graph.Edge{
				{From: "lib/a.go", To: "lib/a.go::f", Kind: graph.EdgeCalls},
				{From: "other/a.go::run", To: "lib/a.go::f", Kind: graph.EdgeCalls, CrossRepo: true},
			})
			if withImport {
				g.AddEdge(&graph.Edge{From: "other/a.go", To: "lib/a.go", Kind: graph.EdgeImports, CrossRepo: true})
			}
			_, _, err := evictRepoCurrentGeneration(g, "lib")
			require.NoError(t, err)
			assert.Zero(t, g.incomingReads, "non-npm eviction must not hydrate incoming adjacency")
			calls := g.GetOutEdges("other/a.go::run")
			require.Len(t, calls, 1)
			assert.Equal(t, "unresolved::lib/a.go::f", calls[0].To)
		})
	}
}

func TestTrackedNpmConsumersResolveWithoutRelevantReceipt(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			var g graph.Store = graph.New()
			if backend == "sqlite" {
				db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })
				g = db
			}
			provider, consumer := t.TempDir(), t.TempDir()
			writePackageJSON(t, provider, `{"name":"p","exports":"./index.ts"}`)
			writeWorkspaceFile(t, provider, "index.ts", "export function f() { return 42; }\n")
			writePackageJSON(t, consumer, `{"name":"app","dependencies":{"p":"^1"}}`)
			writeWorkspaceFile(t, consumer, "app.ts", "import { f } from 'p'; export function run() { return f(); }\n")
			reg := newTestRegistry()
			reg.Register(languages.NewTypeScriptExtractor())
			mi := NewMultiIndexer(g, reg, search.NewNull(), newTestConfigManager(t), zap.NewNop())
			t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
			for _, entry := range []config.RepoEntry{
				{Name: "lib", Path: provider, Workspace: "shared"},
				{Name: "app", Path: consumer, Workspace: "shared"},
			} {
				_, err := mi.TrackRepoCtx(t.Context(), entry)
				require.NoError(t, err)
			}
			call := func() *graph.Edge {
				t.Helper()
				var calls []*graph.Edge
				for _, edge := range g.GetOutEdges("app/app.ts::run") {
					if edge.Kind == graph.EdgeCalls {
						calls = append(calls, edge)
					}
				}
				require.Len(t, calls, 1)
				return calls[0]
			}
			require.Equal(t, "lib/index.ts::f", call().To)
			if db, ok := g.(*store_sqlite.Store); ok {
				idx := mi.indexers["lib"]
				idx.graph = refuseBindingInvalidation{db}
				_, _, err := idx.incrementalEvictWatcherPath("index.ts")
				idx.graph = db
				require.ErrorContains(t, err, "refusing provider eviction")
				require.NotNil(t, g.GetNode("lib/index.ts::f"))
				require.Equal(t, "lib/index.ts::f", call().To)
				require.False(t, idx.censusResolutionCurrent(provider))
			}
			consumers, err := restubTrackedNpmImportsFromView(g, nil,
				g.GetInEdgesByNodeIDs([]string{"lib/index.ts", "lib/index.ts::f"}))
			require.NoError(t, err)
			require.Equal(t, []string{"app/app.ts"}, consumers)
			require.Equal(t, "unresolved::f", call().To)

			// The receipt describes provider-local work. Parked consumers still
			// need their own cross-repo pass when that receipt needs no resolve.
			result := &IndexResult{}
			receipt := &graph.MutationReceipt{Complete: true}
			_, needed, exact := incrementalResolutionFrontier(result, receipt)
			require.False(t, needed)
			require.True(t, exact)
			mi.resolveIncrementalRepoMutation("lib", result, receipt,
				&reparsePendingEnrichmentBatch{npmConsumerFiles: consumers})

			assert.Equal(t, "lib/index.ts::f", call().To)
			assert.True(t, call().CrossRepo)
			var targets []string
			for _, edge := range g.GetOutEdges("app/app.ts") {
				if edge.Kind == graph.EdgeImports {
					targets = append(targets, edge.To)
					assert.True(t, edge.CrossRepo)
				}
			}
			assert.ElementsMatch(t, []string{"lib/index.ts", "lib/index.ts::f"}, targets)
		})
	}
}
