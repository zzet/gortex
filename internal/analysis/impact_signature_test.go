package analysis

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
)

// Opaque parameter IDs force attribution through edges, not ID conventions.
func impactSignatureGraph(origin string, confidence float64) *graph.Graph {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "request", Name: "Request", Kind: graph.KindType, FilePath: "local.go"},
		{ID: "owner", Name: "Handle", Kind: graph.KindMethod, FilePath: "api.go"},
		{ID: "caller", Name: "Call", Kind: graph.KindFunction, FilePath: "api.go"},
		{ID: "not-a-caller", Name: "Other", Kind: graph.KindFunction, FilePath: "api.go"},
	}, []*graph.Edge{{From: "caller", To: "owner", Kind: graph.EdgeCalls, Confidence: 1}})
	for _, param := range []string{"first", "second"} {
		g.AddNode(&graph.Node{ID: param, Name: param, Kind: graph.KindParam, FilePath: "api.go"})
		g.AddEdge(&graph.Edge{From: param, To: "request", Kind: graph.EdgeTypedAs, Origin: origin, Confidence: confidence, FilePath: "api.go"})
		g.AddEdge(&graph.Edge{From: param, To: "owner", Kind: graph.EdgeParamOf, Origin: graph.OriginASTResolved, Confidence: 1, FilePath: "api.go"})
		g.AddEdge(&graph.Edge{From: "not-a-caller", To: param, Kind: graph.EdgeReferences, Confidence: 1})
	}
	return g
}

func TestAnalyzeImpactVerifiedParameterTypes(t *testing.T) {
	for _, path := range []string{"live", "lazy", "published", "filtered", "sqlite"} {
		t.Run(path, func(t *testing.T) {
			g := impactSignatureGraph(graph.OriginLSPResolved, .78)
			seeds := []string{"request"}
			r := impactTestReader(t, path, g, seeds)
			got := AnalyzeImpact(r, seeds, nil, nil)
			require.Equal(t, []string{"owner"}, idSet(got.ByDepth[1]))
			require.Equal(t, .78, got.ByDepth[1][0].EdgeConfidence)
			require.Equal(t, "INFERRED", got.ByDepth[1][0].ConfidenceLabel)
			require.False(t, got.ByDepth[1][0].InferredParameterType)
			require.Equal(t, 2, got.ScoredTotal())
			require.Equal(t, []string{"caller"}, idSet(got.ByDepth[2]))
			require.Equal(t, 2, got.TotalAffected)
			require.Equal(t, RiskLow, got.Risk)
			require.False(t, got.LowerBound)
			require.Equal(t, "1 direct dependent, 1 indirect dependent, 2 total affected, 0 test files, risk: LOW", got.Summary)

			both := AnalyzeImpact(r, []string{"request", "owner"}, nil, nil)
			require.Equal(t, []string{"caller"}, idSet(both.ByDepth[1]))
			require.Equal(t, 1, both.TotalAffected)
			require.False(t, both.LowerBound)
		})
	}
}

func TestAnalyzeImpactDirectTypeReferenceWins(t *testing.T) {
	for _, path := range []string{"live", "lazy", "published"} {
		t.Run(path, func(t *testing.T) {
			g := impactSignatureGraph(graph.OriginLSPResolved, .78)
			g.AddEdge(&graph.Edge{From: "owner", To: "request", Kind: graph.EdgeReferences, Confidence: .92})
			seeds := []string{"request"}
			got := AnalyzeImpact(impactTestReader(t, path, g, seeds), seeds, nil, nil)
			require.Equal(t, []string{"owner"}, idSet(got.ByDepth[1]))
			require.Equal(t, .92, got.ByDepth[1][0].EdgeConfidence)
			require.Equal(t, []string{"caller"}, idSet(got.ByDepth[2]))
			require.Equal(t, 2, got.TotalAffected)
		})
	}
}

// Unlike impactTestReader, publication here can legitimately carry a floor.
func signatureReader(t *testing.T, path string, g *graph.Graph, seeds []string) graph.Reader {
	t.Helper()
	var store graph.Store
	switch path {
	case "published":
		store = g
	case "sqlite-published":
		store = impactTestReader(t, "sqlite", g, seeds).(graph.Store)
	default:
		return impactTestReader(t, path, g, seeds)
	}
	reach.BuildIndex(store)
	for _, id := range seeds {
		_, _, _, hit, _ := reach.LookupCached(store, id)
		require.True(t, hit, "missing published record for %s", id)
	}
	return store
}

