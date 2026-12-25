package store_sqlite_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestRemoveEdgesExactPreservesSameEndpointSibling(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "remove-exact.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.AddBatch([]*graph.Node{
		{ID: "caller", Kind: graph.KindFunction, Name: "caller"},
		{ID: "target", Kind: graph.KindFunction, Name: "target"},
	}, []*graph.Edge{
		{From: "caller", To: "target", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 10},
		{From: "caller", To: "target", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 20},
	})

	edges := store.GetOutEdges("caller")
	var remove *graph.Edge
	for _, edge := range edges {
		if edge.Line == 10 {
			remove = edge
		}
	}
	if remove == nil {
		t.Fatal("line-10 edge missing")
	}
	if got := graph.RemoveEdgesExact(store, []*graph.Edge{remove, remove}); got != 1 {
		t.Fatalf("removed = %d, want 1 exact deduplicated identity", got)
	}
	remaining := store.GetOutEdges("caller")
	if len(remaining) != 1 || remaining[0].Line != 20 {
		t.Fatalf("remaining edges = %#v, want only line 20 sibling", remaining)
	}
}

// Resolution never binds to or through an edge whose source is no node, so
// removing one is fully described by the file that recorded it.
func TestRemoveEdgesExactReceipt(t *testing.T) {
	const file = "repo/a.go"
	detached := &graph.Edge{From: "unresolved::X", To: "repo/a.go::A", Kind: graph.EdgeValueFlow, FilePath: file, Line: 3}
	stub := &graph.Edge{From: "stdlib::os::Getenv", To: "repo/a.go::A", Kind: graph.EdgeArgOf, FilePath: file, Line: 4}
	owned := &graph.Edge{From: "repo/a.go::A", To: "repo/b.go::B", Kind: graph.EdgeCalls, FilePath: file, Line: 5}
	extends := &graph.Edge{From: "repo/a.go::Int", To: "repo/b.go::B", Kind: graph.EdgeExtends, FilePath: file, Line: 6}
	source := &graph.Node{ID: "repo/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: file}
	for name, tc := range map[string]struct {
		remove   []*graph.Edge
		complete bool
	}{
		"detached": {[]*graph.Edge{detached, stub}, true},
		"owned":    {[]*graph.Edge{owned}, false},
		"mixed":    {[]*graph.Edge{detached, owned}, false},
		"extended": {[]*graph.Edge{detached, extends}, true},
		"beside":   {[]*graph.Edge{extends, owned}, false},
	} {
		t.Run(name, func(t *testing.T) {
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			store.AddBatch([]*graph.Node{source}, []*graph.Edge{detached, stub, owned, extends})
			token := store.BeginMutationReceipt()
			if removed := store.RemoveEdgesExact(tc.remove); removed != len(tc.remove) {
				t.Fatalf("removed %d, want %d", removed, len(tc.remove))
			}
			receipt := store.EndMutationReceipt(token)
			if receipt.Complete != tc.complete {
				t.Fatalf("complete = %v (%s), want %v", receipt.Complete, receipt.IncompleteReason, tc.complete)
			}
			if tc.complete && (receipt.ResolutionRelevant || !slices.Contains(receipt.ChangedFiles, file)) {
				t.Fatalf("receipt = %+v, want only %s changed", receipt, file)
			}
		})
	}
}
