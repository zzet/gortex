package store_sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// The coupling read visits the store in pages. Whatever their size, and with
// edges of other generations or gaps between the ids, it reports each pair the
// base generation's edges join once, and nothing else.
func TestRepoCouplingPairsAreTheSameForEveryPageSize(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	node := func(repo, name string) *graph.Node {
		return &graph.Node{ID: repo + "/f.go::" + name, Kind: graph.KindFunction, Name: name, FilePath: repo + "/f.go", RepoPrefix: repo}
	}
	call := func(from, to string) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, Confidence: 1}
	}
	var nodes []*graph.Node
	for _, repo := range []string{"a", "b", "c", "d"} {
		nodes = append(nodes, node(repo, "F"), node(repo, "G"))
	}
	hub, leaf := "dep::x::Hub", "dep::x::Leaf"
	nodes = append(nodes, &graph.Node{ID: hub, Kind: graph.KindFunction, Name: "Hub"}, &graph.Node{ID: leaf, Kind: graph.KindFunction, Name: "Leaf"})
	store.AddBatch(nodes, []*graph.Edge{
		call("a/f.go::F", "a/f.go::G"), call("a/f.go::F", "b/f.go::F"), call("d/f.go::F", "d/f.go::G"),
	})
	store.AtGeneration(7).AddBatch([]*graph.Node{node("a", "F"), node("d", "F")}, []*graph.Edge{call("a/f.go::F", "d/f.go::F")})
	store.AddBatch(nil, []*graph.Edge{
		call("a/f.go::G", "b/f.go::G"), call("c/f.go::F", hub), call(hub, "b/f.go::F"), call("d/f.go::F", leaf),
	})

	// d only reaches a node without edges of its own, so it joins nothing.
	want := []string{"[ b]", "[a b]", "[c ]"}
	for _, size := range []int{1, 2, 3, 7, 8, repoCouplingPageEdges} {
		pairs, err := store.repoCouplingPairsPaged(context.Background(), size)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, pair := range pairs {
			got = append(got, fmt.Sprint(pair))
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("pairs read in pages of %d edges = %v, want %v", size, got, want)
		}
	}
}