func TestAnalyzeImpactUnverifiedParameterType(t *testing.T) {
	for _, path := range []string{"live", "lazy", "published", "filtered", "sqlite", "sqlite-published"} {
		t.Run(path, func(t *testing.T) {
			g := impactSignatureGraph(graph.OriginASTInferred, .98)
			seeds := []string{"request"}
			r := signatureReader(t, path, g, seeds)
			got := AnalyzeImpact(r, seeds, nil, nil)
			require.Equal(t, []string{"owner"}, idSet(got.ByDepth[1]))
			require.Equal(t, "Handle", got.ByDepth[1][0].Name)
			require.True(t, got.ByDepth[1][0].InferredParameterType)
			require.Equal(t, "INFERRED", got.ByDepth[1][0].ConfidenceLabel)
			require.Empty(t, got.ByDepth[2], "terminal evidence must not reach the caller")
			require.Equal(t, 1, got.TotalAffected)
			require.Equal(t, 1, got.InferredCount)
			require.Zero(t, got.ScoredTotal())
			require.Empty(t, got.ScoredAtDepth(1))
			require.True(t, got.UnverifiedParameterType)
			require.False(t, got.LowerBound)
			require.False(t, got.Truncated)
			require.Empty(t, got.Boundaries)
			require.Equal(t, RiskLow, got.Risk)
			require.Contains(t, got.Summary, "1 inferred")
			require.NotContains(t, got.Summary, "budget")
			require.NotContains(t, got.Summary, "dispatch")
			if path == "published" || path == "sqlite-published" {
				store := r.(graph.Store)
				_, _, _, hit, cached := reach.LookupCached(store, "request")
				require.True(t, hit)
				require.False(t, cached.Truncated)
				require.Equal(t, []string{"owner"}, cached.Inferred[0])
				_, _, _, exact := reach.Lookup(store, "request")
				require.False(t, exact)
				_, _, _, hit, status := reach.LookupContext(t.Context(), store, "request")
				require.True(t, hit)
				require.Equal(t, cached, status)
				reach.ClearIndex(store)
				require.NotContains(t, store.GetNode("request").Meta, reach.MetaReachInferredD1)
			}
		})
	}
}

func TestAnalyzeImpactOnlyNamesUnambiguousOwners(t *testing.T) {
	for _, tc := range []struct {
		name, origin string
		confidence   float64
	}{
		{"missing-origin", "", 1}, {"name", graph.OriginTextMatched, 1},
		{"structural", graph.OriginASTResolved, 1}, {"no-confidence", graph.OriginLSPResolved, 0},
		{"ambiguous-owner", graph.OriginLSPResolved, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := impactSignatureGraph(tc.origin, tc.confidence)
			if tc.name == "ambiguous-owner" {
				for _, id := range []string{"first", "second"} {
					g.AddEdge(&graph.Edge{From: id, To: "not-a-caller", Kind: graph.EdgeParamOf, Confidence: 1})
				}
			}
			got := AnalyzeImpact(g, []string{"request"}, nil, nil)
			if tc.name == "ambiguous-owner" {
				require.Zero(t, got.TotalAffected)
				require.Zero(t, got.InferredCount)
			} else {
				require.Equal(t, []string{"owner"}, idSet(got.ByDepth[1]))
				require.Equal(t, 1, got.InferredCount)
			}
			require.Zero(t, got.ScoredTotal())
			require.True(t, got.UnverifiedParameterType)
			require.False(t, got.LowerBound)
			require.Equal(t, RiskLow, got.Risk)
			require.Len(t, g.GetInEdges("request"), 2, "weak facts stay inspectable")
		})
	}
}

