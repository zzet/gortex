package resolver

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestResolveFieldRefCountsLayerBelowGoFields pins the layer-build form of the
// same-directory field fallback: a same-named Go field in the layer below
// makes the single candidate the layer's pass carried ambiguous, unless the
// lower row is in another folder, its path was superseded, it is the same
// declaration, or it is not repository-source Go. The layer below is read in
// one batched prefetch before resolveFieldRef runs.
func TestResolveFieldRefCountsLayerBelowGoFields(t *testing.T) {
	local := &graph.Node{
		ID: "src/one.go::One.ID", Name: "ID", Kind: graph.KindField,
		FilePath: "src/one.go", Language: "go", Meta: map[string]any{"receiver": "One"},
	}
	caller := &graph.Node{ID: "src/use.go::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.go", Language: "go"}
	field := func(id, file, language, receiver string) *graph.Node {
		return &graph.Node{
			ID: id, Name: "ID", Kind: graph.KindField,
			FilePath: file, Language: language, Meta: map[string]any{"receiver": receiver},
		}
	}
	baseField := field("src/two.go::Two.ID", "src/two.go", "go", "Two")

	for _, tc := range []struct {
		name     string
		below    []*graph.Node
		excluded map[string]struct{}
		receiver string
		resolved bool
		target   string
	}{
		{
			name:  "same-directory base field refuses the local candidate",
			below: []*graph.Node{baseField}, resolved: true, target: "unresolved::*.ID",
		},
		{
			name:     "base field in another directory does not count",
			below:    []*graph.Node{field("other/two.go::Two.ID", "other/two.go", "go", "Two")},
			resolved: true, target: local.ID,
		},
		{
			name:     "superseded base path does not count",
			below:    []*graph.Node{baseField},
			excluded: map[string]struct{}{"src/two.go": {}},
			resolved: true, target: local.ID,
		},
		{
			name:     "base copy of the local declaration does not double count",
			below:    []*graph.Node{local},
			resolved: true, target: local.ID,
		},
		{
			name:     "non-Go base field does not count",
			below:    []*graph.Node{field("src/two.ts::Two.ID", "src/two.ts", "typescript", "Two")},
			resolved: true, target: local.ID,
		},
		{
			name:     "known receiver still defers to method resolution",
			below:    []*graph.Node{baseField},
			receiver: "Two",
			resolved: false, target: "unresolved::*.ID",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddBatch([]*graph.Node{local, caller}, nil)
			g.AddEdge(&graph.Edge{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath})
			r := New(g)
			calls := 0
			r.SetLowerLayerFieldLookup("", func(_ context.Context, names []string) (map[string][]*graph.Node, error) {
				calls++
				if !reflect.DeepEqual(names, []string{"ID"}) {
					t.Fatalf("prefetch names = %v, want [ID]", names)
				}
				return map[string][]*graph.Node{"ID": tc.below}, nil
			}, tc.excluded)
			r.prefetchLowerLayerFields(context.Background())
			if calls != 1 {
				t.Fatalf("lower-layer prefetch calls = %d, want 1", calls)
			}
			edge := &graph.Edge{
				From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath,
				Meta: map[string]any{"receiver_type": tc.receiver},
			}
			if tc.receiver == "" {
				delete(edge.Meta, "receiver_type")
			}
			stats := &ResolveStats{}
			got := r.resolveFieldRef(edge, "ID", stats)
			if got != tc.resolved {
				t.Fatalf("resolveFieldRef = %v, want %v (target %q, stats %+v)", got, tc.resolved, edge.To, stats)
			}
			if edge.To != tc.target {
				t.Fatalf("target = %q, want %q", edge.To, tc.target)
			}
		})
	}
}

func TestResolveFieldRefLowerLayerPrefetchBatchesDistinctNames(t *testing.T) {
	local := &graph.Node{
		ID: "src/one.go::One.ID", Name: "ID", Kind: graph.KindField,
		FilePath: "src/one.go", Language: "go", Meta: map[string]any{"receiver": "One"},
	}
	caller := &graph.Node{ID: "src/use.go::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.go", Language: "go"}
	g := graph.New()
	g.AddBatch([]*graph.Node{local, caller}, nil)
	for _, edge := range []*graph.Edge{
		{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath},
		{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeWrites, FilePath: caller.FilePath},
		{From: caller.ID, To: "unresolved::*.Name", Kind: graph.EdgeWrites, FilePath: caller.FilePath},
		{From: caller.ID, To: "unresolved::*.Ignored", Kind: graph.EdgeCalls, FilePath: caller.FilePath},
		{From: caller.ID, To: "unresolved::import::IgnoredImport", Kind: graph.EdgeReads, FilePath: caller.FilePath},
		{From: caller.ID, To: "unresolved::*.IgnoredCSharp", Kind: graph.EdgeReads, FilePath: "src/use.cs"},
		{From: caller.ID, To: "unresolved::*.IgnoredPHP", Kind: graph.EdgeWrites, FilePath: "src/use.php"},
	} {
		g.AddEdge(edge)
	}
	r := New(g)
	var gotNames []string
	calls := 0
	r.SetLowerLayerFieldLookup("", func(_ context.Context, names []string) (map[string][]*graph.Node, error) {
		calls++
		gotNames = append([]string(nil), names...)
		return map[string][]*graph.Node{}, nil
	}, nil)
	r.prefetchLowerLayerFields(context.Background())
	if calls != 1 || !reflect.DeepEqual(gotNames, []string{"ID", "Name"}) {
		t.Fatalf("prefetch calls=%d names=%v, want one call for [ID Name]", calls, gotNames)
	}
	edge := &graph.Edge{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath}
	stats := &ResolveStats{}
	if !r.resolveFieldRef(edge, "ID", stats) || edge.To != local.ID || edge.Confidence != 0.6 || stats.Resolved != 1 {
		t.Fatalf("single-field fallback = target %q confidence %v stats %+v, want %s at 0.6", edge.To, edge.Confidence, stats, local.ID)
	}
	if calls != 1 {
		t.Fatalf("lower-layer prefetch calls after resolve = %d, want 1", calls)
	}
}

