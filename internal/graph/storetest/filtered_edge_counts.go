package storetest

import (
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// testFilteredEdgeCounter compares the backend's counts with an edge-by-edge
// count that applies OutlineEdgeFilter.Allows.
func testFilteredEdgeCounter(t *testing.T, factory Factory) {
	s := factory(t)
	counter, ok := s.(graph.FilteredEdgeCounter)
	if !ok {
		t.Skip("backend does not implement graph.FilteredEdgeCounter")
	}
	nodes := []*graph.Node{
		{ID: "main", Kind: graph.KindFunction},
		{ID: "called", Kind: graph.KindFunction},
		{ID: "bean", Kind: graph.KindFunction},
		{ID: "routed", Kind: graph.KindFunction},
		{ID: "recursive", Kind: graph.KindFunction},
		{ID: "idle", Kind: graph.KindFunction},
		{ID: "onlyHidden", Kind: graph.KindFunction},
		{ID: "contract", Kind: graph.KindContract},
		{ID: "config", Kind: graph.KindConfigKey},
	}
	edges := []*graph.Edge{
		{From: "main", To: "called", Kind: graph.EdgeCalls},
		{From: "main", To: "called", Kind: graph.EdgeCalls, Line: 2},
		{From: "main", To: "unindexed", Kind: graph.EdgeCalls},
		{From: "main", To: "config", Kind: graph.EdgeReadsConfig},
		{From: "main", To: "contract", Kind: graph.EdgeProvides},
		{From: "called", To: "bean", Kind: graph.EdgeCalls, Meta: map[string]any{"via": "spring.Bean"}},
		{From: "bean", To: "called", Kind: graph.EdgeReferences, Meta: map[string]any{"via": "other"}},
		{From: "contract", To: "routed", Kind: graph.EdgeCalls},
		{From: "routed", To: "called", Kind: graph.EdgeCalls},
		{From: "recursive", To: "recursive", Kind: graph.EdgeCalls},
		{From: "onlyHidden", To: "contract", Kind: graph.EdgeConsumes},
		{From: "unindexed", To: "idle", Kind: graph.EdgeCalls},
	}
	s.AddBatch(nodes, edges)
	kinds := make(map[string]*graph.Node, len(nodes))
	all := []string{"unindexed", "nowhere", "main"} // "main" twice
	for _, n := range nodes {
		kinds[n.ID] = n
		all = append(all, n.ID)
	}
	for name, filter := range map[string]graph.OutlineEdgeFilter{
		"none":       {},
		"core":       {ExcludeKinds: []graph.EdgeKind{graph.EdgeMatches, graph.EdgeBridges, graph.EdgeHandlesRoute, graph.EdgeReadsConfig}, ExcludeNodeKinds: []graph.NodeKind{graph.KindContract, graph.KindContractBridge, graph.KindConfigKey}, ExcludeVia: "spring.Bean"},
		"identities": {ExcludeNodeIDs: map[string]bool{"contract": true, "main": false}},
		"empty kind": {ExcludeNodeKinds: []graph.NodeKind{""}},
	} {
		for _, ids := range [][]string{all, {"main", "called"}, {"bean"}, {}} {
			asked := make(map[string]bool, len(ids))
			for _, id := range ids {
				asked[id] = true
			}
			in, out, among := map[string]int{}, map[string]int{}, 0
			for _, e := range edges {
				if !filter.Allows(e, kinds[e.From], kinds[e.To]) {
					continue
				}
				in[e.To]++
				out[e.From]++
				if asked[e.From] && asked[e.To] {
					among++
				}
			}
			want := map[string]int{}
			for id := range asked {
				if in[id] == 0 && out[id] > 0 {
					want[id] = out[id]
				}
			}
			got, err := counter.EntryPointFanOuts(ids, filter)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s: EntryPointFanOuts(%v) = %v, %v, want %v", name, ids, got, err, want)
			}
			total, err := counter.CountEdgesAmong(ids, filter)
			if err != nil || total != among {
				t.Errorf("%s: CountEdgesAmong(%v) = %d, %v, want %d", name, ids, total, err, among)
			}
			if name == "core" && len(ids) == len(all) && !reflect.DeepEqual(want, map[string]int{"main": 3, "bean": 1, "routed": 1}) {
				t.Errorf("the reference count changed: %v", want)
			}
		}
	}
}
