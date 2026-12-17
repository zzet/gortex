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
			require.Zero(t, got.TotalAffected, "neither the owner nor its callers should be scored")
			require.True(t, got.UnverifiedParameterType)
			require.True(t, got.LowerBound)
			require.False(t, got.Truncated)
			require.Empty(t, got.Boundaries)
			require.Equal(t, RiskMedium, got.Risk)
			require.Contains(t, got.Summary, "unverified parameter type")
			require.NotContains(t, got.Summary, "budget")
			require.NotContains(t, got.Summary, "dispatch")
			if path == "published" || path == "sqlite-published" {
				store := r.(graph.Store)
				_, _, _, hit, incomplete := reach.LookupCached(store, "request")
				require.True(t, hit)
				require.True(t, incomplete)
				_, _, _, exact := reach.Lookup(store, "request")
				require.False(t, exact)
				_, _, _, hit, status := reach.LookupContext(t.Context(), store, "request")
				require.True(t, hit)
				require.Equal(t, reach.Status{UnverifiedOwners: []string{"owner"}}, status)
				reach.ClearIndex(store)
				require.NotContains(t, store.GetNode("request").Meta, reach.MetaReachUnverifiedOwners)
			}
		})
	}
}

func TestAnalyzeImpactAmbiguousSignatureIsNotADependency(t *testing.T) {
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
			require.Zero(t, got.TotalAffected)
			require.True(t, got.UnverifiedParameterType)
			require.False(t, got.Truncated)
			require.Equal(t, RiskMedium, got.Risk)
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
			}
			for _, seeds := range [][]string{{"request", "owner"}, {"owner", "request"}} {
				got := AnalyzeImpact(r, seeds, nil, nil)
				require.ElementsMatch(t, []string{"caller", "not-a-caller"}, idSet(got.ByDepth[1]))
				require.False(t, got.LowerBound)
			}
			for _, seeds := range [][]string{{"request"}, {"request", "unrelated"}, {"unrelated", "request"}} {
				got := AnalyzeImpact(r, seeds, nil, nil)
				require.Equal(t, []string{"not-a-caller"}, idSet(got.ByDepth[1]))
				require.Equal(t, 1, got.TotalAffected)
				require.True(t, got.UnverifiedParameterType)
				require.False(t, got.Truncated)
				require.Equal(t, RiskMedium, got.Risk)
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
			require.False(t, got.LowerBound)
		})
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
