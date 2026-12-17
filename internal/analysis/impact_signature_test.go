package analysis

import (
	"context"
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

func TestAnalyzeImpactAmbiguousSignatureIsNotADependency(t *testing.T) {
	for _, path := range []string{"live", "lazy", "published", "sqlite"} {
		t.Run(path, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "request", Name: "Request", Kind: graph.KindType, FilePath: "local.go"})
			g.AddNode(&graph.Node{ID: "other", Name: "Other", Kind: graph.KindFunction})
			for _, tc := range []struct {
				name, origin string
				confidence   float64
			}{
				{"missing", "", 1}, {"name", graph.OriginTextMatched, 1},
				{"inferred", graph.OriginASTInferred, .98}, {"structural", graph.OriginASTResolved, 1},
				{"no-confidence", graph.OriginLSPResolved, 0}, {"ambiguous-owner", graph.OriginLSPResolved, 1},
				{"missing-owner", graph.OriginLSPResolved, 1}, {"invisible-owner", graph.OriginLSPResolved, 1},
			} {
				// The resolver has selected the local Request after dropping the qualifier.
				param := tc.name + "#param:r"
				g.AddNode(&graph.Node{ID: param, Name: "r", Kind: graph.KindParam, Meta: map[string]any{"type": "*http.Request"}})
				g.AddEdge(&graph.Edge{From: param, To: "request", Kind: graph.EdgeTypedAs, Origin: tc.origin, Confidence: tc.confidence})
				if tc.name != "invisible-owner" {
					g.AddNode(&graph.Node{ID: tc.name, Name: tc.name, Kind: graph.KindFunction})
				}
				if tc.name != "missing-owner" {
					g.AddEdge(&graph.Edge{From: param, To: tc.name, Kind: graph.EdgeParamOf, Origin: graph.OriginASTResolved, Confidence: 1})
				}
				if tc.name == "ambiguous-owner" {
					g.AddEdge(&graph.Edge{From: param, To: "other", Kind: graph.EdgeParamOf, Confidence: 1})
				}
				g.AddEdge(&graph.Edge{From: "other", To: tc.name, Kind: graph.EdgeCalls, Confidence: 1})
			}
			seeds := []string{"request"}
			r := impactTestReader(t, path, g, seeds)
			got := AnalyzeImpact(r, seeds, nil, nil)
			require.Zero(t, got.TotalAffected, "%+v", got.ByDepth)
			require.False(t, got.LowerBound)
			require.Equal(t, RiskLow, got.Risk)
			require.Len(t, r.GetInEdges("request"), 8, "the weak type facts must remain inspectable")
		})
	}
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
