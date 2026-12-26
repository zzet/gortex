package reach

import (
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestLookupBatchMatchesMergedSingleLookups(t *testing.T) {
	store := &impactBatchStore{Graph: graph.New()}
	for _, id := range []string{"Apply", "Check", "shared", "dispatch", "run", "main", "owner"} {
		store.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "app.go"})
	}
	store.AddBatch([]*graph.Node{
		{ID: "Policy", Name: "Policy", Kind: graph.KindType, FilePath: "types.go"},
		{ID: "Payload", Name: "Payload", Kind: graph.KindType, FilePath: "types.go"},
		{ID: "arg", Name: "p", Kind: graph.KindParam, FilePath: "app.go", Language: "go", Meta: map[string]any{"type": "Payload"}},
	}, []*graph.Edge{
		{From: "Check", To: "Apply", Kind: graph.EdgeCalls, Confidence: 1},
		{From: "shared", To: "Apply", Kind: graph.EdgeCalls, Confidence: .6},
		{From: "shared", To: "Check", Kind: graph.EdgeCalls, Confidence: 1},
		{From: "dispatch", To: "Check", Kind: graph.EdgeCalls, Confidence: 1},
		{From: "run", To: "dispatch", Kind: graph.EdgeCalls, Confidence: 1},
		{From: "main", To: "run", Kind: graph.EdgeCalls, Confidence: 1},
		{From: "Payload", To: "Policy", Kind: graph.EdgeReferences, Confidence: 1},
		{From: "arg", To: "Payload", Kind: graph.EdgeTypedAs, Origin: graph.OriginASTInferred, Confidence: .7},
		{From: "arg", To: "owner", Kind: graph.EdgeParamOf, Confidence: 1},
	})

	single := func(seed string, paths [3]string, want Status) [3][]Entry {
		t.Helper()
		d1, d2, d3, hit, status := LookupContext(t.Context(), store, seed)
		if !hit || [3]string{joinIDs(d1), joinIDs(d2), joinIDs(d3)} != paths || !reflect.DeepEqual(status, want) {
			t.Fatalf("%s: tiers=%v %v %v hit=%v status=%+v, want %v %+v", seed, d1, d2, d3, hit, status, paths, want)
		}
		return [3][]Entry{d1, d2, d3}
	}
	apply := single("Apply", [3]string{"Check,shared", "dispatch", "run"}, Status{})
	check := single("Check", [3]string{"dispatch,shared", "run", "main"}, Status{})
	wantStatus := Status{Inferred: [3][]string{1: {"owner"}}}
	policy := single("Policy", [3]string{"Payload"}, wantStatus)
	if apply[0][1].Conf != .6 || check[0][1].Conf != 1 {
		t.Fatalf("expected competing shared callers, got %v and %v", apply[0][1], check[0][1])
	}

	// Merge the paths by hand: omit the changed Check, take its shorter
	// dispatch chain, and keep Apply's edge for the equal-depth shared caller.
	want1 := []Entry{policy[0][0], check[0][0], apply[0][1]}
	batch := func(cached bool) {
		t.Helper()
		for _, ids := range [][]string{{"Apply", "Check", "Policy"}, {"Policy", "Check", "Apply"}} {
			store.scanned = 0
			d1, d2, d3, hit, status := LookupBatchContext(t.Context(), store, ids)
			if (store.scanned == 0) != cached {
				t.Fatalf("%v: scanned=%d, want cached=%t", ids, store.scanned, cached)
			}
			if !hit || !slices.Equal(d1, want1) || !slices.Equal(d2, check[1]) || !slices.Equal(d3, check[2]) || !reflect.DeepEqual(status, wantStatus) {
				t.Errorf("%v cached=%t: tiers=%v %v %v hit=%v status=%+v, want %v %v %v %+v", ids, cached, d1, d2, d3, hit, status, want1, check[1], check[2], wantStatus)
			}
		}
	}
	batch(false)
	BuildIndex(store)
	batch(true)
}

// A shared caller reached a seed by name only in one seed's published
// record and by a proven call in another's. The merged batch must keep the
// proven edge whichever record comes first, as the walked batch does.
func TestLookupBatchCachedNameMatchGivesWayToStrongerRecord(t *testing.T) {
	store := &impactBatchStore{Graph: graph.New()}
	for _, id := range []string{"left", "right", "shared"} {
		store.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindFunction, FilePath: "app.go"})
	}
	store.AddBatch(nil, []*graph.Edge{
		{From: "shared", To: "left", Kind: graph.EdgeCalls},
		{From: "shared", To: "right", Kind: graph.EdgeCalls, Confidence: 0.9},
	})
	want := []Entry{{ID: "shared", Conf: 0.9, Label: "EXTRACTED"}}
	check := func(cached bool) {
		t.Helper()
		for _, ids := range [][]string{{"left", "right"}, {"right", "left"}} {
			d1, _, _, hit, status := LookupBatchContext(t.Context(), store, ids)
			if !hit || status.Incomplete() || !slices.Equal(d1, want) {
				t.Errorf("%v cached=%t: d1=%v hit=%v status=%+v, want %v", ids, cached, d1, hit, status, want)
			}
		}
	}
	check(false)
	BuildIndex(store)
	check(true)
}
