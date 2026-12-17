package reach

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestLookupRejectsPersistedRecordFromPreviousProcessEpoch(t *testing.T) {
	g, ids := newCallChain(t, 3)
	seed := g.GetNode(ids[2])
	if seed == nil {
		t.Fatal("seed node missing")
	}
	stale := *seed
	stale.Meta = map[string]any{
		MetaReachBuild:     BuildCounter(),
		MetaReachEpoch:     "previous-daemon-process",
		MetaReachComplete:  true,
		MetaReachTruncated: false,
	}
	g.AddNode(&stale)
	if _, _, _, hit, _ := LookupCached(g, ids[2]); hit {
		t.Fatal("cache-only lookup accepted a previous process's empty record")
	}

	d1, d2, d3, hit, truncated := LookupContext(t.Context(), g, ids[2])
	if !hit || truncated {
		t.Fatalf("lookup status hit=%v truncated=%v, want exact recomputation", hit, truncated)
	}
	if got, want := joinIDs(d1), ids[1]; got != want {
		t.Fatalf("d1 = %q, want %q; stale empty record was accepted", got, want)
	}
	if got, want := joinIDs(d2), ids[0]; got != want {
		t.Fatalf("d2 = %q, want %q", got, want)
	}
	if len(d3) != 0 {
		t.Fatalf("d3 = %v, want empty", d3)
	}
}

func TestLookupContextRejectsStaleImpactGeneration(t *testing.T) {
	g, ids := newCallChain(t, 2)
	BuildIndex(g)
	finish := BeginTopologyMutation(g)
	g.AddNode(&graph.Node{ID: "new", Name: "New", Kind: graph.KindFunction})
	g.AddEdge(&graph.Edge{From: "new", To: ids[1], Kind: graph.EdgeCalls, Confidence: 1})
	finish(true)
	if _, _, _, hit, _ := LookupCached(g, ids[1]); hit {
		t.Fatal("cache-only lookup accepted a superseded generation")
	}
	d1, _, _, hit, truncated := LookupContext(t.Context(), g, ids[1])
	if !hit || truncated || joinIDs(d1) != ids[0]+",new" {
		t.Fatalf("new generation: d1=%v hit=%v truncated=%v", d1, hit, truncated)
	}
}

func TestBuildIndexStampsCurrentProcessEpoch(t *testing.T) {
	g, ids := newCallChain(t, 2)
	BuildIndex(g)
	seed := g.GetNode(ids[1])
	if seed == nil {
		t.Fatal("seed node missing")
	}
	if got, _ := seed.Meta[MetaReachEpoch].(string); got != reachProcessEpoch {
		t.Fatalf("reach epoch = %q, want current process epoch %q", got, reachProcessEpoch)
	}
}
