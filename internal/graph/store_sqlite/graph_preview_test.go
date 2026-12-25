package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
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
	if _, hasMethod := nodes2["big/m0"]; len(nodes2) != 2 || hasMethod || nodes2["big/f0"] != 2 || nodes2["small/f1"] != 1 {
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
	if _, ok := nodes3["small/f1"]; len(nodes3) != 1 || !ok || nodes3["small/f1"] != 1 {
		t.Fatalf("exclusion lost or limit misbound: %v", nodes3)
	}
}

func TestReadGraphPreviewTopExclusionBoundary(t *testing.T) {
	s := previewFixture(t)
	scope := graph.PreviewScope{ExcludeRepos: []string{"a", "absent"}}
	tx, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, tc := range []struct {
		limit int
		want  bool
	}{{2, true}, {3, false}} {
		got, err := previewNeedsVisibleSet(t.Context(), tx, scope, tc.limit)
		if err != nil || got != tc.want {
			t.Fatalf("limit %d: visible set = %t, err = %v", tc.limit, got, err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// The two highest-ranked nodes are excluded. The remaining node still
	// counts both cross-repo edges, but neither belongs in the output.
	for _, limit := range []int{2, 3} {
		for _, perRepo := range []int{0, 1} {
			nodes, edges := readPreviewTopScope(t, s, scope, limit, perRepo)
			if len(nodes) != 1 || nodes["c/c.go::C"] != 2 || len(edges) != 0 {
				t.Fatalf("limit %d perRepo %d: nodes %v, edges %v", limit, perRepo, nodes, edges)
			}
		}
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

func TestReadGraphPreviewTopEdgeBatchPlan(t *testing.T) {
	s := previewFixture(t)
	for _, filter := range []string{" AND e.cross_repo != 0", " AND e.cross_repo = 0"} {
		for _, sources := range []int{500, 100} {
			query := graphPreviewEdgesSQL("e.cross_repo", filter, sources, 1600)
			args := make([]any, sources+1600+2)
			args[0], args[len(args)-1] = 0, 100_000
			for i := 1; i < len(args)-1; i++ {
				args[i] = fmt.Sprintf("id%d", i)
			}
			plan := sqliteExplainPlan(t, s.db, query, args...)
			if !strings.Contains(plan, "from_key=?") || strings.Contains(plan, "to_key=?") {
				t.Fatalf("expected source seeks for %d sources%s: %s", sources, filter, plan)
			}
		}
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
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+graphPreviewRankSQL(true)+` ORDER BY deg DESC, id ASC`, int64(0))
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

func TestReadGraphPreviewTopZeroIdleConnections(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "preview.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.AddBatch([]*graph.Node{
		{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "b::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "b"},
	}, []*graph.Edge{{From: "a::A", To: "b::B", Kind: graph.EdgeCalls}})

	for _, scope := range []graph.PreviewScope{{}, {Repos: []string{"a"}}, {NodeKinds: []string{"function"}}} {
		readPreviewTopScope(t, s, scope, 10, 0)
		if s.previewRank.db == nil {
			t.Fatal("expected disk preview ranking pool to be initialized")
		}
		st := s.previewRank.db.Stats()
		if st.Idle != 0 || st.OpenConnections != 0 {
			t.Fatalf("scope %+v left idle/open preview connections: idle=%d open=%d", scope, st.Idle, st.OpenConnections)
		}
	}
}

func TestReadGraphPreviewTopVacuumGateCoordination(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "preview.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.AddBatch([]*graph.Node{
		{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "b::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "b"},
	}, []*graph.Edge{{From: "a::A", To: "b::B", Kind: graph.EdgeCalls}})

	// 1. A held vacuum gate blocks disk-backed preview reads and honors cancellation.
	vacuumTempDirectoryGate.Lock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- s.ReadGraphPreviewTop(ctx, graph.PreviewScope{}, false, 10, 0,
			func(int, int) {}, func(graph.Node, int) {}, func(string, string, int) {})
	}()
	deadline := time.After(5 * time.Second)
	for vacuumTempDirectoryGate.waiting() == 0 {
		select {
		case <-deadline:
			vacuumTempDirectoryGate.Unlock()
			cancel()
			t.Fatal("preview build did not wait on held vacuum temp directory gate")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			vacuumTempDirectoryGate.Unlock()
			t.Fatalf("canceled wait on vacuum gate: err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		vacuumTempDirectoryGate.Unlock()
		t.Fatal("preview build ignored cancellation while waiting on vacuum gate")
	}

	// 2. Releasing the vacuum gate lets a waiting preview build proceed.
	done2 := make(chan error, 1)
	go func() {
		done2 <- s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{Repos: []string{"a"}}, false, 10, 0,
			func(int, int) {}, func(graph.Node, int) {}, func(string, string, int) {})
	}()
	deadline = time.After(5 * time.Second)
	for vacuumTempDirectoryGate.waiting() == 0 {
		select {
		case <-deadline:
			vacuumTempDirectoryGate.Unlock()
			t.Fatal("second preview build did not wait on held vacuum gate")
		case <-time.After(time.Millisecond):
		}
	}
	vacuumTempDirectoryGate.Unlock()
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("preview build after gate unlock failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("preview build did not finish after vacuum gate unlock")
	}

	// 3. An active disk-backed preview blocks withVacuumConnection until the
	// preview finishes and closes its physical connection.
	inPreview, releasePreview := make(chan struct{}), make(chan struct{})
	previewDone := make(chan error, 1)
	go func() {
		signaled := false
		previewDone <- s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{}, false, 10, 0,
			func(int, int) {},
			func(graph.Node, int) {
				if !signaled {
					signaled = true
					close(inPreview)
					<-releasePreview
				}
			},
			func(string, string, int) {})
	}()
	select {
	case <-inPreview:
	case <-time.After(5 * time.Second):
		close(releasePreview)
		t.Fatal("preview build did not enter callback")
	}
	vacEntered := make(chan struct{})
	vacDone := make(chan error, 1)
	go func() {
		vacDone <- s.withVacuumConnection(t.Context(), func(*sql.Conn) error {
			close(vacEntered)
			return nil
		})
	}()
	deadline = time.After(5 * time.Second)
	for vacuumTempDirectoryGate.waiting() == 0 {
		select {
		case <-deadline:
			close(releasePreview)
			t.Fatal("vacuum did not wait for active preview build")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case <-vacEntered:
		close(releasePreview)
		t.Fatal("vacuum entered while disk-backed preview still held the gate")
	default:
	}
	close(releasePreview)
	if err := <-previewDone; err != nil {
		t.Fatalf("preview build failed: %v", err)
	}
	if err := <-vacDone; err != nil {
		t.Fatalf("vacuum after preview release failed: %v", err)
	}

	// 4. Multiple shared disk-temp readers enter concurrently; a waiting
	// exclusive writer blocks new readers, and canceling that waiting writer
	// wakes parked readers instead of losing the wakeup.
	var gate sqliteTempDirectoryGate
	if err := gate.RLockContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := gate.RLockContext(t.Context()); err != nil {
		gate.RUnlock()
		t.Fatal(err)
	}
	wCtx, wCancel := context.WithCancel(t.Context())
	wDone := make(chan error, 1)
	go func() { wDone <- gate.LockContext(wCtx) }()
	deadline = time.After(5 * time.Second)
	for gate.waiting() < 1 {
		select {
		case <-deadline:
			wCancel()
			gate.RUnlock()
			gate.RUnlock()
			t.Fatal("writer did not park on shared holders")
		case <-time.After(time.Millisecond):
		}
	}
	rDone := make(chan error, 1)
	go func() {
		if err := gate.RLockContext(t.Context()); err != nil {
			rDone <- err
			return
		}
		gate.RUnlock()
		rDone <- nil
	}()
	deadline = time.After(5 * time.Second)
	for gate.waiting() < 2 {
		select {
		case <-deadline:
			wCancel()
			gate.RUnlock()
			gate.RUnlock()
			t.Fatal("reader did not park behind waiting writer")
		case <-time.After(time.Millisecond):
		}
	}
	wCancel()
	if err := <-wDone; !errors.Is(err, context.Canceled) {
		gate.RUnlock()
		gate.RUnlock()
		t.Fatalf("canceled writer err=%v, want context.Canceled", err)
	}
	select {
	case err := <-rDone:
		if err != nil {
			gate.RUnlock()
			gate.RUnlock()
			t.Fatalf("reader woken after writer cancel failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		gate.RUnlock()
		gate.RUnlock()
		t.Fatal("reader remained stuck after waiting writer canceled")
	}
	gate.RUnlock()
	gate.RUnlock()
}

func TestReadGraphPreviewTopMemoryURIsAndCloseGuards(t *testing.T) {
	for _, dsn := range []string{"file::memory:", "file::memory:?cache=shared"} {
		t.Run(dsn, func(t *testing.T) {
			s, err := Open(dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			s.AddBatch([]*graph.Node{
				{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"},
				{ID: "b::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "b"},
			}, []*graph.Edge{{From: "a::A", To: "b::B", Kind: graph.EdgeCalls}})
			var totalNodes, totalEdges int
			var ids []string
			err = s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{Repos: []string{"a"}}, true, 10, 0,
				func(n, e int) { totalNodes, totalEdges = n, e },
				func(n graph.Node, _ int) { ids = append(ids, n.ID) },
				func(string, string, int) {})
			if err != nil {
				t.Fatal(err)
			}
			if s.previewRank.db != nil {
				t.Fatal("memory URI must reuse s.db instead of opening a second pool")
			}
			if totalNodes != 2 || totalEdges != 1 || !slices.Equal(ids, []string{"a::A"}) {
				t.Fatalf("totals=(%d,%d) ids=%v", totalNodes, totalEdges, ids)
			}
		})
	}

	// Store closing (s.closed set before previewRank.close) must refuse new builds
	// without opening previewRank.db.
	s, err := Open(filepath.Join(t.TempDir(), "closing.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// Pre-canceled context returns context.Canceled without opening previewRank.db.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	err = s.ReadGraphPreviewTop(canceled, graph.PreviewScope{}, false, 10, 0,
		func(int, int) {}, func(graph.Node, int) {}, func(string, string, int) {})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled ctx: err=%v, want context.Canceled", err)
	}
	if s.previewRank.db != nil {
		t.Fatal("pre-canceled ctx opened preview ranking pool")
	}

	s.closed.Store(true)
	err = s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{}, false, 10, 0,
		func(int, int) {}, func(graph.Node, int) {}, func(string, string, int) {})
	if !errors.Is(err, errPreviewRankClosed) {
		t.Fatalf("closing store: err=%v, want errPreviewRankClosed", err)
	}
	if s.previewRank.db != nil {
		t.Fatal("closing store opened preview ranking pool")
	}
	s.closed.Store(false)

	if !isMemoryPreviewPath("") || !isMemoryPreviewPath(":memory:") ||
		!isMemoryPreviewPath("file::memory:?cache=shared") ||
		!isMemoryPreviewPath("file:memdb?mode=memory&cache=shared") ||
		isMemoryPreviewPath("/tmp/graph.sqlite") ||
		isMemoryPreviewPath("file:/tmp/graph.sqlite?mode=ro") {
		t.Fatal("isMemoryPreviewPath classification mismatch")
	}
}

func TestReadGraphPreviewTopTransactionalCountsFastAndFallback(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "counts.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.AddBatch([]*graph.Node{
		{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "b::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "b"},
		{ID: "c::C", Name: "C", Kind: graph.KindMethod, RepoPrefix: "c"},
	}, []*graph.Edge{
		{From: "a::A", To: "b::B", Kind: graph.EdgeCalls},
		{From: "b::B", To: "c::C", Kind: graph.EdgeCalls},
	})

	// Fast counter path: prove readPreviewCountsTx reads generation_row_counts
	// when ready rather than scanning nodes/edges.
	if err := s.EnsureRowCounters(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !s.rowCountersReady.Load() {
		t.Fatal("expected row counters ready after EnsureRowCounters")
	}
	if _, err := s.writerDB.ExecContext(t.Context(), `UPDATE `+rowCountsTable+` SET nodes = 30, edges = 20 WHERE view_gen = 0`); err != nil {
		t.Fatal(err)
	}
	var gotNodes, gotEdges int
	err = s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{Repos: []string{"a"}}, false, 10, 0,
		func(n, e int) { gotNodes, gotEdges = n, e },
		func(graph.Node, int) {}, func(string, string, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if gotNodes != 30 || gotEdges != 20 {
		t.Fatalf("fast counter totals = (%d,%d), want maintained counter values (30,20)", gotNodes, gotEdges)
	}
	cn, ce, err := s.ReadGraphPreviewCounts(t.Context())
	if err != nil || cn != 30 || ce != 20 {
		t.Fatalf("ReadGraphPreviewCounts fast = (%d,%d,%v), want (30,20,nil)", cn, ce, err)
	}

	// Fallback exact count path when row counters are unavailable.
	s.rowCountersReady.Store(false)
	gotNodes, gotEdges = 0, 0
	err = s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{Repos: []string{"a"}}, false, 10, 0,
		func(n, e int) { gotNodes, gotEdges = n, e },
		func(graph.Node, int) {}, func(string, string, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if gotNodes != 3 || gotEdges != 2 {
		t.Fatalf("fallback totals = (%d,%d), want exact counts (3,2)", gotNodes, gotEdges)
	}
	cn, ce, err = s.ReadGraphPreviewCounts(t.Context())
	if err != nil || cn != 3 || ce != 2 {
		t.Fatalf("ReadGraphPreviewCounts fallback = (%d,%d,%v), want (3,2,nil)", cn, ce, err)
	}

	// Dropped counter table resets rowCountersReady and falls back cleanly.
	s.rowCountersReady.Store(true)
	if _, err := s.writerDB.ExecContext(t.Context(), `DROP TABLE `+rowCountsTable); err != nil {
		t.Fatal(err)
	}
	cn, ce, err = s.ReadGraphPreviewCounts(t.Context())
	if err != nil || cn != 3 || ce != 2 || s.rowCountersReady.Load() {
		t.Fatalf("dropped counter table fallback = (%d,%d,%v,ready=%v), want (3,2,nil,false)", cn, ce, err, s.rowCountersReady.Load())
	}

	// Cancellation mid-callback normalizes to context.Canceled (not sql.ErrTxDone).
	ctx, cancel := context.WithCancel(t.Context())
	err = s.ReadGraphPreviewTop(ctx, graph.PreviewScope{}, false, 10, 0,
		func(int, int) {},
		func(graph.Node, int) { cancel() },
		func(string, string, int) {})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-read cancel: err=%v, want context.Canceled", err)
	}
}

func TestReadGraphPreviewTopKindOnlyScopeAndDeterministicTies(t *testing.T) {
	s := openCatalogStore(t)
	// Insert tied nodes out of id order; every node has degree 2 in a 6-cycle.
	order := []string{"n5", "n2", "n4", "n0", "n3", "n1"}
	nodes := make([]*graph.Node, 0, len(order)+1)
	edges := make([]*graph.Edge, 0, len(order))
	for i, id := range order {
		nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindFunction, RepoPrefix: "r"})
		next := order[(i+1)%len(order)]
		edges = append(edges, &graph.Edge{From: id, To: next, Kind: graph.EdgeCalls})
	}
	nodes = append(nodes, &graph.Node{ID: "m0", Name: "m0", Kind: graph.KindMethod, RepoPrefix: "r"})
	s.AddBatch(nodes, edges)

	// Ties at maxNodes must resolve deterministically by id ascending.
	var picked []string
	err := s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{}, false, 3, 0,
		func(int, int) {},
		func(n graph.Node, d int) {
			if d != 2 {
				t.Errorf("node %s degree = %d, want 2", n.ID, d)
			}
			picked = append(picked, n.ID)
		},
		func(string, string, int) {})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(picked, []string{"n0", "n1", "n2"}) {
		t.Fatalf("tied selection = %v, want [n0 n1 n2]", picked)
	}

	// Kind-only scope with no matching kind returns empty selection + corpus totals.
	var totalNodes, totalEdges int
	var gotAny bool
	err = s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{NodeKinds: []string{"interface"}}, false, 10, 0,
		func(n, e int) { totalNodes, totalEdges = n, e },
		func(graph.Node, int) { gotAny = true },
		func(string, string, int) { gotAny = true })
	if err != nil {
		t.Fatal(err)
	}
	if gotAny || totalNodes != 7 || totalEdges != 6 {
		t.Fatalf("missing-kind scope: gotAny=%v totals=(%d,%d), want false (7,6)", gotAny, totalNodes, totalEdges)
	}

	// Kind-only visible-set population uses covering index nodes_by_kind.
	nodeWhere, nodeArgs := graphPreviewNodePredicate(graph.PreviewScope{NodeKinds: []string{"method"}})
	if _, err := s.db.Exec(`CREATE TEMPORARY TABLE preview_visible (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = s.db.Exec(`DROP TABLE IF EXISTS preview_visible`) }()
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN INSERT INTO preview_visible SELECT id FROM nodes WHERE view_gen = ?1`+nodeWhere, append([]any{int64(0)}, nodeArgs...)...)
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
	if !strings.Contains(plan, "nodes_by_kind") {
		t.Fatalf("kind-only preview_visible insert did not use nodes_by_kind:\n%s", plan)
	}
}

// A WAL reclaim asking older readers to leave (readGate.advance) must cancel a
// running preview build parked in its node callback and release the WAL read
// mark so a TRUNCATE checkpoint can reset the log.
func TestReadGraphPreviewTopYieldsToWALReclaim(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	for _, tc := range []struct {
		name    string
		perRepo int
	}{
		{name: "constellation", perRepo: 0},
		{name: "3d", perRepo: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "reclaim.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			s.AddBatch([]*graph.Node{
				{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"},
				{ID: "b::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "b"},
			}, []*graph.Edge{{From: "a::A", To: "b::B", Kind: graph.EdgeCalls}})

			entered, release := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				signaled := false
				done <- s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{}, true, 10, tc.perRepo,
					func(int, int) {},
					func(graph.Node, int) {
						if !signaled {
							signaled = true
							close(entered)
							<-release
						}
					},
					func(string, string, int) {})
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("preview build did not enter node callback")
			}
			if s.readGate.activeCount() == 0 {
				close(release)
				t.Fatal("preview build was not tracked by readGate")
			}
			// Simulate WAL reclaim asking older readers to leave.
			s.readGate.advance()
			close(release)

			select {
			case err := <-done:
				if !errors.Is(err, graph.ErrPreviewPreempted) || !errors.Is(err, context.Canceled) {
					t.Fatalf("reclaim-canceled build: err=%v, want wrapped graph.ErrPreviewPreempted and context.Canceled", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("preview build did not abort after readGate.advance")
			}
			if active := s.readGate.activeCount(); active != 0 {
				t.Fatalf("readGate activeCount=%d after yield, want 0", active)
			}
			if open := s.previewRank.db.Stats().OpenConnections; open != 0 {
				t.Fatalf("previewRank OpenConnections=%d after yield, want 0", open)
			}
			var busy, logFrames, checkpointed int
			if err := s.writerDB.QueryRowContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
				t.Fatal(err)
			}
			if busy != 0 {
				t.Fatalf("TRUNCATE checkpoint busy=%d after preview yielded, want 0", busy)
			}
		})
	}
}

// VACUUM acquires vacuumTempDirectoryGate before writeMu, so waiting for a
// running disk-backed preview build never blocks foreground writers.
func TestVacuumWaitsForPreviewWithoutBlockingWriters(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	s, err := Open(filepath.Join(t.TempDir(), "vac-order.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.AddBatch([]*graph.Node{
		{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "b::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "b"},
	}, []*graph.Edge{{From: "a::A", To: "b::B", Kind: graph.EdgeCalls}})

	entered, release := make(chan struct{}), make(chan struct{})
	previewDone := make(chan error, 1)
	go func() {
		signaled := false
		previewDone <- s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{}, false, 10, 0,
			func(int, int) {},
			func(graph.Node, int) {
				if !signaled {
					signaled = true
					close(entered)
					<-release
				}
			},
			func(string, string, int) {})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("preview build did not enter node callback")
	}

	// Start VACUUM while preview holds vacuumTempDirectoryGate shared.
	vacDone := make(chan error, 1)
	go func() { vacDone <- s.vacuum(t.Context()) }()
	deadline := time.After(5 * time.Second)
	for vacuumTempDirectoryGate.waiting() == 0 {
		select {
		case <-deadline:
			close(release)
			t.Fatal("vacuum did not queue on vacuumTempDirectoryGate")
		case <-time.After(time.Millisecond):
		}
	}

	// Foreground write must succeed immediately while VACUUM waits for preview.
	writeDone := make(chan struct{})
	go func() {
		s.AddNode(&graph.Node{ID: "c::C", Name: "C", Kind: graph.KindFunction, RepoPrefix: "c"})
		close(writeDone)
	}()
	select {
	case <-writeDone:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("foreground writer blocked while VACUUM waited for preview")
	}

	// A canceled VACUUM waiting on the temp-directory gate returns ErrMaintenanceBusy.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- s.vacuum(cancelCtx) }()
	deadline = time.After(5 * time.Second)
	for vacuumTempDirectoryGate.waiting() < 2 {
		select {
		case <-deadline:
			cancel()
			close(release)
			t.Fatal("second vacuum did not queue on vacuumTempDirectoryGate")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-cancelDone:
		if !errors.Is(err, ErrMaintenanceBusy) || !errors.Is(err, context.Canceled) {
			close(release)
			t.Fatalf("canceled vacuum at temp gate: err=%v, want ErrMaintenanceBusy + context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("canceled vacuum did not return")
	}

	close(release)
	if err := <-previewDone; err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	if err := <-vacDone; err != nil {
		t.Fatalf("vacuum failed after preview released: %v", err)
	}
}

// The ranking connection inherits the reader pragmas (cache_size, mmap_size,
// busy_timeout, foreign_keys) with temp_store swapped from MEMORY to FILE.
func TestPreviewRankConnectionInheritsReaderPragmas(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "pragmas.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	db, diskTemp, err := s.previewRankDB()
	if err != nil {
		t.Fatal(err)
	}
	if !diskTemp {
		t.Fatal("on-disk store must use disk-backed temp store for preview ranking")
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var tempStore, cacheSize, busyTimeout, foreignKeys int
	var mmapSize int64
	if err := conn.QueryRowContext(t.Context(), `PRAGMA temp_store`).Scan(&tempStore); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(t.Context(), `PRAGMA cache_size`).Scan(&cacheSize); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(t.Context(), `PRAGMA mmap_size`).Scan(&mmapSize); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(t.Context(), `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(t.Context(), `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if tempStore != 1 {
		t.Fatalf("temp_store = %d, want 1 (FILE)", tempStore)
	}
	if cacheSize != -32768 {
		t.Fatalf("cache_size = %d, want -32768", cacheSize)
	}
	if mmapSize != sqliteMmapBytes() {
		t.Fatalf("mmap_size = %d, want %d", mmapSize, sqliteMmapBytes())
	}
	if busyTimeout != sqliteBusyTimeoutMillis {
		t.Fatalf("busy_timeout = %d, want %d", busyTimeout, sqliteBusyTimeoutMillis)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
	if st := db.Stats(); st.Idle != 0 || st.OpenConnections != 0 {
		t.Fatalf("closed preview connection left idle=%d open=%d", st.Idle, st.OpenConnections)
	}
}

// Pin documented SQLite behavior for dangling edges (edges whose opposite
// endpoint has no node row): SQLite counts every stored incident edge in node
// degree and total_edges so ranking stays on covering endpoint indexes, while
// never selecting the missing target or emitting the dangling edge.
func TestReadGraphPreviewTopCountsMissingTargetInDegree(t *testing.T) {
	s := openCatalogStore(t)
	s.AddBatch([]*graph.Node{
		{ID: "a::A", Name: "A", Kind: graph.KindFunction, RepoPrefix: "a"},
		{ID: "a::B", Name: "B", Kind: graph.KindFunction, RepoPrefix: "a"},
	}, []*graph.Edge{
		{From: "a::A", To: "a::B", Kind: graph.EdgeCalls},
		{From: "a::A", To: "unresolved::missing", Kind: graph.EdgeCalls},
	})
	var totalNodes, totalEdges int
	gotNodes := map[string]int{}
	var gotEdges [][2]string
	err := s.ReadGraphPreviewTop(t.Context(), graph.PreviewScope{}, true, 10, 0,
		func(n, e int) { totalNodes, totalEdges = n, e },
		func(n graph.Node, d int) { gotNodes[n.ID] = d },
		func(from, to string, _ int) { gotEdges = append(gotEdges, [2]string{from, to}) })
	if err != nil {
		t.Fatal(err)
	}
	if totalNodes != 2 || totalEdges != 2 {
		t.Fatalf("totals = (%d,%d), want (2,2)", totalNodes, totalEdges)
	}
	if _, missing := gotNodes["unresolved::missing"]; missing || len(gotNodes) != 2 {
		t.Fatalf("missing target must not be selected: %v", gotNodes)
	}
	if gotNodes["a::A"] != 2 || gotNodes["a::B"] != 1 {
		t.Fatalf("degrees = %v, want A=2 (includes dangling edge) B=1", gotNodes)
	}
	if len(gotEdges) != 1 || gotEdges[0] != [2]string{"a::A", "a::B"} {
		t.Fatalf("dangling edge must not be emitted: %v", gotEdges)
	}
}

// The preview's edge cap keeps the same edges however their rows were written:
// rewriting a file gives its edges new row ids.
func TestGraphPreviewEdgeCapIgnoresRowOrder(t *testing.T) {
	edges := []*graph.Edge{
		{From: "a", To: "z", Kind: graph.EdgeCalls},
		{From: "b", To: "z", Kind: graph.EdgeCalls},
		{From: "c", To: "z", Kind: graph.EdgeCalls},
	}
	capped := func(edges []*graph.Edge) []string {
		s := openCatalogStore(t)
		for _, e := range edges {
			s.AddEdge(e)
		}
		rows, err := s.db.Query(graphPreviewEdgesSQL("0", "", 3, 1), 0, "a", "b", "c", "z", 2)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var from, to string
			var flags int
			if err := rows.Scan(&from, &to, &flags); err != nil {
				t.Fatal(err)
			}
			got = append(got, from)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return got
	}

	want := []string{"a", "b"}
	if got := capped(edges); !slices.Equal(got, want) {
		t.Fatalf("capped sources = %v, want %v", got, want)
	}
	slices.Reverse(edges)
	if got := capped(edges); !slices.Equal(got, want) {
		t.Fatalf("capped sources with the rows written in reverse = %v, want %v", got, want)
	}
}
