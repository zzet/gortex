//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// providesBenchFile is one file holding one DI module and its provides row.
func providesBenchFile(i int, binding string) ([]*graph.Node, *graph.Edge) {
	repo := fmt.Sprintf("r%d", i%4)
	path := fmt.Sprintf("%s/m%d.ts", repo, i)
	source := &graph.Node{ID: path + "::M", Kind: graph.KindType, Name: "M", FilePath: path, RepoPrefix: repo}
	nodes := []*graph.Node{{ID: path, Kind: graph.KindFile, Name: "m.ts", FilePath: path, RepoPrefix: repo}, source}
	edge := &graph.Edge{From: source.ID, To: graph.UnresolvedMarker + binding, Kind: graph.EdgeProvides, FilePath: path, Line: 3,
		Meta: map[string]any{graph.MetaDIProvidesFor: "Token", graph.MetaDIBinding: graph.DIBindingUseClass}}
	return nodes, edge
}

// BenchmarkEditDeltaProvidesChainSave is one save over a dirty chain: a new
// delta that re-derives one file, its provides source installed and read,
// over a stack whose rows are already kept.
func BenchmarkEditDeltaProvidesChainSave(b *testing.B) {
	for _, edges := range []int{1000, 20000, 100000} {
		base := graph.New()
		for i := 0; i < edges; i++ {
			nodes, edge := providesBenchFile(i, fmt.Sprintf("S%d", i))
			base.AddBatch(nodes, []*graph.Edge{edge})
		}
		for _, depth := range []int{1, 8} {
			b.Run(fmt.Sprintf("edges_%d/depth_%d", edges, depth), func(b *testing.B) {
				resetEditDeltaProvides()
				b.Cleanup(resetEditDeltaProvides)
				var view graph.Reader = base
				var generations []int64
				for d := 0; d < depth; d++ {
					layer := &providesChainLayer{OverlayLayer: graph.NewOverlayLayer(), generation: int64(d + 1)}
					nodes, edge := providesBenchFile(d*7, fmt.Sprintf("Chain%d", d))
					layer.MarkFile(nodes[0].FilePath, false)
					for _, n := range nodes {
						layer.AddNode(n.FilePath, n)
					}
					layer.AddEdge(edge)
					view = graph.NewOverlaidViewWithLayer(view, layer)
					generations = append(generations, layer.generation)
				}
				cache := graph.NewBaseProjectionCache()
				key := b.Name()
				delta := func() *Indexer {
					dw := graph.NewDeltaWriter(view, nil)
					dw.SetBaseProjectionCache(cache)
					dw.SetChainGenerations(generations, nil)
					nodes, edge := providesBenchFile(4, "Own")
					dw.EvictFile(nodes[0].FilePath)
					dw.AddBatch(nodes, []*graph.Edge{edge})
					return &Indexer{repoPrefix: "r0", graph: dw, resolver: resolver.New(dw)}
				}
				save := func(idx *Indexer) map[string][]*graph.Edge {
					o := installEditDeltaProvides(idx, base, key, []string{"m4.ts"})
					if o == nil {
						b.Fatal("no provides source")
					}
					return o.rows()
				}
				// The first save loads the stack's rows.
				if got := save(delta()); len(got) != 4 {
					b.Fatalf("rows for %d repositories, want 4", len(got))
				}
				adjacency := func() int {
					bh, bm := cache.StackBaseAdjacencyStats()
					lh, lm := cache.StackLayerAdjacencyStats()
					return bh + bm + lh + lm
				}
				reads := 0
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					idx := delta()
					before := adjacency()
					b.StartTimer()
					_ = save(idx)
					b.StopTimer()
					reads += adjacency() - before
					b.StartTimer()
				}
				b.StopTimer()
				b.ReportMetric(float64(reads)/float64(b.N), "adjacency/op")
			})
		}
	}
}
