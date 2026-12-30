package store_sqlite

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestInitialGraphPagesMatchOneShotAfterRollback(t *testing.T) {
	const (
		repo       = "app"
		file       = "app/main.go"
		other      = "app/sub/other.go"
		caller     = file + "::Run"
		root       = "dep::lib::Arg"
		cycle      = "dep::lib::Cycle"
		leaf       = "dep::lib::Leaf"
		foreign    = "dep::lib::Foreign"
		viaOrphan  = "dep::lib::Extended"
		viaMissing = "dep::lib::Missing"
		orphan     = file + "::Extension"
		missing    = "app/unresolved::Missing"
	)
	store := openCatalogStore(t)
	nodes := []*graph.Node{
		{ID: file, Kind: graph.KindFile, Name: "main.go", FilePath: file, RepoPrefix: repo},
		{ID: caller, Kind: graph.KindFunction, Name: "Run", FilePath: file, RepoPrefix: repo, Language: "go"},
		{ID: other, Kind: graph.KindFile, Name: "other.go", FilePath: other, RepoPrefix: "app/sub"},
	}
	for _, id := range []string{root, cycle, leaf, foreign, viaOrphan, viaMissing} {
		nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: "lib.go"})
	}
	var edges []*graph.Edge
	link := func(from, to, path string) {
		edges = append(edges, &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: path, Line: 7})
	}
	// Cross empty source windows, then give one target incoming links
	// from several windows, regardless of how the write budgets split them.
	for i := range 12 {
		id := fmt.Sprintf("%s::F%02d", file, i)
		nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction, Name: id, FilePath: file, RepoPrefix: repo})
		if i%3 == 2 {
			link(id, leaf, file)
		}
	}
	link(caller, other, file) // Owned edge, foreign target.
	link(other, foreign, other)
	link(root, caller, file) // A shared source seeded only by its recording file.
	link(root, cycle, "lib.go")
	link(root, cycle, file)
	link(root, foreign, other)
	link(cycle, leaf, "lib.go")
	link(leaf, cycle, "lib.go")
	link(orphan, viaOrphan, file)
	link(orphan, foreign, other)
	link(missing, viaMissing, other) // Unresolved names don't need an owned site.
	link(other+"::Extension", foreign, other)
	// Split several adjacencies inside a single (source, line, kind),
	// including a shared source and a run of ineligible file sites.
	for i := range 11 {
		target := fmt.Sprintf("dep::lib::T%d", i)
		nodes = append(nodes, &graph.Node{ID: target, Kind: graph.KindFunction, Name: target})
		link(caller, target, file)
		link(cycle, target, "lib.go")
		link(orphan, target, other)
		link(missing, target, file)
	}
	if err := store.AtGeneration(baseViewGeneration).AddBatchChecked(nodes, edges); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	one := reservedGeneration(t, store, "graph-one")
	want, err := store.CopyPayloadGeneration(ctx, baseViewGeneration, one, repo)
	if err != nil {
		t.Fatal(err)
	}
	to := reservedGeneration(t, store, "graph-pages")
	var cursor initialGraphCursor
	var got GenerationCopyCounts
	var done bool
	for step := 0; !done; step++ {
		if step >= 300 {
			t.Fatalf("graph walk did not finish in %s", cursor.operation())
		}
		if err := cursor.prepareSourceWindow(ctx, store.db, repo, 2); err != nil {
			t.Fatal(err)
		}
		// Simulate abandoning a page and retrying the same cursor with a
		// smaller budget, including mid-adjacency and mid-cycle retries.
		for attempt, limit := range []int{5, 1 + step%3} {
			tx, err := store.writerDB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			next, moved, finished, err := cursor.step(ctx, tx, to, repo, limit)
			if err != nil || moved.Rows > int64(limit) {
				_ = tx.Rollback()
				t.Fatalf("%s limit %d moved %+v: %v", cursor.operation(), limit, moved, err)
			}
			if attempt == 0 {
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			got.Nodes += moved.Nodes
			got.Edges += moved.Edges
			got.Rows += moved.Rows
			if rows := rawGenerationRowCount(t, store, "nodes", to) + rawGenerationRowCount(t, store, "edges", to); rows != got.Rows {
				t.Fatalf("%s committed %d graph rows, reported %d", cursor.operation(), rows, got.Rows)
			}
			cursor, done = next, finished
		}
	}
	var callers []string
	for _, edge := range readInEdgePages(t, store.AtGeneration(to), leaf, 1, nil) {
		callers = append(callers, edge.From)
	}
	slices.Sort(callers)
	if !slices.Equal(callers, []string{file + "::F02", file + "::F05", file + "::F08", file + "::F11", cycle}) {
		t.Fatalf("incoming pages after retries: %v", callers)
	}
	if got.Nodes != want.Nodes || got.Edges != want.Edges {
		t.Fatalf("owned counts got %+v, one-shot %+v", got, want)
	}
	for _, scope := range []struct{ table, owner string }{{"nodes", repo}, {"nodes", ""}, {"nodes", "app/sub"}, {"edges", repo}} {
		wantRows := generationRows(t, store, scope.table, one, scope.owner)
		gotRows := generationRows(t, store, scope.table, to, scope.owner)
		if !slices.Equal(gotRows, wantRows) {
			t.Errorf("%s for %q differ: got %q, one-shot %q", scope.table, scope.owner, gotRows, wantRows)
		}
	}
}

func TestInitialGraphPagesSeekAdjacency(t *testing.T) {
	s := openCatalogStore(t)
	for _, plan := range []string{
		sqliteExplainPlan(t, s.db, initialEdgePageSQL, "[2,5,7]", 10),
		sqliteExplainPlan(t, s.db, initialEdgeTailSQL, 2, 4, 10),
	} {
		if !strings.Contains(plan, "view_gen=? AND from_key=?") || strings.Contains(plan, "USE TEMP B-TREE") {
			t.Errorf("edge page must seek its sources in order, not scan or sort the generation:\n%s", plan)
		}
	}
}
