package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestOutgoingParentBindingBecomesUnresolved(t *testing.T) {
	const file = "repo/sub.ts"
	const child = file + "::Sub"
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: child, Kind: graph.KindType, Name: "Sub", FilePath: file, RepoPrefix: "repo", Language: "typescript"},
	}, []*graph.Edge{
		{From: child, To: graph.UnresolvedMarker + "MissingBase", Kind: graph.EdgeExtends, FilePath: file},
	})
	r := New(g)
	r.SetPriorParentBindings(map[string]PriorParentBinding{
		child: {File: file, Targets: map[ParentTarget]struct{}{{Kind: graph.EdgeExtends, ID: "repo/old.ts::MissingBase"}: {}}},
	})
	stats := r.ResolveFilesAndIncoming([]string{file})
	require.False(t, stats.WriteRefused)
	require.Equal(t, []string{child}, stats.ReboundParentTypes)
	require.Empty(t, ParentTargets(g.GetOutEdgesByNodeIDs([]string{child})[child], file))
}

func TestPartialParentBindingComparisonUsesOwnerAndUnion(t *testing.T) {
	const file = "repo/B.cs"
	const child = file + "::Box"
	const owner = "repo/A.cs::Box"
	a := ParentTarget{Kind: graph.EdgeImplements, ID: "repo/I.cs::IA"}
	b := ParentTarget{Kind: graph.EdgeImplements, ID: "repo/I.cs::IB"}
	for _, tc := range []struct {
		name    string
		owned   map[ParentTarget]struct{}
		union   map[ParentTarget]struct{}
		current ParentTarget
		rebound bool
	}{
		{name: "duplicate parent from another fragment", union: map[ParentTarget]struct{}{a: {}}, current: a},
		{name: "owned old parent removed", owned: map[ParentTarget]struct{}{a: {}}, union: map[ParentTarget]struct{}{a: {}, b: {}}, current: b, rebound: true},
		{name: "new parent outside union", union: map[ParentTarget]struct{}{a: {}}, current: b, rebound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(graph.New())
			r.SetPriorParentBindings(map[string]PriorParentBinding{
				child: {File: file, Targets: tc.owned, CanonicalID: owner, CanonicalTargets: tc.union, CSharp: true},
			})
			stats := &ResolveStats{ownFiles: map[string]struct{}{file: {}}}
			r.recordOutgoingParentBindings(incrementalFileFrontier{outByNode: map[string][]*graph.Edge{
				child: {{From: child, To: tc.current.ID, Kind: tc.current.Kind, FilePath: file}},
			}}, stats)
			if tc.rebound {
				require.ElementsMatch(t, []string{child, owner}, stats.ReboundParentTypes)
				require.True(t, stats.ReboundCSharpParent)
			} else {
				require.Empty(t, stats.ReboundParentTypes)
				require.False(t, stats.ReboundCSharpParent)
			}
		})
	}
}

func TestParentTargetsExcludeTerminalAndInferredRows(t *testing.T) {
	const file = "repo/Sub.cs"
	const id = file + "::Sub"
	var edges []*graph.Edge
	for _, target := range []string{"repo/Base.cs::Base", "dep::package::Base", "external::system::Object", "unresolved::Other", "stdlib::Object"} {
		edges = append(edges, &graph.Edge{From: id, To: target, Kind: graph.EdgeExtends, FilePath: file})
	}
	edges = append(edges, &graph.Edge{From: id, To: "repo/Interface.cs::I", Kind: graph.EdgeImplements, FilePath: file, Meta: map[string]any{"via": MetaViaMethodSetInference}})
	require.Equal(t, map[ParentTarget]struct{}{{Kind: graph.EdgeExtends, ID: "repo/Base.cs::Base"}: {}}, ParentTargets(edges, file))
}
