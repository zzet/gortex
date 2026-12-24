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

func couplingNode(repo, name string) *graph.Node {
	return &graph.Node{ID: repo + "/f.go::" + name, Kind: graph.KindFunction, Name: name, FilePath: repo + "/f.go", RepoPrefix: repo}
}

func couplingLink(from, to string) *graph.Edge {
	return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, Confidence: 1}
}

func couplingStore(t *testing.T, nodes []*graph.Node, edges ...*graph.Edge) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.AddBatch(nodes, edges)
	return store
}

// joinedRepos is read's pairs, sorted.
func joinedRepos(t *testing.T, read func() ([][2]string, error)) []string {
	t.Helper()
	pairs, err := read()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, pair := range pairs {
		got = append(got, fmt.Sprint(pair))
	}
	slices.Sort(got)
	return got
}

// The read of the links at some files and that of the whole store report the
// repositories the links join, whatever the IDs of their ends look like.
func TestRepoCouplingReadsReportEveryPair(t *testing.T) {
	owned := func(id, repo string) *graph.Node {
		return &graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: repo + "/go.mod", RepoPrefix: repo}
	}
	shared := func(id string) *graph.Node { return &graph.Node{ID: id, Kind: graph.KindFunction, Name: id} }
	for _, tc := range []struct {
		name  string
		nodes []*graph.Node
		edges []*graph.Edge
		file  string
		want  []string
	}{
		{
			name:  "a link into another repository",
			nodes: []*graph.Node{couplingNode("a", "F"), couplingNode("a", "G"), couplingNode("b", "F")},
			edges: []*graph.Edge{couplingLink("a/f.go::F", "a/f.go::G"), couplingLink("a/f.go::F", "b/f.go::F")},
			file:  "a/f.go",
			want:  []string{"[a b]"},
		},
		{
			name:  "the first link of a node no repository owns",
			nodes: []*graph.Node{couplingNode("b", "F"), couplingNode("c", "F"), shared("dep::x/y::Hub")},
			edges: []*graph.Edge{couplingLink("c/f.go::F", "dep::x/y::Hub"), couplingLink("dep::x/y::Hub", "b/f.go::F")},
			file:  "b/f.go",
			want:  []string{"[ b]", "[c ]"},
		},
		{
			name:  "a node no repository owns that has no links of its own",
			nodes: []*graph.Node{couplingNode("a", "F"), couplingNode("b", "F"), shared("dep::x/y::Leaf")},
			edges: []*graph.Edge{couplingLink("a/f.go::F", "dep::x/y::Leaf")},
			file:  "a/f.go",
		},
		{
			name:  "IDs that share a namespace",
			nodes: []*graph.Node{owned("dep::host/x", "a"), owned("dep::host/y", "b")},
			edges: []*graph.Edge{couplingLink("dep::host/x", "dep::host/y")},
			file:  "a/go.mod",
			want:  []string{"[a b]"},
		},
		{
			name:  "names that share the part before a slash",
			nodes: []*graph.Node{couplingNode("team/api", "F"), couplingNode("team/web", "F")},
			edges: []*graph.Edge{couplingLink("team/api/f.go::F", "team/web/f.go::F")},
			file:  "team/api/f.go",
			want:  []string{"[team/api team/web]"},
		},
		{
			name:  "a name that starts with another",
			nodes: []*graph.Node{couplingNode("team", "F"), couplingNode("team/store", "F")},
			edges: []*graph.Edge{couplingLink("team/f.go::F", "team/store/f.go::F")},
			file:  "team/f.go",
			want:  []string{"[team team/store]"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := couplingStore(t, tc.nodes, tc.edges...)
			if got := joinedRepos(t, func() ([][2]string, error) { return store.RepoCouplingPairsForFiles(t.Context(), []string{tc.file}) }); !slices.Equal(got, tc.want) {
				t.Fatalf("pairs at %s = %v, want %v", tc.file, got, tc.want)
			}
			joins := func() ([][2]string, error) {
				pairs, err := store.RepoCouplingPairs(t.Context())
				return slices.DeleteFunc(pairs, func(pair [2]string) bool { return pair[0] == pair[1] }), err
			}
			if got := joinedRepos(t, joins); !slices.Equal(got, tc.want) {
				t.Fatalf("pairs of the whole store = %v, want %v", got, tc.want)
			}
		})
	}
}

