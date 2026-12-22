package analysis

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// Put more than a live window of ownership/flow rows before real consumers.
// A source-kind check is also necessary: two bindings have eligible edges,
// and each has a real caller that must not be reached through the binding.
func addImpactNoise(g *graph.Graph, seed string) {
	for i := range 40 {
		kind, relation := graph.KindLocal, graph.EdgeMemberOf
		if i >= 28 {
			kind, relation = graph.KindParam, graph.EdgeParamOf
		}
		id := fmt.Sprintf("binding-%d", i)
		g.AddNode(&graph.Node{ID: id, Name: "err", Kind: kind, FilePath: "lib.go"})
		g.AddEdge(&graph.Edge{From: id, To: seed, Kind: relation, Confidence: 1})
		g.AddEdge(&graph.Edge{From: id, To: seed, Kind: graph.EdgeValueFlow, Confidence: 1})
		if i == 0 || i == 28 {
			g.AddEdge(&graph.Edge{From: id, To: seed, Kind: graph.EdgeReferences, Confidence: 1})
			g.AddNode(&graph.Node{ID: "reader-" + id, Name: "reader", Kind: graph.KindFunction, FilePath: "noise_test.go"})
			g.AddEdge(&graph.Edge{From: "reader-" + id, To: id, Kind: graph.EdgeCalls, Confidence: 1})
		}
	}
	for _, id := range []string{"Errorf", "sorted"} {
		g.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "helpers.go", RepoPrefix: "noise"})
		for _, kind := range []graph.EdgeKind{graph.EdgeValueFlow, graph.EdgeArgOf, graph.EdgeReturnsTo} {
			g.AddEdge(&graph.Edge{From: id, To: seed, Kind: kind, Confidence: 1})
		}
		for i := range 32 {
			caller := fmt.Sprintf("%s-user-%d", id, i)
			g.AddNode(&graph.Node{ID: caller, Name: caller, Kind: graph.KindFunction, FilePath: "unrelated_test.go"})
			g.AddEdge(&graph.Edge{From: caller, To: id, Kind: graph.EdgeCalls, Confidence: 1})
		}
	}
}

func TestAnalyzeImpactImplementationNoisePreservesConsumers(t *testing.T) {
	seeds := []string{"Seed"}
	communities := &CommunityResult{NodeToComm: map[string]string{"Seed": "library", "Middle": "client", "Errorf": "noise", "binding-0": "noise"}}
	processes := &ProcessResult{NodeToProcs: map[string][]string{"Seed": {"entry"}, "Outer": {"checks"}, "sorted": {"noise"}, "binding-28": {"noise"}}}
	for _, path := range []string{"live", "lazy", "published", "filtered", "sqlite"} {
		t.Run(path, func(t *testing.T) {
			for _, noisy := range []bool{false, true} {
				g := graph.New()
				g.AddBatch([]*graph.Node{
					{ID: "Seed", Name: "Seed", Kind: graph.KindFunction, FilePath: "lib.go", RepoPrefix: "lib"},
					{ID: "Caller", Name: "Caller", Kind: graph.KindFunction, FilePath: "lib.go", RepoPrefix: "lib"},
					{ID: "Middle", Name: "Middle", Kind: graph.KindClosure, FilePath: "use.go", RepoPrefix: "app"},
					{ID: "Outer", Name: "Outer", Kind: graph.KindFunction, FilePath: "use_test.go", RepoPrefix: "app"},
				}, nil)
				if noisy {
					addImpactNoise(g, "Seed")
				}
				g.AddEdge(&graph.Edge{From: "Caller", To: "Seed", Kind: graph.EdgeCalls, Confidence: .95})
				g.AddEdge(&graph.Edge{From: "Middle", To: "Caller", Kind: graph.EdgeCrossRepoCalls, Confidence: .95})
				g.AddEdge(&graph.Edge{From: "Outer", To: "Middle", Kind: graph.EdgeCalls, Confidence: .95})
				r := impactTestReader(t, path, g, seeds)
				got := AnalyzeImpactContext(t.Context(), r, seeds, communities, processes)
				require.False(t, got.LowerBound, "noisy=%v: %s", noisy, got.Summary)
				require.False(t, got.Truncated)
				require.Equal(t, RiskLow, got.Risk)
				require.Equal(t, 3, got.TotalAffected)
				require.Equal(t, "1 direct dependent, 2 indirect dependents, 3 total affected, 1 test file, risk: LOW", got.Summary)
				for i, id := range []string{"Caller", "Middle", "Outer"} {
					tier := got.ByDepth[i+1]
					require.Equal(t, []string{id}, idSet(tier))
					require.Equal(t, .95, tier[0].EdgeConfidence)
					require.Equal(t, "EXTRACTED", tier[0].ConfidenceLabel)
				}
				require.True(t, got.CrossRepoImpact)
				require.Len(t, got.ByRepo, 2)
				require.Equal(t, []string{"Caller"}, idSet(got.ByRepo["lib"]))
				require.Equal(t, []string{"Middle", "Outer"}, idSet(got.ByRepo["app"]))
				require.Equal(t, []string{"client", "library"}, got.AffectedCommunities)
				require.Equal(t, []string{"checks", "entry"}, got.AffectedProcesses)
				require.Equal(t, []string{"use_test.go"}, got.TestFiles)
				pr := ScorePRRisk(r, PRRiskInput{SymbolIDs: seeds})
				flow, ok := factorByAxis(pr.Factors, "flow")
				require.True(t, ok)
				require.Equal(t, 25.0, flow.Score, "three affected plus one direct")
				require.Equal(t, got, AnalyzeImpactContext(t.Context(), r, seeds, communities, processes))
			}
		})
	}
}

