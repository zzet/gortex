package store_sqlite

import (
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestSmallGraphLookupsKeepViewGeneration(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	view := store.AtGeneration(1)
	seed := func(s *Store, name, target string) {
		t.Helper()
		err := s.AddBatchChecked([]*graph.Node{
			{ID: "caller", Kind: graph.KindFunction, Name: name, FilePath: "a.go"},
			{ID: target, Kind: graph.KindFunction, Name: target, FilePath: "b.go"},
		}, []*graph.Edge{{From: "caller", To: target, Kind: graph.EdgeCalls, FilePath: "a.go"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	seed(store, "base", "base-target")
	seed(view, "view", "view-target")

	for _, tc := range []struct {
		store   *Store
		name    string
		target  string
		foreign string
	}{
		{store: store, name: "base", target: "base-target", foreign: "view-target"},
		{store: view, name: "view", target: "view-target", foreign: "base-target"},
	} {
		nodes := tc.store.GetFileNodesByPaths([]string{"a.go"})["a.go"]
		if len(nodes) != 1 || nodes[0].Name != tc.name {
			t.Fatalf("%s: singleton file lookup returned %v", tc.name, nodes)
		}
		out := tc.store.GetOutEdgesByNodeIDs([]string{"caller", "caller", "", "absent"})
		if edges := out["caller"]; len(out) != 1 || len(edges) != 1 || edges[0].To != tc.target {
			t.Fatalf("%s: outgoing lookup returned %v", tc.name, out)
		}
		in := tc.store.GetInEdgesByNodeIDs([]string{tc.target, tc.foreign})
		if edges := in[tc.target]; len(in) != 1 || len(edges) != 1 || edges[0].From != "caller" {
			t.Fatalf("%s: incoming lookup returned %v", tc.name, in)
		}
	}
}

func TestGetFileNodesByPathsGroupsAndDedupes(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "file-nodes.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	store.AddBatch([]*graph.Node{
		{ID: "a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "a.go"},
		{ID: "a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "a.go"},
		{ID: "b.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "b.go"},
		{ID: "c.go::C", Kind: graph.KindFunction, Name: "C", FilePath: "c.go"},
	}, nil)

	got := store.GetFileNodesByPaths([]string{"a.go", "b.go", "a.go", "", "missing.go"})
	if len(got["a.go"]) != 2 || len(got["b.go"]) != 1 {
		t.Fatalf("group sizes = a:%d b:%d, want 2/1", len(got["a.go"]), len(got["b.go"]))
	}
	if _, present := got["c.go"]; present {
		t.Fatal("unrequested c.go bucket returned")
	}
	if _, present := got["missing.go"]; present {
		t.Fatal("missing path must be absent")
	}
}