func TestResolveFieldRefLowerLayerLookupFailureStaysUnresolved(t *testing.T) {
	local := &graph.Node{
		ID: "src/one.go::One.ID", Name: "ID", Kind: graph.KindField,
		FilePath: "src/one.go", Language: "go", Meta: map[string]any{"receiver": "One"},
	}
	caller := &graph.Node{ID: "src/use.go::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.go", Language: "go"}
	g := graph.New()
	g.AddBatch([]*graph.Node{local, caller}, nil)
	g.AddEdge(&graph.Edge{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath})
	r := New(g)
	r.SetLowerLayerFieldLookup("", func(context.Context, []string) (map[string][]*graph.Node, error) {
		return nil, errors.New("layer below unavailable")
	}, nil)
	r.prefetchLowerLayerFields(context.Background())
	if r.LayerFieldLookupCapHit() {
		t.Fatal("failed lookup reported a cap hit")
	}
	edge := &graph.Edge{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath}
	stats := &ResolveStats{}
	if !r.resolveFieldRef(edge, "ID", stats) || edge.To != "unresolved::*.ID" || stats.Unresolved != 1 || stats.Resolved != 0 {
		t.Fatalf("failed lookup = target %q stats %+v, want unresolved and counted", edge.To, stats)
	}
}

func TestResolveFieldRefLowerLayerNonGoFieldBindsOnFailedLookup(t *testing.T) {
	local := &graph.Node{
		ID: "src/one.cs::One.ID", Name: "ID", Kind: graph.KindField,
		FilePath: "src/one.cs", Language: "csharp", Meta: map[string]any{"receiver": "One"},
	}
	caller := &graph.Node{ID: "src/use.cs::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.cs", Language: "csharp"}
	goCaller := &graph.Node{ID: "src/use.go::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.go", Language: "go"}
	g := graph.New()
	g.AddBatch([]*graph.Node{local, caller, goCaller}, nil)
	g.AddEdge(&graph.Edge{From: goCaller.ID, To: "unresolved::*.GoName", Kind: graph.EdgeReads, FilePath: goCaller.FilePath})
	r := New(g)
	lookupCalls := 0
	r.SetLowerLayerFieldLookup("", func(context.Context, []string) (map[string][]*graph.Node, error) {
		lookupCalls++
		return nil, errors.New("layer below unavailable")
	}, nil)
	r.prefetchLowerLayerFields(context.Background())
	if lookupCalls != 1 {
		t.Fatalf("failed prefetch lookup calls = %d, want 1", lookupCalls)
	}
	edge := &graph.Edge{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath}
	stats := &ResolveStats{}
	if !r.resolveFieldRef(edge, "ID", stats) || edge.To != local.ID || edge.Confidence != 0.6 || stats.Resolved != 1 || stats.Unresolved != 0 {
		t.Fatalf("non-Go fallback = target %q confidence %v stats %+v, want %s at 0.6", edge.To, edge.Confidence, stats, local.ID)
	}
}

func TestCollectLowerLayerFieldNamesSkipsNonGoEdges(t *testing.T) {
	caller := &graph.Node{ID: "src/use.cs::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.cs", Language: "csharp"}
	g := graph.New()
	g.AddBatch([]*graph.Node{caller}, nil)
	for _, edge := range []*graph.Edge{
		{From: caller.ID, To: "unresolved::*.IgnoredCS", Kind: graph.EdgeReads, FilePath: "src/use.cs"},
		{From: caller.ID, To: "unresolved::*.IgnoredPHP", Kind: graph.EdgeWrites, FilePath: "src/use.php"},
		{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: "src/use.go"},
	} {
		g.AddEdge(edge)
	}
	names, ok := collectLowerLayerFieldNames(g, 1)
	if !ok || !reflect.DeepEqual(names, []string{"ID"}) {
		t.Fatalf("collected names = %v ok=%v, want [ID] true", names, ok)
	}
}

