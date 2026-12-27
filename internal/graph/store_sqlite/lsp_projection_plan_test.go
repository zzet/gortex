package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// TestLSPInEdgesByNodeIDsAndKindsPlanSeeksEdgesByTo locks the inbound
// dispatch-edge projection to one edges_by_to seek per (id, kind). The planner
// otherwise walks every edge of the generation through edges_by_from to save
// the ORDER BY sort and rescans the json_each id list per edge, which stalled
// the eager LSP pass for minutes before its first request.
func TestLSPInEdgesByNodeIDsAndKindsPlanSeeksEdgesByTo(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "lsp-in-edges-plan.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const nodeCount = 400
	nodes := make([]*graph.Node, 0, nodeCount)
	ids := make([]string, 0, nodeCount)
	for i := range nodeCount {
		id := fmt.Sprintf("repo/f%d.cpp::N%d", i%20, i)
		ids = append(ids, id)
		nodes = append(nodes, &graph.Node{ID: id, RepoPrefix: "repo", Language: "cpp", Kind: graph.KindMethod, Name: fmt.Sprintf("N%d", i), FilePath: fmt.Sprintf("repo/f%d.cpp", i%20)})
	}
	edges := make([]*graph.Edge, 0, nodeCount*8)
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeMemberOf, graph.EdgeOverrides}
	for i := range nodeCount {
		for j := 1; j <= 8; j++ {
			edges = append(edges, &graph.Edge{From: ids[i], To: ids[(i+j*7)%nodeCount], Kind: kinds[j%len(kinds)], FilePath: nodes[i].FilePath, Line: j})
		}
	}
	store.AddBatch(nodes, edges)

	idsJSON, _ := projectionJSON(ids[:100])
	kindsJSON, _ := projectionJSON([]string{string(graph.EdgeOverrides), string(graph.EdgeImplements), string(graph.EdgeExtends)})

	assertPlan := func(t *testing.T, ctx context.Context, conn *sql.Conn, regime string) {
		t.Helper()
		plan := strings.Join(explainOnConn(t, ctx, conn, lspInEdgesByNodeIDsAndKindsSQL, idsJSON, kindsJSON, store.viewGen), "\n")
		if !strings.Contains(plan, "edges_by_to (view_gen=? AND to_key=? AND kind=?)") {
			t.Fatalf("%s: inbound projection does not seek edges_by_to on (view_gen, to_key, kind):\n%s", regime, plan)
		}
		if strings.Contains(plan, "edges_by_from") || strings.Contains(plan, "edges_by_generation") || strings.Contains(plan, "SCAN e") {
			t.Fatalf("%s: inbound projection walks the edge table:\n%s", regime, plan)
		}
	}
	withReceiverPlanLockWriter(t, store, func(ctx context.Context, conn *sql.Conn) {
		clearBatchUpdatePlanLockStats(t, ctx, conn)
		assertPlan(t, ctx, conn, "no statistics")
		if _, err := conn.ExecContext(ctx, `ANALYZE`); err != nil {
			t.Fatalf("analyze: %v", err)
		}
		reloadPlannerStats(t, ctx, conn)
		assertPlan(t, ctx, conn, "analyzed")
	})
}

// BenchmarkLSPInEdgesByNodeIDsAndKinds measures the inbound dispatch-edge
// projection for a 2,000-id frontier over a 40,000-edge generation, the shape
// the eager LSP pass requests before its first language-server call.
func BenchmarkLSPInEdgesByNodeIDsAndKinds(b *testing.B) {
	store, err := Open(filepath.Join(b.TempDir(), "lsp-in-edges-bench.sqlite"))
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	b.Cleanup(func() { _ = store.Close() })

	const nodeCount, fanOut = 5000, 8
	nodes := make([]*graph.Node, 0, nodeCount)
	ids := make([]string, 0, nodeCount)
	for i := range nodeCount {
		file := fmt.Sprintf("repo/f%d.cpp", i%250)
		id := fmt.Sprintf("%s::N%d", file, i)
		ids = append(ids, id)
		nodes = append(nodes, &graph.Node{ID: id, RepoPrefix: "repo", Language: "cpp", Kind: graph.KindMethod, Name: fmt.Sprintf("N%d", i), FilePath: file})
	}
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeMemberOf, graph.EdgeOverrides}
	edges := make([]*graph.Edge, 0, nodeCount*fanOut)
	for i := range nodeCount {
		for j := 1; j <= fanOut; j++ {
			edges = append(edges, &graph.Edge{From: ids[i], To: ids[(i+j*31)%nodeCount], Kind: kinds[j%len(kinds)], FilePath: nodes[i].FilePath, Line: j})
		}
	}
	store.AddBatch(nodes, edges)
	frontier := ids[:2000]
	dispatch := []graph.EdgeKind{graph.EdgeOverrides, graph.EdgeImplements, graph.EdgeExtends}

	b.ResetTimer()
	for b.Loop() {
		if got := store.LSPInEdgesByNodeIDsAndKinds(frontier, dispatch); len(got) == 0 {
			b.Fatal("empty projection")
		}
	}
}