func TestAnalyzeImpactOnlyVisibleParameterOwnersContribute(t *testing.T) {
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: "request", Name: "Request", Kind: graph.KindType},
		{ID: "p", Kind: graph.KindParam}, {ID: "unowned", Kind: graph.KindParam},
	}, []*graph.Edge{
		{From: "p", To: "request", Kind: graph.EdgeTypedAs, Origin: graph.OriginASTInferred},
		{From: "unowned", To: "request", Kind: graph.EdgeTypedAs, Origin: graph.OriginASTInferred},
		{From: "p", To: "absent", Kind: graph.EdgeParamOf},
	})
	got := AnalyzeImpact(g, []string{"request"}, nil, nil)
	require.Zero(t, got.TotalAffected)
	require.False(t, got.LowerBound)
	require.Equal(t, RiskLow, got.Risk)

	base := impactSignatureGraph(graph.OriginASTInferred, .9)
	reach.BuildIndex(base)
	layer := graph.NewOverlayLayer()
	layer.MarkFile("api.go", true)
	got = AnalyzeImpact(graph.NewOverlaidView(base, layer), []string{"request"}, nil, nil)
	require.False(t, got.UnverifiedParameterType)
	require.False(t, got.LowerBound)
}

func TestAnalyzeImpactResolvesCompetingSignatureEvidence(t *testing.T) {
	for _, path := range []string{"live", "lazy", "published", "filtered", "sqlite", "sqlite-published"} {
		t.Run(path, func(t *testing.T) {
			g := impactSignatureGraph(graph.OriginASTInferred, .9)
			g.AddBatch([]*graph.Node{
				{ID: "verified", Name: "Verified", Kind: graph.KindType},
				{ID: "unrelated", Name: "Other", Kind: graph.KindType},
			}, []*graph.Edge{
				{From: "first", To: "verified", Kind: graph.EdgeTypedAs, Origin: graph.OriginLSPResolved, Confidence: .95},
				{From: "not-a-caller", To: "request", Kind: graph.EdgeReferences, Confidence: 1},
			})
			r := signatureReader(t, path, g, []string{"request", "verified", "owner", "unrelated"})
			for _, seeds := range [][]string{{"request", "verified"}, {"verified", "request"}} {
				got := AnalyzeImpact(r, seeds, nil, nil)
				require.ElementsMatch(t, []string{"owner", "not-a-caller"}, idSet(got.ByDepth[1]))
				require.Equal(t, []string{"caller"}, idSet(got.ByDepth[2]))
				require.False(t, got.LowerBound)
				require.False(t, got.UnverifiedParameterType)
				require.Zero(t, got.InferredCount)
			}
			for _, seeds := range [][]string{{"request", "owner"}, {"owner", "request"}} {
				got := AnalyzeImpact(r, seeds, nil, nil)
				require.ElementsMatch(t, []string{"caller", "not-a-caller"}, idSet(got.ByDepth[1]))
				require.False(t, got.LowerBound)
				require.False(t, got.UnverifiedParameterType)
				require.Zero(t, got.InferredCount)
			}
			for _, seeds := range [][]string{{"request"}, {"request", "unrelated"}, {"unrelated", "request"}} {
				got := AnalyzeImpact(r, seeds, nil, nil)
				require.Equal(t, []string{"not-a-caller"}, idSet(got.ScoredAtDepth(1)))
				require.Len(t, got.ByDepth[1], 2)
				require.Equal(t, "owner", got.ByDepth[1][1].ID)
				require.Equal(t, 2, got.TotalAffected)
				require.Equal(t, 1, got.InferredCount)
				require.True(t, got.UnverifiedParameterType)
				require.False(t, got.LowerBound)
				require.Equal(t, RiskLow, got.Risk)
			}
		})
	}
}

func TestAnalyzeImpactUnverifiedOwnerReachedLater(t *testing.T) {
	for _, path := range []string{"live", "lazy", "published", "filtered", "sqlite-published"} {
		t.Run(path, func(t *testing.T) {
			g := impactSignatureGraph(graph.OriginASTInferred, .9)
			g.AddEdge(&graph.Edge{From: "not-a-caller", To: "request", Kind: graph.EdgeReferences, Confidence: 1})
			g.AddEdge(&graph.Edge{From: "owner", To: "not-a-caller", Kind: graph.EdgeCalls, Confidence: 1})
			seeds := []string{"request"}
			got := AnalyzeImpact(signatureReader(t, path, g, seeds), seeds, nil, nil)
			require.Equal(t, []string{"not-a-caller"}, idSet(got.ByDepth[1]))
			require.Equal(t, []string{"owner"}, idSet(got.ByDepth[2]))
			require.Equal(t, []string{"caller"}, idSet(got.ByDepth[3]))
			require.False(t, got.UnverifiedParameterType)
			require.Zero(t, got.InferredCount)
			require.False(t, got.LowerBound)
		})
	}
}

