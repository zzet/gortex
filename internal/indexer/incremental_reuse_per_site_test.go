//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Given A's two stored edges of one reuse key (calls to a function named
// Target, at lines 3 and 4), when both capture paths snapshot A's file and
// the fresh unresolved edges are re-bound, then the reuse applies only when
// the two stored binds are the same: one bind per key would otherwise carry
// one site's target, confidence, origin, label, tier or confirmation
// provenance onto the other site. The store path does not capture
// confirmation provenance, so a difference there alone does not stop it.
func TestReuseCaptureKeepsOneBindPerKeyOnlyWhenEverySiteAgrees(t *testing.T) {
	const from, target, other = "a.go::A", "lib.go::Target", "other.go::Target"
	heuristic := graph.Edge{From: from, To: target, Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3,
		Confidence: 0.9, Origin: graph.OriginASTResolved, Tier: graph.ResolvedBy(graph.OriginASTResolved)}
	for _, tc := range []struct {
		name              string
		second            func(graph.Edge) graph.Edge
		reusedFromStore   int
		reusedFromStaging int
	}{
		{"identical sites", func(e graph.Edge) graph.Edge { return e }, 2, 2},
		{"another target", func(e graph.Edge) graph.Edge { e.To = other; return e }, 0, 0},
		{"another confidence", func(e graph.Edge) graph.Edge { e.Confidence = 1; return e }, 0, 0},
		{"another origin", func(e graph.Edge) graph.Edge { e.Origin = graph.OriginLSPResolved; return e }, 0, 0},
		{"another label", func(e graph.Edge) graph.Edge { e.ConfidenceLabel = "EXTRACTED"; return e }, 0, 0},
		{"another tier", func(e graph.Edge) graph.Edge { e.Tier = "lsp"; return e }, 0, 0},
		{"another confirmation provenance", func(e graph.Edge) graph.Edge {
			e.Meta = map[string]any{"semantic_source": "go-types"}
			return e
		}, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, second := heuristic, tc.second(heuristic)
			second.Line = 4
			nodes := []*graph.Node{
				{ID: from, Kind: graph.KindFunction, Name: "A", FilePath: "a.go"},
				{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "lib.go"},
				{ID: other, Kind: graph.KindFunction, Name: "Target", FilePath: "other.go"},
			}
			fresh := func() []*graph.Edge {
				return []*graph.Edge{
					{From: from, To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 3},
					{From: from, To: graph.UnresolvedMarker + "Target", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 4},
				}
			}
			assertHeuristic := func(edges []*graph.Edge) {
				t.Helper()
				for _, e := range edges {
					require.Equal(t, heuristic.To, e.To)
					require.Equal(t, heuristic.Confidence, e.Confidence)
					require.Equal(t, heuristic.Origin, e.Origin)
					require.Equal(t, heuristic.ConfidenceLabel, e.ConfidenceLabel)
					require.Equal(t, heuristic.Tier, e.Tier)
				}
			}

			g := graph.New()
			g.AddBatch(nodes, []*graph.Edge{&first, &second})
			reuse, _, _ := captureIncrementalState(g, "a.go")
			edges := fresh()
			require.Equal(t, tc.reusedFromStore, applyResolvedOutEdges(g, edges, reuse, nil), "captureIncrementalState")
			if tc.reusedFromStore > 0 {
				assertHeuristic(edges)
			}

			byID := map[string]*graph.Node{}
			existing := map[string]struct{}{}
			for _, n := range nodes {
				byID[n.ID], existing[n.ID] = n, struct{}{}
			}
			viewReuse, _ := captureIncrementalStateFromView(nodes[:1], map[string][]*graph.Edge{from: {&first, &second}}, byID, nil)
			edges = fresh()
			require.Equal(t, tc.reusedFromStaging, applyResolvedOutEdgesFromView(edges, viewReuse, existing, nil), "captureIncrementalStateFromView")
			if tc.reusedFromStaging > 0 {
				assertHeuristic(edges)
			}
		})
	}
}

// The key holds only the name, so a variable `key` of a Go function shares it
// with `entry.key`. A reference takes only a target its own form can mean.
func TestReuseKeepsGoMembersApartFromBareNames(t *testing.T) {
	for kind, member := range map[graph.NodeKind]bool{
		graph.KindParam: false, graph.KindLocal: false, graph.KindBuiltin: false, graph.KindFunction: false, graph.KindField: true, graph.KindMethod: true,
	} {
		target := &graph.Node{ID: "a.go::key", Kind: kind, Name: "key", FilePath: "a.go"}
		reference := func(to string) *graph.Edge {
			return &graph.Edge{From: "a.go::A", To: to, Kind: graph.EdgeReads, FilePath: "a.go"}
		}
		reuse := map[reuseKey]*reuseVal{}
		recordReuseEdge(reuse, reference(target.ID), target, false)
		require.Equal(t, member, lookupReuseVal(reuse, reference(graph.UnresolvedMarker+"*.key")) != nil, "%s as a member", kind)
		require.Equal(t, !member, lookupReuseVal(reuse, reference(graph.UnresolvedMarker+"key")) != nil, "%s as a bare name", kind)
	}
}