// The links of the only repository of a store are not read. It is reported as
// joined with the nodes that no repository owns, although nothing joins them here.
func TestRepoCouplingOfTheOnlyRepositoryIsAssumed(t *testing.T) {
	store := couplingStore(t, []*graph.Node{couplingNode("a", "F"), couplingNode("a", "G")}, couplingLink("a/f.go::F", "a/f.go::G"))
	got := joinedRepos(t, func() ([][2]string, error) { return store.RepoCouplingPairs(t.Context()) })
	if want := []string{"[a ]", "[a a]"}; !slices.Equal(got, want) {
		t.Fatalf("pairs of a store with one repository = %v, want %v", got, want)
	}
}

// The IDs of a link's ends say that it stays inside one repository, and its
// nodes are not looked up: the wrong owner planted in one of them would turn up
// as a pair. Once a repository's name contains a slash, the IDs no longer say
// it, and the next read looks the nodes up.
func TestRepoCouplingPairsForFilesSkipsARepositorysOwnLinks(t *testing.T) {
	planted := couplingNode("a", "G")
	planted.RepoPrefix = "planted"
	store := couplingStore(t, []*graph.Node{couplingNode("a", "F"), planted}, couplingLink("a/f.go::F", "a/f.go::G"))
	read := func() ([][2]string, error) {
		return store.RepoCouplingPairsForFiles(t.Context(), []string{"a/f.go"})
	}
	if got := joinedRepos(t, read); got != nil {
		t.Fatalf("pairs of a repository's own link = %v, want none: its nodes were looked up", got)
	}

	store.AddBatch([]*graph.Node{couplingNode("team/api", "F")}, nil)
	if got, want := joinedRepos(t, read), []string{"[a planted]"}; !slices.Equal(got, want) {
		t.Fatalf("pairs once a repository is named team/api = %v, want %v: its nodes were not looked up", got, want)
	}
}

// Two parts of the result need the links at the files. They are read from the
// edges table once.
func TestRepoCouplingPairsForFilesReadsEachLinkOnce(t *testing.T) {
	store := couplingStore(t, []*graph.Node{couplingNode("a", "F")})
	plan := explainQueryPlanArgs(t, store, repoCouplingPairsForFilesSQL, "[]", 0, "[]", "[]", 0, 0, 0)
	reads := 0
	for _, step := range plan {
		if strings.HasPrefix(step, "SEARCH e USING INTEGER PRIMARY KEY") {
			reads++
		}
	}
	if reads != 1 {
		t.Fatalf("the links at the files are read %d times, want once:\n%s", reads, strings.Join(plan, "\n"))
	}
}