func TestAnalyzeImpactInferredDepthAndMembership(t *testing.T) {
	for _, path := range []string{"live", "lazy", "filtered", "published", "sqlite-published"} {
		t.Run(path, func(t *testing.T) {
			g := impactSignatureGraph(graph.OriginASTInferred, .9)
			g.AddBatch([]*graph.Node{
				{ID: "root", Kind: graph.KindType, RepoPrefix: "core"},
				{ID: "owner", Name: "Handle", Kind: graph.KindMethod, FilePath: "api_test.go", RepoPrefix: "consumer"},
			}, []*graph.Edge{{From: "request", To: "root", Kind: graph.EdgeReferences, Confidence: 1}})
			r := signatureReader(t, path, g, []string{"root", "request"})
			comms := &CommunityResult{NodeToComm: map[string]string{"root": "core", "owner": "unconfirmed"}}
			procs := &ProcessResult{NodeToProcs: map[string][]string{"owner": {"unconfirmed"}}}
			got := AnalyzeImpact(r, []string{"root"}, comms, procs)
			require.Equal(t, []string{"request"}, idSet(got.ByDepth[1]))
			require.Equal(t, []string{"owner"}, idSet(got.ByDepth[2]))
			require.Empty(t, got.ByDepth[3])
			require.Equal(t, 1, got.InferredCount)
			require.Empty(t, got.ScoredAtDepth(2))
			require.Empty(t, got.TestFiles)
			require.Empty(t, got.AffectedProcesses)
			require.Equal(t, []string{"core"}, got.AffectedCommunities)
			require.False(t, got.CrossRepoImpact)
			require.Empty(t, got.ByRepo)
			require.Equal(t, "consumer", got.ByDepth[2][0].RepoPrefix)
			for _, seeds := range [][]string{{"root", "request"}, {"request", "root"}} {
				both := AnalyzeImpact(r, seeds, nil, nil)
				require.Equal(t, []string{"owner"}, idSet(both.ByDepth[1]))
				require.Equal(t, 1, both.TotalAffected)
				require.Equal(t, 1, both.InferredCount)
				require.False(t, both.LowerBound)
			}
		})
	}
}

func TestAnalyzeImpactInferredTierLimit(t *testing.T) {
	for _, count := range []int{49, 50, 51} {
		for _, path := range []string{"live", "lazy", "published", "sqlite-published"} {
			t.Run(fmt.Sprintf("%s/%d", path, count), func(t *testing.T) {
				g := graph.New()
				g.AddNode(&graph.Node{ID: "T", Name: "T", Kind: graph.KindType, FilePath: "types.ts"})
				for i := count - 1; i >= 0; i-- {
					owner := fmt.Sprintf("owner-%02d", i)
					param := fmt.Sprintf("param-%02d", i)
					g.AddBatch([]*graph.Node{
						{ID: owner, Name: owner, Kind: graph.KindFunction, FilePath: "api.ts"},
						{ID: param, Kind: graph.KindParam, FilePath: "api.ts"},
					}, []*graph.Edge{
						{From: param, To: "T", Kind: graph.EdgeTypedAs, Origin: graph.OriginASTInferred},
						{From: param, To: owner, Kind: graph.EdgeParamOf},
					})
				}
				seeds := []string{"T"}
				r := signatureReader(t, path, g, seeds)
				got := AnalyzeImpact(r, seeds, nil, nil)
				kept := min(count, 50)
				require.Len(t, got.ByDepth[1], kept)
				require.Equal(t, kept, got.InferredCount)
				require.Zero(t, got.ScoredTotal())
				require.Equal(t, count > 50, got.Truncated)
				require.Equal(t, got.Truncated, got.LowerBound)
				wantRisk := RiskLow
				if count > 50 {
					wantRisk = RiskMedium
				}
				require.Equal(t, wantRisk, got.Risk)
				for i, e := range got.ByDepth[1] {
					require.Equal(t, fmt.Sprintf("owner-%02d", i), e.ID)
					require.True(t, e.InferredParameterType)
				}
				if path == "published" || path == "sqlite-published" {
					_, _, _, hit, cached := reach.LookupCached(r.(graph.Store), "T")
					require.True(t, hit)
					require.Equal(t, kept, cached.InferredCount())
					require.Equal(t, count > 50, cached.Truncated)
					require.Len(t, r.GetNode("T").Meta[reach.MetaReachInferredD1], kept)
					if count > 50 {
						// Seeding a retained ID cannot prove which other row was omitted.
						both := AnalyzeImpact(r, []string{"owner-00", "T"}, nil, nil)
						require.True(t, both.Truncated)
						require.Equal(t, 49, both.InferredCount)
					}
				}
			})
		}
	}
}