func TestAnalyzeImpactRejectedPathsDoNotClaimConsumers(t *testing.T) {
	for _, path := range []string{"live", "lazy", "published"} {
		t.Run(path, func(t *testing.T) {
			for _, flowFirst := range []bool{true, false} {
				g := graph.New()
				for _, id := range []string{"A", "B", "Shared", "ViaCall", "Indirect"} {
					g.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction})
				}
				flow := &graph.Edge{From: "Shared", To: "A", Kind: graph.EdgeValueFlow, Confidence: 1}
				call := &graph.Edge{From: "Shared", To: "A", Kind: graph.EdgeCalls, Confidence: .72}
				if flowFirst {
					g.AddEdge(flow)
					g.AddEdge(call)
				} else {
					g.AddEdge(call)
					g.AddEdge(flow)
				}
				g.AddEdge(&graph.Edge{From: "Shared", To: "A", Kind: graph.EdgeCalls, Line: 2, Confidence: .98})
				g.AddEdge(&graph.Edge{From: "Shared", To: "B", Kind: graph.EdgeCalls, Confidence: .72})
				g.AddEdge(&graph.Edge{From: "B", To: "A", Kind: graph.EdgeCalls, Confidence: 1})
				g.AddEdge(&graph.Edge{From: "A", To: "Shared", Kind: graph.EdgeCalls, Confidence: 1})
				g.AddEdge(&graph.Edge{From: "ViaCall", To: "A", Kind: graph.EdgeReturnsTo, Confidence: 1})
				g.AddEdge(&graph.Edge{From: "ViaCall", To: "B", Kind: graph.EdgeCalls, Confidence: .72})
				g.AddEdge(&graph.Edge{From: "Indirect", To: "A", Kind: graph.EdgeArgOf, Confidence: 1})
				g.AddEdge(&graph.Edge{From: "Indirect", To: "Shared", Kind: graph.EdgeCalls, Confidence: .9})
				g.AddEdge(&graph.Edge{From: "Shared", To: "Indirect", Kind: graph.EdgeCalls, Confidence: 1})
				r := impactTestReader(t, path, g, []string{"A", "B"})
				for _, seeds := range [][]string{{"A", "B"}, {"B", "A"}} {
					got := AnalyzeImpact(r, seeds, nil, nil)
					require.Equal(t, []string{"Shared", "ViaCall"}, idSet(got.ByDepth[1]))
					require.Equal(t, []string{"Indirect"}, idSet(got.ByDepth[2]))
					require.Equal(t, 3, got.TotalAffected)
					require.False(t, got.LowerBound)
					for _, e := range got.ByDepth[1] {
						require.Equal(t, .72, e.EdgeConfidence)
						require.Equal(t, "INFERRED", e.ConfidenceLabel)
					}
				}
			}
		})
	}
}

