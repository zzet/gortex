package store_sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func previewFixture(t *testing.T) *Store {
	t.Helper()
	s := openCatalogStore(t)
	s.AddBatch([]*graph.Node{
		{ID: "a/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "a/a.go", RepoPrefix: "a"},
		{ID: "a/b.go::B", Name: "B", Kind: graph.KindMethod, FilePath: "a/b.go", RepoPrefix: "a"},
		{ID: "a/a.go", Name: "a.go", Kind: graph.KindFile, FilePath: "a/a.go", RepoPrefix: "a"},
		{ID: "c/c.go::C", Name: "C", Kind: graph.KindFunction, FilePath: "c/c.go", RepoPrefix: "c"},
	}, []*graph.Edge{
		{From: "a/a.go::A", To: "a/b.go::B", Kind: graph.EdgeCalls},
		{From: "a/a.go::A", To: "c/c.go::C", Kind: graph.EdgeCalls, CrossRepo: true},
		{From: "a/a.go", To: "a/a.go::A", Kind: graph.EdgeDefines},
		{From: "c/c.go::C", To: "a/b.go::B", Kind: graph.EdgeCalls, CrossRepo: true},
	})
	return s
}

func readPreviewTopScope(t *testing.T, s *Store, scope graph.PreviewScope, maxNodes, perRepo int) (map[string]int, [][2]string) {
	t.Helper()
	nodes := map[string]int{}
	var edges [][2]string
	err := s.ReadGraphPreviewTop(context.Background(), scope, false, maxNodes, perRepo,
		func(int, int) {},
		func(n graph.Node, d int) { nodes[n.ID] = d },
		func(from, to string, _ int) { edges = append(edges, [2]string{from, to}) })
	if err != nil {
		t.Fatal(err)
	}
	return nodes, edges
}

// A transaction on :memory: owns the only connection. A nested pool read
// for corpus totals would wait until the transaction's context expires.
func TestReadGraphPreviewTopSingleConnection(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.AddBatch([]*graph.Node{
		{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "b::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "b"},
	}, []*graph.Edge{{From: "a::A", To: "b::B", Kind: graph.EdgeCalls}})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var nodes, edges int
	var ids []string
	err = s.ReadGraphPreviewTop(ctx, graph.PreviewScope{Repos: []string{"a"}}, true, 10, 0,
		func(n, e int) { nodes, edges = n, e },
		func(n graph.Node, _ int) { ids = append(ids, n.ID) },
		func(string, string, int) { t.Error("unexpected edge outside scope") })
	if err != nil {
		t.Fatal(err)
	}
	if nodes != 2 || edges != 1 || len(ids) != 1 || ids[0] != "a::A" {
		t.Fatalf("totals (%d, %d), selection %v; want (2, 1) and [a::A]", nodes, edges, ids)
	}
}

func TestReadGraphPreviewTopUnscopedExcludesFiles(t *testing.T) {
	s := previewFixture(t)
	nodes, edges := readPreviewTopScope(t, s, graph.PreviewScope{}, 100, 0)
	if len(nodes) != 3 {
		t.Fatalf("unscoped keeps non-file nodes only: %v", nodes)
	}
	if _, ok := nodes["a/a.go"]; ok {
		t.Fatalf("file node selected without kind=file: %v", nodes)
	}
	// Edges between selected nodes only: the file's define edge drops.
	if len(edges) != 3 {
		t.Fatalf("edges among the selection: %v", edges)
	}
}

// A repo scope narrows which nodes are ranked, not which edges count: degree
// is still the full-corpus degree, as on the in-memory path.
func TestReadGraphPreviewTopScopedRanksByCorpusDegree(t *testing.T) {
	s := previewFixture(t)
	nodes, edges := readPreviewTopScope(t, s, graph.PreviewScope{Repos: []string{"a"}}, 100, 0)
	if len(nodes) != 2 {
		t.Fatalf("scoped to repo a: %v", nodes)
	}
	// A: calls B, calls C, defined by its file = 3. B: called by A and C = 2.
	if nodes["a/a.go::A"] != 3 || nodes["a/b.go::B"] != 2 {
		t.Fatalf("scoped nodes keep full-corpus degree: %v", nodes)
	}
	if len(edges) != 1 || edges[0] != [2]string{"a/a.go::A", "a/b.go::B"} {
		t.Fatalf("only edges between selected nodes: %v", edges)
	}
}

func TestReadGraphPreviewTopKindFilter(t *testing.T) {
	s := previewFixture(t)
	nodes, _ := readPreviewTopScope(t, s, graph.PreviewScope{NodeKinds: []string{"file"}}, 100, 0)
	if len(nodes) != 1 {
		t.Fatalf("kind=file: %v", nodes)
	}
	if _, ok := nodes["a/a.go"]; !ok {
		t.Fatalf("kind=file: %v", nodes)
	}
}

// The corpus totals come from the store's counters, whatever the scope.
func TestReadGraphPreviewTopReportsCorpusTotals(t *testing.T) {
	s := previewFixture(t)
	var gotNodes, gotEdges int
	err := s.ReadGraphPreviewTop(context.Background(), graph.PreviewScope{Repos: []string{"c"}}, false, 1, 0,
		func(n, e int) { gotNodes, gotEdges = n, e },
		func(graph.Node, int) {}, func(string, string, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if gotNodes != 4 || gotEdges != 4 {
		t.Fatalf("totals = %d nodes / %d edges, want the corpus 4/4", gotNodes, gotEdges)
	}
}

// The ranking connection belongs to the store: a closed store refuses the
// build instead of ranking on the shared pool.
func TestReadGraphPreviewTopRefusesAfterClose(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "preview.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	s.AddNode(&graph.Node{ID: "a::A", Kind: graph.KindFunction, RepoPrefix: "a"})
	if _, _ = readPreviewTopScope(t, s, graph.PreviewScope{}, 10, 0); s.previewRank.db == nil {
		t.Fatal("a build must open the store-owned ranking connection")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	err = s.ReadGraphPreviewTop(context.Background(), graph.PreviewScope{}, false, 10, 0,
		func(int, int) {}, func(graph.Node, int) {}, func(string, string, int) {})
	if !errors.Is(err, errPreviewRankClosed) {
		t.Fatalf("closed store: err = %v, want errPreviewRankClosed", err)
	}
}

func readPreviewTop(t *testing.T, s *Store, maxNodes, perRepo int) (map[string]int, [][2]string) {
	t.Helper()
	nodes := map[string]int{}
	var edges [][2]string
	err := s.ReadGraphPreviewTop(context.Background(), graph.PreviewScope{}, false, maxNodes, perRepo,
		func(int, int) {},
		func(n graph.Node, d int) { nodes[n.ID] = d },
		func(from, to string, _ int) { edges = append(edges, [2]string{from, to}) })
	if err != nil {
		t.Fatal(err)
	}
	return nodes, edges
}

// An edge whose endpoints sort into different 500-id chunks must still be
// read: the from-side pages while the to-side binds the whole selection.
func TestReadGraphPreviewTopKeepsChunkCrossingEdges(t *testing.T) {
	s := openCatalogStore(t)
	const count = 1200 // > two chunks
	nodes := make([]*graph.Node, 0, count)
	edges := make([]*graph.Edge, 0, count)
	for i := range count {
		id := "n" + fmt.Sprintf("%04d", i)
		nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, RepoPrefix: "r"})
		edges = append(edges, &graph.Edge{From: id, To: "n" + fmt.Sprintf("%04d", (i+1)%count), Kind: graph.EdgeCalls})
	}
	s.AddBatch(nodes, edges)
	got, gotEdges := readPreviewTop(t, s, count, 0)
	if len(got) != count {
		t.Fatalf("ring nodes: %d", len(got))
	}
	if len(gotEdges) != count {
		t.Fatalf("ring edges cross chunk boundaries: got %d of %d", len(gotEdges), count)
	}
}

// Global ranking alone would starve small repos of any selection; the 3D
// scene's per-repo mode keeps each repository's own best nodes.
func TestReadGraphPreviewTopPerRepoKeepsEveryRepo(t *testing.T) {
	s := openCatalogStore(t)
	var nodes []*graph.Node
	var edges []*graph.Edge
	// big: three highly connected nodes; small: one barely connected node.
	for i := range 3 {
		id := fmt.Sprintf("big/f%d", i)
		nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, RepoPrefix: "big"})
	}
	for i := range 3 {
		edges = append(edges, &graph.Edge{From: fmt.Sprintf("big/f%d", i), To: fmt.Sprintf("big/f%d", (i+1)%3), Kind: graph.EdgeCalls})
	}
	nodes = append(nodes, &graph.Node{ID: "big/isolated", Name: "iso", Kind: graph.KindFunction, RepoPrefix: "big"})
	nodes = append(nodes, &graph.Node{ID: "small/lonely", Name: "lonely", Kind: graph.KindFunction, RepoPrefix: "small"})
	edges = append(edges, &graph.Edge{From: "small/lonely", To: "big/f0", Kind: graph.EdgeCalls})
	s.AddBatch(nodes, edges)
	got, _ := readPreviewTop(t, s, 3, 2)
	if got["small/lonely"] != 1 {
		t.Fatalf("per-repo selection dropped the small repo: %v", got)
	}
	if _, ok := got["big/isolated"]; ok {
		t.Fatalf("per-repo limit 2 must cut big's third node: %v", got)
	}
	if len(got) != 3 {
		t.Fatalf("want big/f1,big/f2 (or f0) + small/lonely: %v", got)
	}
}

// The per-repo window query binds its limit after the scope filters: a plain
// ? after ?1 numbers from 2, so the limit must ride the final slot. Regression
// for filtered 3D previews (kind= / exclude_repo= used to eat the limit).
func TestReadGraphPreviewTopPerRepoHonorsFilters(t *testing.T) {
	s := openCatalogStore(t)
	nodes := []*graph.Node{
		{ID: "big/f0", Name: "f0", Kind: graph.KindFunction, RepoPrefix: "big"},
		{ID: "big/m0", Name: "m0", Kind: graph.KindMethod, RepoPrefix: "big"},
		{ID: "small/f1", Name: "f1", Kind: graph.KindFunction, RepoPrefix: "small"},
	}
	edges := []*graph.Edge{
		{From: "big/f0", To: "big/m0", Kind: graph.EdgeCalls},
		{From: "small/f1", To: "big/f0", Kind: graph.EdgeCalls},
	}
	s.AddBatch(nodes, edges)

	nodes2 := map[string]int{}
	err := s.ReadGraphPreviewTop(context.Background(), graph.PreviewScope{NodeKinds: []string{"function"}}, false, 100, 10,
		func(int, int) {},
		func(n graph.Node, d int) { nodes2[n.ID] = d },
		func(string, string, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes2) != 2 || nodes2["big/m0"] != 0 {
		t.Fatalf("kind filter lost or limit misbound: %v", nodes2)
	}

	nodes3 := map[string]int{}
	err = s.ReadGraphPreviewTop(context.Background(), graph.PreviewScope{ExcludeRepos: []string{"big"}}, false, 100, 10,
		func(int, int) {},
		func(n graph.Node, d int) { nodes3[n.ID] = d },
		func(string, string, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes3) != 1 || nodes3["small/lonely"]+nodes3["small/f1"] == 0 && len(nodes3) == 0 {
		t.Fatalf("exclusion lost or limit misbound: %v", nodes3)
	}
	if _, ok := nodes3["small/f1"]; !ok {
		t.Fatalf("exclusion lost or limit misbound: %v", nodes3)
	}
}

// An exclusion scope ranks the visible nodes and never selects an excluded
// one (an earlier inversion of the visible set zeroed every degree).
func TestReadGraphPreviewTopExclusionRanksVisibleNodes(t *testing.T) {
	s := openCatalogStore(t)
	s.AddBatch([]*graph.Node{
		{ID: "keep/a.go::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "keep"},
		{ID: "keep/b.go::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "keep"},
		{ID: "drop/c.go::C", Name: "C", Kind: graph.KindFunction, RepoPrefix: "drop"},
	}, []*graph.Edge{
		{From: "keep/a.go::A", To: "keep/b.go::B", Kind: graph.EdgeCalls},
		{From: "drop/c.go::C", To: "drop/c.go::C", Kind: graph.EdgeCalls},
	})
	nodes := map[string]int{}
	err := s.ReadGraphPreviewTop(context.Background(), graph.PreviewScope{ExcludeRepos: []string{"drop"}}, false, 100, 0,
		func(int, int) {},
		func(n graph.Node, d int) { nodes[n.ID] = d },
		func(string, string, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if nodes["keep/a.go::A"] != 1 || nodes["keep/b.go::B"] != 1 {
		t.Fatalf("visible pair must keep its degree: %v", nodes)
	}
	if _, ok := nodes["drop/c.go::C"]; ok {
		t.Fatalf("excluded repo ranked: %v", nodes)
	}
}

// The ranked reader's degree aggregation must probe the visible nodes through
// an endpoint index, never fall back to the (from,to) pair-probe autoindex.
func TestReadGraphPreviewTopRankPlan(t *testing.T) {
	s := previewFixture(t)
	nodeWhere, nodeArgs := graphPreviewNodePredicate(graph.PreviewScope{Repos: []string{"a"}})
	if _, err := s.db.Exec(`CREATE TEMPORARY TABLE preview_visible (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO preview_visible SELECT id FROM nodes WHERE view_gen = 0`+nodeWhere, nodeArgs...); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+graphPreviewRankSQL(true)+` ORDER BY deg DESC`, int64(0))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plan, "autoindex_edges") || strings.Contains(plan, "SCAN e\n") {
		t.Fatalf("rank aggregation does not probe the visible nodes:\n%s", plan)
	}
}