// The read of a save's files must not depend on what the planner believes about
// the size of the store, nor on the order in which the indexes were made. Where it
// was free to choose an index, it read every edge of the store for each node that no
// repository owns, with the statistics that a nearly empty store got when it was
// measured. They stay as they are while the store grows.
func TestRepoCouplingPlansHoldForAnyStatistics(t *testing.T) {
	check := func(t *testing.T, store *Store) {
		files := `["a/f0.go"]`
		plan := explainQueryPlanArgs(t, store, repoCouplingPairsForFilesSQL, files, 0, files, files, 0, 0, 0)
		assertNoGenerationWalk(t, "files", plan, "n", "e", "nf", "nt", "o", "i", "ni")
	}
	for _, size := range []int{0, 8, 20, 50, 600} {
		t.Run(fmt.Sprintf("measured with %d nodes", size), func(t *testing.T) {
			id := func(i int) string { return fmt.Sprintf("a/f%d.go::F%d", i%size/4, i%size) }
			var nodes []*graph.Node
			var edges []*graph.Edge
			for i := range size {
				file := fmt.Sprintf("a/f%d.go", i/4)
				nodes = append(nodes, &graph.Node{ID: id(i), Kind: graph.KindFunction, Name: fmt.Sprint("F", i), FilePath: file, RepoPrefix: "a"})
				for line := 1; line <= 3; line++ {
					edges = append(edges, &graph.Edge{From: id(i), To: id(i + line), Kind: graph.EdgeCalls, FilePath: file, Line: line, Confidence: 1})
				}
			}
			inBothIndexOrders(t, nodes, edges, func(t *testing.T, store *Store, bulk bool) {
				if size > 0 && !bulk { // a bulk load measures at its end
					store.writeMu.Lock()
					err := store.refreshPlannerStatsLocked(t.Context())
					store.writeMu.Unlock()
					require.NoError(t, err)
				}
				// Open connections keep the statistics they started with.
				recycleStatsReadPool(store.db, store.writerDB)
				check(t, store)
			})
		})
	}
	t.Run("measured with a large project", func(t *testing.T) {
		inBothIndexOrders(t, []*graph.Node{couplingNode("a", "F")}, nil, func(t *testing.T, store *Store, _ bool) {
			setPlannerStats(t, store, map[string]string{
				"edges_by_from_line_kind": "2700000 1001 20 4 4 1 1", "edges_by_generation": "2700000 1001", "edges_by_kind": "2700000 1001 501",
				"nodes_by_file": "367807 41 41", "nodes_by_generation": "367807 1001 1",
			})
			check(t, store)
		})
	})
}

// The coupling read visits the store in pages. Whatever their size, and with
// edges of other generations or gaps between the ids, it reports each pair the
// base generation's edges join once, each repository with itself, and nothing
// else.
func TestRepoCouplingPairsAreTheSameForEveryPageSize(t *testing.T) {
	node, call := couplingNode, couplingLink
	var nodes []*graph.Node
	for _, repo := range []string{"a", "b", "c", "d"} {
		nodes = append(nodes, node(repo, "F"), node(repo, "G"))
	}
	hub, leaf := "dep::x::Hub", "dep::x::Leaf"
	nodes = append(nodes, &graph.Node{ID: hub, Kind: graph.KindFunction, Name: "Hub"}, &graph.Node{ID: leaf, Kind: graph.KindFunction, Name: "Leaf"})
	store := couplingStore(t, nodes, call("a/f.go::F", "a/f.go::G"), call("a/f.go::F", "b/f.go::F"), call("d/f.go::F", "d/f.go::G"))
	store.AtGeneration(7).AddBatch([]*graph.Node{node("a", "F"), node("d", "F")}, []*graph.Edge{call("a/f.go::F", "d/f.go::F")})
	store.AddBatch(nil, []*graph.Edge{
		call("a/f.go::G", "b/f.go::G"), call("c/f.go::F", hub), call(hub, "b/f.go::F"), call("d/f.go::F", leaf),
	})

	// d only reaches a node without edges of its own, so it joins nothing.
	want := []string{"[ b]", "[a a]", "[a b]", "[b b]", "[c ]", "[c c]", "[d d]"}
	for _, size := range []int{1, 2, 3, 7, 8, repoCouplingPageRows} {
		got := joinedRepos(t, func() ([][2]string, error) { return store.repoCouplingPairsPaged(context.Background(), size) })
		if !slices.Equal(got, want) {
			t.Fatalf("pairs read in pages of %d rows = %v, want %v", size, got, want)
		}
	}
}

// The read against the definition of a pair, on random graphs with nodes nobody
// owns and targets that are no nodes. Each repository is paired with itself, too.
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
		for _, repo := range repoOf {
			if repo != "" {
				want[[2]string{repo, repo}] = true
			}
		}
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
