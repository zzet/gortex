//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reach"
)

func impactBenchStore(b *testing.B, backend string) graph.Store {
	b.Helper()
	if backend == "memory" {
		return graph.New()
	}
	store, err := store_sqlite.Open(filepath.Join(b.TempDir(), "reach.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	return store
}

// Keep the indexable population and caller chains identical. In the type
// graph each consumer takes two parameters of the same type, so hydration
// sees repeated owner and target IDs. Half the roots also have cross-file
// annotations that cannot be verified from local syntax alone.
func impactBenchGraph(g graph.Store, shape string, roots, fanIn int) []string {
	var nodes []*graph.Node
	var edges []*graph.Edge
	add := func(file, name string, kind graph.NodeKind) *graph.Node {
		n := &graph.Node{ID: file + "::" + name, Name: name, Kind: kind, FilePath: file, Language: "typescript", RepoPrefix: "bench"}
		nodes = append(nodes, n)
		return n
	}
	seeds := make([]string, roots)
	for i := range roots {
		suffix := strconv.Itoa(i)
		file := "bench/api" + suffix + ".ts"
		name, kind := "run"+suffix, graph.KindFunction
		if shape == "types" {
			name, kind = "Request"+suffix, graph.KindType
		}
		seed := add(file, name, kind)
		seeds[i] = seed.ID
		for j := range fanIn {
			ownerFile := file
			if shape == "types" && i%2 == 0 && j%4 == 0 {
				ownerFile = "bench/importer" + suffix + ".ts"
			}
			owner := add(ownerFile, "consume"+strconv.Itoa(j), graph.KindFunction)
			caller := add(ownerFile, "caller"+strconv.Itoa(j), graph.KindFunction)
			edges = append(edges, &graph.Edge{From: caller.ID, To: owner.ID, Kind: graph.EdgeCalls, Confidence: 1})
			if shape != "types" {
				edges = append(edges, &graph.Edge{From: owner.ID, To: seed.ID, Kind: graph.EdgeCalls, Confidence: 1})
				continue
			}
			for _, arg := range []string{"left", "right"} {
				p := add(ownerFile, owner.Name+"#param:"+arg, graph.KindParam)
				p.Name, p.Meta = arg, map[string]any{"type": seed.Name}
				edges = append(edges,
					&graph.Edge{From: p.ID, To: seed.ID, Kind: graph.EdgeTypedAs, Origin: graph.OriginASTInferred, Confidence: .8},
					&graph.Edge{From: p.ID, To: owner.ID, Kind: graph.EdgeParamOf, Confidence: 1})
			}
		}
	}
	g.AddBatch(nodes, edges)
	return seeds
}

// Sample one untimed operation. Timing the concrete store keeps SQLite's
// light seed scan and contract identity cache on their production paths.
type impactBenchReads struct {
	graph.Store
	batches, scanned, candidates         int
	kinds, metadata, requested, hydrated int
}

func (r *impactBenchReads) AllNodesLight() []*graph.Node { return graph.AllNodesLight(r.Store) }

func (r *impactBenchReads) GetNodeKindsByIDsContext(ctx context.Context, ids []string) (map[string]graph.NodeKindRow, error) {
	r.kinds++
	return graph.GetNodeKindsByIDsContext(ctx, r.Store, ids)
}

func (r *impactBenchReads) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	nodes, err := graph.GetNodesByIDsContext(ctx, r.Store, ids)
	r.metadata++
	r.requested += len(ids)
	r.hydrated += len(nodes)
	return nodes, err
}

// Keep contract endpoint membership separate from walk projections.
func (r *impactBenchReads) GetNodeIDsByKindsContext(ctx context.Context, ids []string, kinds []graph.NodeKind) (map[string]struct{}, error) {
	return graph.GetNodeIDsByKindsContext(ctx, r.Store, ids, kinds)
}

func (r *impactBenchReads) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	batch, err := graph.ReadImpactEdges(ctx, r.Store, ids, q)
	// Owner lookups spend walk rows, not candidates. Outbound dispatch
	// diagnostics have a separate allowance, even for published hits.
	if !q.Outgoing || (q.Accept != nil && q.Accept(graph.EdgeParamOf)) {
		r.batches++
		r.scanned += batch.Scanned
	}
	if !q.Outgoing {
		for _, rows := range batch.Rows {
			r.candidates += len(rows)
		}
	}
	return batch, err
}

func (r *impactBenchReads) report(b *testing.B) {
	b.ReportMetric(float64(r.batches), "walk_batches/op")
	b.ReportMetric(float64(r.scanned), "walk_rows/op")
	b.ReportMetric(float64(r.candidates), "candidates/op")
	b.ReportMetric(float64(r.kinds), "kind_batches/op")
	b.ReportMetric(float64(r.metadata), "meta_batches/op")
	b.ReportMetric(float64(r.requested), "meta_ids/op")
	b.ReportMetric(float64(r.hydrated), "meta_nodes/op")
}

