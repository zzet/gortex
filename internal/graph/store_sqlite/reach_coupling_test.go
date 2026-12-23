package store_sqlite

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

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
	for _, size := range []int{1, 2, 3, 7, 8, repoCouplingPageRows} {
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
			t.Fatalf("pairs read in pages of %d rows = %v, want %v", size, got, want)
		}
	}
}

// The read against the definition of a pair, on random graphs with nodes nobody
// owns and targets that are no nodes.
func TestRepoCouplingPairsMatchTheirDefinition(t *testing.T) {
	for seed := range uint64(20) {
		random := rand.New(rand.NewPCG(seed, 1))
		store, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
		require.NoError(t, err)
		repoOf := map[string]string{}
		var nodes []*graph.Node
		var ids []string
		for i := range 24 {
			repo := []string{"a", "b", "c", "d", ""}[random.IntN(5)]
			id := fmt.Sprintf("%s/f.go::N%d", repo, i)
			if repo == "" {
				id = fmt.Sprintf("dep::x::N%d", i)
			}
			ids, repoOf[id] = append(ids, id), repo
			nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction, Name: fmt.Sprintf("N%d", i), RepoPrefix: repo})
		}
		ids = append(ids, "unresolved::X", "a::unresolved::Y")
		var edges []*graph.Edge
		hasEdges := map[string]bool{}
		for range 12 {
			from, to := ids[random.IntN(24)], ids[random.IntN(len(ids))]
			hasEdges[from] = true
			edges = append(edges, &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, Confidence: 1})
		}
		store.AddBatch(nodes, edges)
		want := map[[2]string]bool{}
		for _, e := range edges {
			target, isNode := repoOf[e.To]
			if source := repoOf[e.From]; isNode && source != target && (target != "" || hasEdges[e.To]) {
				want[[2]string{source, target}] = true
			}
		}
		for _, size := range []int{1, 5, repoCouplingPageRows} {
			pairs, err := store.repoCouplingPairsPaged(t.Context(), size)
			require.NoError(t, err)
			got := map[[2]string]bool{}
			for _, pair := range pairs {
				got[pair] = true
			}
			require.Equal(t, want, got, "seed %d, pages of %d rows", seed, size)
			require.Len(t, pairs, len(got), "a pair twice")
		}
		require.NoError(t, store.Close())
	}
}

// Each page starts where the last one ended, and the symbols of the edges come
// from the index alone.
func TestRepoCouplingPairsPlanLock(t *testing.T) {
	s := newPlanLockFixture(t)
	for query, want := range map[string][]string{
		symbolReposSQL:   {"SEARCH n USING INDEX nodes_by_generation (view_gen=? AND id>?)", "SEARCH s USING COVERING INDEX"},
		joinedSymbolsSQL: {"SEARCH edges USING COVERING INDEX edges_by_from_to (view_gen=? AND (from_key,to_key)>(?,?))"},
	} {
		args := []any{0, "", 10}
		if query == joinedSymbolsSQL {
			args = []any{0, 0, 0, 10}
		}
		plan := strings.Join(explainQueryPlanArgs(t, s, query, args...), "\n")
		for _, step := range want {
			require.Contains(t, plan, step, plan)
		}
		require.NotContains(t, plan, "TEMP B-TREE", plan)
	}
}
