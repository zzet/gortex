package resolver

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestResolveFieldRefCountsLayerBelowGoFields pins the layer-build form of the
// same-directory field fallback: a same-named Go field in the layer below
// makes the single candidate the layer's pass carried ambiguous, unless the
// lower row is in another folder, its path was superseded, or it is the same
// declaration. The lower-layer read is cached per name.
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
			r := New(g)
			r.SetLowerLayerFieldLookup(func(_, name string) []*graph.Node {
				if name != "ID" {
					return nil
				}
				return tc.below
			}, tc.excluded)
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

	t.Run("lower-layer lookup is cached per field name", func(t *testing.T) {
		g := graph.New()
		g.AddBatch([]*graph.Node{local, caller}, nil)
		r := New(g)
		calls := 0
		r.SetLowerLayerFieldLookup(func(_, name string) []*graph.Node {
			calls++
			return []*graph.Node{baseField}
		}, nil)
		for range 2 {
			edge := &graph.Edge{
				From: caller.ID, To: "unresolved::*.ID", Kind: graph.EdgeReads, FilePath: caller.FilePath,
			}
			r.resolveFieldRef(edge, "ID", &ResolveStats{})
		}
		if calls != 1 {
			t.Fatalf("lower-layer lookups = %d, want 1", calls)
		}
	})
}
