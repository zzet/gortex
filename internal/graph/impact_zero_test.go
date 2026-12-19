package graph

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestZeroImpactCaveatsKeepConsumerEvidence(t *testing.T) {
	g := buildProvenanceGraph()
	g.AddBatch([]*Node{
		{ID: "api.ts::Export", Kind: KindFunction, Name: "Export", FilePath: "api.ts", Language: "typescript", Meta: map[string]any{"visibility": "public"}},
		{ID: "svc.go::Run", Kind: KindFunction, Name: "Run", RepoPrefix: "repo"},
		{ID: "svc.go::Alias", Kind: KindType},
		{ID: "svc.go::Leaf", Kind: KindFunction, Name: "Leaf"},
		{ID: "orphan", Kind: KindFunction},
	}, []*Edge{
		{From: "app.ts", To: "api.ts", Kind: EdgeImports},
		{From: "api.ts", To: "api.ts::Export", Kind: EdgeDefines},
		{From: "svc.go", To: "svc.go::Run", Kind: EdgeDefines},
		{From: "client", To: "repo::unresolved::*.Run", Kind: EdgeCalls},
		{From: "client", To: "svc.go::Alias", Kind: EdgeReExports},
		{From: "svc.go::Leaf", To: "helper", Kind: EdgeCalls},
	})
	ids := []string{"missing", "svc.go::T.Weak", "svc.go::T.Speculated", "api.ts::Export", "svc.go::Run", "svc.go::Alias", "svc.go::Leaf", "orphan"}
	caveats, complete := CaveatsForZeroImpactContext(t.Context(), g, ids)
	require.True(t, complete)
	require.Len(t, caveats, len(ids))
	require.Contains(t, caveats[0].Message, "repo prefix")
	for i, want := range []ZeroEdgeClass{
		ZeroEdgePossibleExtractionGap, ZeroEdgeCoverageIncomplete, ZeroEdgeCoverageIncomplete,
		ZeroEdgeCoverageIncomplete, ZeroEdgeCoverageIncomplete, ZeroEdgeCoverageIncomplete,
		ZeroEdgeLikelyUnused, ZeroEdgePossibleExtractionGap,
	} {
		require.Equal(t, ids[i], caveats[i].ID)
		require.Equal(t, want, caveats[i].Class, ids[i])
	}
}

type zeroImpactCounter struct {
	*Graph
	scanned, batches int
}

func (s *zeroImpactCounter) ReadImpactEdges(ctx context.Context, ids []string, q ImpactEdgeQuery) (ImpactEdgeBatch, error) {
	batch, err := s.Graph.ReadImpactEdges(ctx, ids, q)
	s.scanned += batch.Scanned
	s.batches++
	return batch, err
}

func TestZeroImpactCaveatsSharePhysicalBudget(t *testing.T) {
	g := &zeroImpactCounter{Graph: New()}
	g.AddNode(&Node{ID: "a", Kind: KindType})
	g.AddNode(&Node{ID: "b", Kind: KindType})
	g.AddEdge(&Edge{From: "file", To: "a", Kind: EdgeDefines})
	for i := range maxImpactDiagnosticRows {
		g.AddEdge(&Edge{From: "b", To: strconv.Itoa(i), Kind: EdgeCalls})
	}
	caveats, complete := CaveatsForZeroImpactContext(t.Context(), g, []string{"a", "b", "missing"})
	require.False(t, complete)
	require.Equal(t, maxImpactDiagnosticRows, g.scanned)
	require.Equal(t, 2, g.batches)
	require.Len(t, caveats, 1, "partial evidence cannot establish likely_unused")
	require.Equal(t, "missing", caveats[0].ID)
	require.Equal(t, ZeroEdgePossibleExtractionGap, caveats[0].Class)
}