func TestAnalyzeImpactSignatureCaveatPreservesObservedRiskAndTruncation(t *testing.T) {
	g := impactSignatureGraph(graph.OriginASTInferred, .8)
	for i := range maxImpactEntriesPerTier + 1 {
		id := fmt.Sprintf("consumer-%d", i)
		g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction})
		g.AddEdge(&graph.Edge{From: id, To: "request", Kind: graph.EdgeReferences, Confidence: 1})
	}
	got := AnalyzeImpact(g, []string{"request"}, nil, nil)
	require.True(t, got.Truncated)
	require.True(t, got.UnverifiedParameterType)
	require.Equal(t, RiskCritical, got.Risk)
	require.Equal(t, maxImpactEntriesPerTier, got.TotalAffected)
	require.Zero(t, got.InferredCount, "terminal rows do not displace structural consumers")
	require.Contains(t, got.Summary, "unverified parameter type")
	require.Contains(t, got.Summary, "budget")
}

// Simulate failure only while checking owners. An unfinished check is not
// negative type evidence, even when its prefix appears unambiguous.
type incompleteImpactOwnerRead struct {
	*graph.Graph
	cancel       context.CancelFunc
	ownerBatches int
}

func (g *incompleteImpactOwnerRead) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if q.Outgoing && q.Accept(graph.EdgeParamOf) {
		g.ownerBatches++
		if g.cancel != nil {
			g.cancel()
		} else {
			q.ScanLimit = 1
		}
	}
	return graph.ReadImpactEdges(ctx, g.Graph, ids, q)
}

func TestAnalyzeImpactIncompleteParameterOwnerRead(t *testing.T) {
	for _, path := range []string{"live", "lazy"} {
		for _, failure := range []string{"cancel", "prefix"} {
			t.Run(path+"/"+failure, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				g := &incompleteImpactOwnerRead{Graph: impactSignatureGraph(graph.OriginLSPResolved, .94)}
				if failure == "cancel" {
					g.cancel = cancel
				}
				var r graph.Reader = g
				if path == "live" {
					r = liveImpactReader{g}
				}
				got := AnalyzeImpactContext(ctx, r, []string{"request"}, nil, nil)
				require.Equal(t, 1, g.ownerBatches)
				require.True(t, got.Truncated)
				require.True(t, got.LowerBound)
				require.Zero(t, got.TotalAffected)
				require.Equal(t, RiskMedium, got.Risk)
			})
		}
	}
}

func TestAnalyzeImpactOwnershipUsesRemainingScanBudget(t *testing.T) {
	g := &measuredImpactGraph{Graph: impactSignatureGraph(graph.OriginLSPResolved, .8)}
	// Ownership of the first parameter is near the start. Reading the
	// remainder cannot exceed the incoming + outgoing physical allowance.
	for i := range 5000 {
		g.AddEdge(&graph.Edge{From: "first", To: "value", Kind: graph.EdgeValueFlow, Line: i + 1})
	}
	got := AnalyzeImpact(liveImpactReader{g}, []string{"request"}, nil, nil)
	require.Equal(t, 5000, g.scanned)
	require.Equal(t, 2, g.batches)
	require.True(t, got.Truncated)
	require.True(t, got.LowerBound)
	require.Zero(t, got.TotalAffected)
	require.Equal(t, RiskMedium, got.Risk)
}

func TestAnalyzeImpactSelectedReaderHidesParameterOwner(t *testing.T) {
	g := impactSignatureGraph(graph.OriginLSPResolved, .8)
	reach.BuildIndex(g)
	// The owner identity is still on the base, but its file is deleted.
	layer := graph.NewOverlayLayer()
	layer.MarkFile("api.go", true)
	view := graph.NewOverlaidView(g, layer)
	got := AnalyzeImpact(view, []string{"request"}, nil, nil)
	require.Zero(t, got.TotalAffected)
	require.False(t, got.LowerBound)
	base := AnalyzeImpact(g, []string{"request"}, nil, nil)
	require.Equal(t, 2, base.TotalAffected)
}