func TestAnalyzeImpactRetainsStructuralConsumers(t *testing.T) {
	for _, path := range []string{"live", "lazy", "published"} {
		t.Run(path, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "T", Name: "T", Kind: graph.KindInterface})
			for _, consumer := range []struct {
				id   string
				kind graph.NodeKind
				via  graph.EdgeKind
			}{
				{"implementation", graph.KindType, graph.EdgeImplements},
				{"override", graph.KindMethod, graph.EdgeOverrides},
				{"field", graph.KindField, graph.EdgeTypedAs},
				{"global", graph.KindVariable, graph.EdgeTypedAs},
				{"factory", graph.KindFunction, graph.EdgeReturns},
				{"test", graph.KindFunction, graph.EdgeTests},
			} {
				g.AddNode(&graph.Node{ID: consumer.id, Name: consumer.id, Kind: consumer.kind})
				g.AddEdge(&graph.Edge{From: consumer.id, To: "T", Kind: consumer.via, Confidence: 1})
			}
			seeds := []string{"T"}
			got := AnalyzeImpact(impactTestReader(t, path, g, seeds), seeds, nil, nil)
			require.Equal(t, []string{"factory", "field", "global", "implementation", "override", "test"}, idSet(got.ByDepth[1]))
			require.Equal(t, 6, got.TotalAffected)
			require.Equal(t, RiskHigh, got.Risk)
			require.False(t, got.LowerBound)
		})
	}
}

func TestAnalyzeImpactSeverityAndTierBoundaries(t *testing.T) {
	for _, tc := range []struct {
		direct, indirect int
		risk             RiskLevel
	}{
		{0, 0, RiskLow}, {9, 0, RiskHigh}, {10, 0, RiskCritical},
		{5, 19, RiskHigh}, {5, 20, RiskCritical}, {50, 0, RiskCritical}, {51, 0, RiskCritical},
	} {
		for _, path := range []string{"live", "lazy", "published"} {
			t.Run(fmt.Sprintf("%s/%d+%d", path, tc.direct, tc.indirect), func(t *testing.T) {
				g := newFanInChain(tc.direct)
				if tc.direct == 0 {
					addImpactNoise(g, "sink")
				}
				for i := range tc.indirect {
					id := fmt.Sprintf("outer-%d", i)
					g.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction})
					g.AddEdge(&graph.Edge{From: id, To: "caller-0", Kind: graph.EdgeCalls, Confidence: 1})
				}
				seeds := []string{"sink"}
				got := AnalyzeImpact(impactTestReader(t, path, g, seeds), seeds, nil, nil)
				require.Equal(t, tc.risk, got.Risk)
				require.Equal(t, min(tc.direct, 50)+tc.indirect, got.TotalAffected)
				require.Equal(t, tc.direct > 50, got.Truncated)
				require.Equal(t, tc.direct > 50, got.LowerBound)
			})
		}
	}
}