func BenchmarkReachBuildIndex(b *testing.B) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, shape := range []string{"calls", "types"} {
			b.Run(backend+"/"+shape, func(b *testing.B) {
				g := impactBenchStore(b, backend)
				seeds := impactBenchGraph(g, shape, 16, 16)
				// Prepublish once so every timed pass replaces the same records,
				// including when running with -benchtime=1x.
				reads := &impactBenchReads{Store: g}
				warm := reach.BuildIndex(reads)
				var stats *reach.Stats
				b.ReportAllocs()
				for b.Loop() {
					stats = reach.BuildIndex(g)
				}
				if stats.NodesIndexed == 0 || stats.NodesIndexed != warm.NodesIndexed || stats.EntriesD1 != warm.EntriesD1 {
					b.Fatalf("inconsistent publication: sample=%+v timed=%+v", warm, stats)
				}
				var direct, inferred, complete int
				for _, id := range seeds {
					d1, _, _, hit, status := reach.LookupCached(g, id)
					if !hit || len(d1) == 0 {
						b.Fatalf("missing published consumers for %s", id)
					}
					direct += len(d1)
					inferred += len(status.Inferred[0])
					if !status.Truncated {
						complete++
					}
				}
				reads.report(b)
				b.ReportMetric(float64(stats.NodesIndexed), "indexed/op")
				b.ReportMetric(float64(direct)/float64(len(seeds)), "direct/root")
				b.ReportMetric(float64(inferred)/float64(len(seeds)), "inferred/root")
				b.ReportMetric(100*float64(complete)/float64(len(seeds)), "complete_%")
			})
		}
	}
}

func impactBenchReader(ctx context.Context, g graph.Store, path string) graph.Reader {
	if path == "published" {
		return g
	}
	var r graph.Reader = g
	if path == "live" {
		r = graph.NewOverlaidView(g, graph.NewOverlayLayer())
	}
	return newContractCoreEdges(r, ctx, nil)
}

func BenchmarkImpactContract(b *testing.B) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, tc := range []struct {
			shape, path string
			fanIn       int
		}{
			{"calls", "contract", 16}, {"types", "contract", 16},
			{"calls", "published", 16}, {"types", "published", 16},
			{"hub", "live", 64}, {"types", "live", 16}, {"noise", "live", 1},
		} {
			b.Run(backend+"/"+tc.path+"/"+tc.shape, func(b *testing.B) {
				g := impactBenchStore(b, backend)
				seeds := impactBenchGraph(g, tc.shape, 1, tc.fanIn)
				if tc.shape == "noise" {
					// Spend the physical allowance without filling the candidate window.
					nodes, edges := make([]*graph.Node, 5001), make([]*graph.Edge, 5001)
					for i := range nodes {
						id := seeds[0] + "#local:" + strconv.Itoa(i)
						nodes[i] = &graph.Node{ID: id, Name: id, Kind: graph.KindLocal}
						edges[i] = &graph.Edge{From: id, To: seeds[0], Kind: graph.EdgeMemberOf}
					}
					g.AddBatch(nodes, edges)
				}
				if tc.path == "published" {
					reach.BuildIndex(g)
				} else {
					g.AddNode(&graph.Node{ID: "hidden", Name: "hidden", Kind: graph.KindContract})
					g.AddEdge(&graph.Edge{From: "hidden", To: seeds[0], Kind: graph.EdgeCalls, Confidence: 1})
				}
				reads := &impactBenchReads{Store: g}
				sample := analysis.AnalyzeImpact(impactBenchReader(b.Context(), reads, tc.path), seeds, nil, nil)
				r := impactBenchReader(b.Context(), g, tc.path)
				var result *analysis.ImpactResult
				b.ReportAllocs()
				for b.Loop() {
					result = analysis.AnalyzeImpact(r, seeds, nil, nil)
				}
				if len(result.ByDepth[1]) != len(sample.ByDepth[1]) || result.LowerBound != sample.LowerBound || result.Truncated != sample.Truncated {
					b.Fatalf("instrumented query differs: sample=%s timed=%s", sample.Summary, result.Summary)
				}
				if len(result.ByDepth[1]) == 0 {
					b.Fatalf("no direct consumer: %s", result.Summary)
				}
				for _, entry := range result.ByDepth[1] {
					if entry.ID == "hidden" {
						b.Fatal("contract-owned endpoint leaked into impact")
					}
				}
				if (tc.path == "published" && reads.batches != 0) || reads.scanned > 5000 || (tc.path == "live" && reads.candidates > 51) {
					b.Fatalf("unexpected traversal: batches=%d rows=%d candidates=%d", reads.batches, reads.scanned, reads.candidates)
				}
				if (tc.shape == "noise" && reads.scanned != 5000) || (tc.shape == "hub" && reads.candidates != 51) {
					b.Fatalf("did not exercise the bound: rows=%d candidates=%d", reads.scanned, reads.candidates)
				}
				reads.report(b)
				b.ReportMetric(float64(len(result.ScoredAtDepth(1))), "direct/root")
				b.ReportMetric(float64(result.InferredCount), "inferred/root")
				if result.LowerBound || result.Truncated {
					b.ReportMetric(0, "complete_%")
				} else {
					b.ReportMetric(100, "complete_%")
				}
			})
		}
	}
}