func TestResolveFieldRefLowerLayerPrefetchCapStaysUnresolved(t *testing.T) {
	local := &graph.Node{
		ID: "src/one.go::One.A", Name: "A", Kind: graph.KindField,
		FilePath: "src/one.go", Language: "go", Meta: map[string]any{"receiver": "One"},
	}
	caller := &graph.Node{ID: "src/use.go::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "src/use.go", Language: "go"}
	g := graph.New()
	g.AddBatch([]*graph.Node{local, caller}, nil)
	for _, name := range []string{"A", "B"} {
		g.AddEdge(&graph.Edge{From: caller.ID, To: "unresolved::*." + name, Kind: graph.EdgeReads, FilePath: caller.FilePath})
	}
	r := New(g)
	calls := 0
	r.SetLowerLayerFieldLookup("", func(context.Context, []string) (map[string][]*graph.Node, error) {
		calls++
		return map[string][]*graph.Node{}, nil
	}, nil)
	r.prefetchLowerLayerFieldsWithLimit(context.Background(), 1)
	if calls != 0 {
		t.Fatalf("capped prefetch lookup calls = %d, want 0", calls)
	}
	if !r.LayerFieldLookupCapHit() {
		t.Fatal("capped prefetch did not report a cap hit")
	}
	edge := &graph.Edge{From: caller.ID, To: "unresolved::*.A", Kind: graph.EdgeReads, FilePath: caller.FilePath}
	stats := &ResolveStats{}
	if !r.resolveFieldRef(edge, "A", stats) || edge.To != "unresolved::*.A" || stats.Unresolved != 1 || stats.Resolved != 0 {
		t.Fatalf("capped prefetch = target %q stats %+v, want unresolved and counted", edge.To, stats)
	}
	r.prefetchLowerLayerFieldsWithLimit(context.Background(), 2)
	if calls != 1 || r.LayerFieldLookupCapHit() {
		t.Fatalf("uncapped prefetch calls=%d cap_hit=%v, want 1 and false", calls, r.LayerFieldLookupCapHit())
	}
	edge = &graph.Edge{From: caller.ID, To: "unresolved::*.A", Kind: graph.EdgeReads, FilePath: caller.FilePath}
	stats = &ResolveStats{}
	if !r.resolveFieldRef(edge, "A", stats) || edge.To != local.ID || edge.Confidence != 0.6 || stats.Resolved != 1 {
		t.Fatalf("uncapped prefetch = target %q confidence %v stats %+v, want %s at 0.6", edge.To, edge.Confidence, stats, local.ID)
	}
}

func TestResolveFieldRefLowerLayerSkipsNonRepoAndAttributedRows(t *testing.T) {
	lightField := func(id, file string) *graph.Node {
		return &graph.Node{ID: id, Name: "ID", Kind: graph.KindField, FilePath: file}
	}
	local := lightField("use.go::One.ID", "use.go")
	local.Language = "go"
	caller := &graph.Node{ID: "use.go::caller", Name: "caller", Kind: graph.KindFunction, FilePath: "use.go", Language: "go"}
	nonRepoRows := []*graph.Node{
		lightField("external::go:flag::Flag.ID", "external::go:flag"),
		// This path passes the .go suffix check; only the repository-source
		// check drops it.
		lightField("external::go:flag.go::Flag.ID", "external::go:flag.go"),
		lightField("stdlib::fmt::ID", "fmt.go"),
		lightField("dep::example.com/x::ID", "dep.go"),
		lightField("external-call::npm:x", "call.go"),
		lightField("src/other.ts::Other.ID", "src/other.ts"),
	}
	for _, tc := range []struct {
		name   string
		below  []*graph.Node
		target string
	}{
		{
			name:   "non-repository and attributed rows do not count",
			below:  nonRepoRows,
			target: local.ID,
		},
		{
			name:   "one repository-source Go field still makes it ambiguous",
			below:  append(append([]*graph.Node(nil), nonRepoRows...), lightField("two.go::Two.ID", "two.go")),
			target: "unresolved::*.ID",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddBatch([]*graph.Node{local, caller}, nil)
			g.AddEdge(&graph.Edge{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath})
			r := New(g)
			r.SetLowerLayerFieldLookup("", func(context.Context, []string) (map[string][]*graph.Node, error) {
				return map[string][]*graph.Node{"ID": tc.below}, nil
			}, nil)
			r.prefetchLowerLayerFields(context.Background())
			edge := &graph.Edge{From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath}
			stats := &ResolveStats{}
			if !r.resolveFieldRef(edge, "ID", stats) || edge.To != tc.target {
				t.Fatalf("resolveFieldRef target = %q, want %q (stats %+v)", edge.To, tc.target, stats)
			}
		})
	}
}