func TestAnalyzeImpactPhysicalBudgetAndPublishedFloor(t *testing.T) {
	for _, count := range []int{4999, 5000, 5001} {
		for _, path := range []string{"live", "lazy", "published"} {
			t.Run(fmt.Sprintf("%s/%d", path, count), func(t *testing.T) {
				g := &measuredImpactGraph{Graph: newFanInChain(0)}
				for i := range count {
					g.AddEdge(&graph.Edge{From: "helper", To: "sink", Line: i + 1, Kind: graph.EdgeValueFlow})
				}
				var r graph.Reader = g
				switch path {
				case "live":
					r = liveImpactReader{g}
				case "published":
					reach.BuildIndex(g.Graph)
					_, _, _, hit, status := reach.LookupCached(g.Graph, "sink")
					require.True(t, hit)
					require.Equal(t, count > 5000, status.Truncated)
				}
				got := AnalyzeImpact(r, []string{"sink"}, nil, nil)
				if path == "published" {
					require.Zero(t, g.batches, "published hit must not repeat the walk")
				} else {
					require.Equal(t, min(count, 5000), g.scanned)
					require.Zero(t, g.returned)
				}
				require.Zero(t, got.TotalAffected)
				require.Equal(t, count > 5000, got.Truncated)
				require.Equal(t, count > 5000, got.LowerBound)
				if count > 5000 {
					require.Equal(t, RiskMedium, got.Risk)
					require.Contains(t, got.Summary, "lower bound")
				} else {
					require.Equal(t, RiskLow, got.Risk)
				}
			})
		}
	}
}

func TestAnalyzeImpactOverlayDoesNotUseBaseRecords(t *testing.T) {
	g := graph.New()
	const seed = "lib.go::Seed"
	g.AddNode(&graph.Node{ID: seed, Name: "Seed", Kind: graph.KindFunction, FilePath: "lib.go"})
	for _, file := range []string{"deleted.go", "replaced.go", "unchanged.go"} {
		id := file + "::Caller"
		g.AddNode(&graph.Node{ID: id, Name: "Caller", Kind: graph.KindFunction, FilePath: file})
		g.AddEdge(&graph.Edge{From: id, To: seed, FilePath: file, Kind: graph.EdgeCalls, Confidence: 1})
	}
	reach.BuildIndex(g)
	layer := graph.NewOverlayLayer()
	layer.MarkFile("deleted.go", true)
	for file, kind := range map[string]graph.EdgeKind{"replaced.go": graph.EdgeValueFlow, "added.go": graph.EdgeCalls} {
		id := file + "::Caller"
		layer.MarkFile(file, false)
		layer.AddNode(file, &graph.Node{ID: id, Name: "Caller", Kind: graph.KindFunction, FilePath: file})
		layer.AddEdge(&graph.Edge{From: id, To: seed, FilePath: file, Kind: kind, Confidence: .8})
	}
	got := AnalyzeImpact(graph.NewOverlaidView(g, layer), []string{seed}, nil, nil)
	require.Equal(t, []string{"added.go::Caller", "unchanged.go::Caller"}, idSet(got.ByDepth[1]))
	require.False(t, got.LowerBound)
	require.Equal(t, 2, got.TotalAffected)
	base := AnalyzeImpact(g, []string{seed}, nil, nil)
	require.Equal(t, []string{"deleted.go::Caller", "replaced.go::Caller", "unchanged.go::Caller"}, idSet(base.ByDepth[1]))
}

type cancelSecondImpactLevel struct {
	liveImpactReader
	cancel context.CancelFunc
}

func (r cancelSecondImpactLevel) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if !q.Outgoing && ids[0] != "sink" {
		r.cancel()
	}
	return r.liveImpactReader.ReadImpactEdges(ctx, ids, q)
}

func TestAnalyzeImpactLiveKeepsObservedRiskOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := cancelSecondImpactLevel{liveImpactReader{newFanInChain(10)}, cancel}
	got := AnalyzeImpactContext(ctx, r, []string{"sink"}, nil, nil)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.True(t, got.Truncated)
	require.True(t, got.LowerBound)
	require.Equal(t, 10, got.TotalAffected)
	require.Equal(t, RiskCritical, got.Risk)
	require.Contains(t, got.Summary, "10 direct dependents")
}

func TestAnalyzeImpactUnsupportedReaderIsNotExactZero(t *testing.T) {
	g := newFanInChain(1)
	r := struct{ graph.Reader }{g}
	got := AnalyzeImpactContext(context.Background(), r, []string{"sink"}, nil, nil)
	require.True(t, got.Truncated)
	require.True(t, got.LowerBound)
	require.Equal(t, RiskMedium, got.Risk)
}
