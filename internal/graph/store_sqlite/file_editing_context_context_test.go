package store_sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type editingContextScope interface {
	WithFileEditingContextReader(context.Context, func(context.Context, graph.FileEditingContextRows) error) error
}

func TestEditingContextSnapshotFullParityAndCancellation(t *testing.T) {
	s := newTestProjectionStore(t)
	nodes := []*graph.Node{
		{ID: "a.go", Kind: graph.KindFile, FilePath: "a.go", Meta: map[string]any{"payload": "file"}},
		{ID: "a.go::f", Kind: graph.KindFunction, FilePath: "a.go", Meta: map[string]any{"signature": "full"}},
		{ID: "b.go::g", Kind: graph.KindFunction, FilePath: "b.go", Meta: map[string]any{"payload": "neighbor"}},
	}
	s.AddBatch(nodes, []*graph.Edge{
		{From: "a.go", To: "external", Kind: graph.EdgeImports, FilePath: "a.go", Meta: map[string]any{"external": true}},
		{From: "a.go::f", To: "b.go::g", Kind: graph.EdgeCalls, FilePath: "a.go", Meta: map[string]any{"payload": "out"}},
		{From: "b.go::g", To: "a.go::f", Kind: graph.EdgeCalls, FilePath: "b.go", Meta: map[string]any{"payload": "in"}},
	})
	scope, ok := any(s).(editingContextScope)
	require.True(t, ok, "physical editing bundle must supply a cancellable coherent read scope")
	want := s.FileEditingContext("a.go", []graph.NodeKind{graph.KindFunction})
	require.NoError(t, scope.WithFileEditingContextReader(context.Background(), func(_ context.Context, r graph.FileEditingContextRows) error {
		require.Equal(t, want, graph.FileEditingContextOf(r, "a.go", []graph.NodeKind{graph.KindFunction}))
		return nil
	}))
	// Occupy the sole physical reader connection. The bundle must time out at
	// transaction admission rather than wait in an errorless legacy lookup.
	s.db.SetMaxOpenConns(1)
	conn, err := s.db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	called := false
	err = scope.WithFileEditingContextReader(ctx, func(context.Context, graph.FileEditingContextRows) error { called = true; return nil })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, called)
}

func TestEditingContextSnapshotRefusesPartialAndReusesCore(t *testing.T) {
	s := newTestProjectionStore(t)
	s.AddBatch([]*graph.Node{{ID: "a.go::f", Kind: graph.KindFunction, FilePath: "a.go", Meta: map[string]any{"signature": "full"}}}, nil)
	scope, ok := any(s).(editingContextScope)
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, scope.WithFileEditingContextReader(ctx, func(ctx context.Context, _ graph.FileEditingContextRows) error {
		return scope.WithFileEditingContextReader(ctx, func(_ context.Context, r graph.FileEditingContextRows) error {
			require.NotNil(t, graph.FileEditingContextOf(r, "a.go", nil))
			return nil
		})
	}))
	_, err := s.writerDB.Exec(`UPDATE nodes SET meta=? WHERE id=?`, []byte("invalid metadata"), "a.go::f")
	require.NoError(t, err)
	var got *graph.FileEditingContextResult
	err = scope.WithFileEditingContextReader(context.Background(), func(_ context.Context, r graph.FileEditingContextRows) error {
		got = graph.FileEditingContextOf(r, "a.go", nil)
		return nil
	})
	require.Error(t, err, "an invalid full row cannot certify an empty or partial bundle")
	require.Nil(t, got)
}

func TestEditingContextSnapshotLimitAndRevisionRefusal(t *testing.T) {
	s := newTestProjectionStore(t)
	node := &graph.Node{ID: "a.go::f", Kind: graph.KindFunction, FilePath: "a.go"}
	neighbor := &graph.Node{ID: "b.go::g", Kind: graph.KindFunction, FilePath: "b.go", Meta: map[string]any{"signature": "before snapshot"}}
	require.NoError(t, s.AddBatchChecked([]*graph.Node{node, neighbor}, nil))
	err := s.WithFileEditingContextReader(t.Context(), func(ctx context.Context, rows graph.FileEditingContextRows) error {
		scope := ctx.Value(editingContextScopeKey{}).(*editingContextTransaction)
		scope.budget = 0
		require.Nil(t, rows.GetFileNodes("a.go"))
		return nil
	})
	require.ErrorIs(t, err, graph.ErrContractProjectionLimit)
	err = s.WithFileEditingContextReader(t.Context(), func(_ context.Context, rows graph.FileEditingContextRows) error {
		require.Len(t, rows.GetFileNodes("a.go"), 1)
		updated := *neighbor
		updated.Meta = map[string]any{"signature": "after snapshot"}
		require.NoError(t, s.AddBatchChecked([]*graph.Node{&updated}, nil))
		// This identity has not been hydrated or cached yet: observing the old
		// full payload proves the later query shares the established read tx.
		require.Equal(t, neighbor.Meta, rows.GetNodesByIDs([]string{neighbor.ID})[neighbor.ID].Meta)
		return nil
	})
	require.ErrorIs(t, err, graph.ErrContractProjectionStale, "a mutation across the snapshot must refuse publication")
}

func TestEditingContextEdgesKeepTheirOrder(t *testing.T) {
	s := newTestProjectionStore(t)
	var nodes []*graph.Node
	for _, id := range []string{"a.go::x", "a.go::y", "b.go::f"} {
		nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction, FilePath: id[:4]})
	}
	// Written so that neither the row order nor the order of the targets is the
	// one a summary shows.
	s.AddBatch(nodes, []*graph.Edge{
		{From: "b.go::f", To: "a.go::x", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 30},
		{From: "b.go::f", To: "a.go::x", Kind: graph.EdgeReferences, FilePath: "b.go", Line: 20},
		{From: "b.go::f", To: "a.go::y", Kind: graph.EdgeReferences, FilePath: "b.go", Line: 10},
		{From: "b.go::f", To: "a.go::y", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 10},
	})
	s.AddBatch(nil, []*graph.Edge{{From: "b.go::f", To: "a.go::x", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 10}})
	show := func(edges []*graph.Edge) (out []string) {
		for _, e := range edges {
			out = append(out, fmt.Sprintf("%s %s %d", e.Kind, e.To, e.Line))
		}
		return out
	}
	// Each index that gives one of the orders by itself is dropped in turn.
	for _, index := range []string{"", "edges_by_from_line_kind", "edges_by_to"} {
		if index != "" {
			_, err := s.writerDB.Exec(`DROP INDEX ` + index)
			require.NoError(t, err)
		}
		require.NoError(t, s.WithFileEditingContextReader(t.Context(), func(_ context.Context, r graph.FileEditingContextRows) error {
			require.Equal(t, []string{"calls a.go::y 10", "calls a.go::x 10", "references a.go::y 10", "references a.go::x 20", "calls a.go::x 30"}, show(r.GetOutEdges("b.go::f")), "without %s", index)
			require.Equal(t, []string{"calls a.go::x 30", "calls a.go::x 10", "references a.go::x 20"}, show(r.GetInEdgesByNodeIDs([]string{"a.go::x"})["a.go::x"]), "without %s", index)
			return nil
		}))
	}
}

// Neither the order nor the statistics may decide how the edges are found: the
// indexes a planner would take instead hold every edge of the generation.
func TestEditingContextFindsItsEdgesByNode(t *testing.T) {
	s := saveEdgeStore(t)
	var seen []string
	t.Cleanup(func() { readStatementObserver = nil })
	for _, stats := range []struct {
		name string
		rows map[string]string
	}{
		{"fixed rows only", nil},
		{"measured with 1,000,000 edges", map[string]string{"edges_by_from_line_kind": "1000000 1001 20 3 2 1 1", "edges_by_generation": "1000000 1001", "edges_by_kind": "1000000 1001 1001"}},
		{"measured with 3,000 edges", map[string]string{"edges_by_from_line_kind": "3000 1001 5 1 1 1 1", "edges_by_generation": "3000 1001", "edges_by_kind": "3000 1001 1001"}},
		{"measured with 120 edges", map[string]string{"edges_by_from_line_kind": "120 120 50 5 4 1 1", "edges_by_generation": "120 120", "edges_by_kind": "120 120 120"}},
	} {
		setPlannerStats(t, s, stats.rows)
		for _, n := range []int{1, 50, 500} {
			ids := []string{"r/a.go::F"}
			for i := 1; i < n; i++ {
				ids = append(ids, fmt.Sprintf("r/a.go::F%d", i))
			}
			seen = nil
			readStatementObserver = func(q string) {
				if strings.Contains(q, " edges ") {
					seen = append(seen, q)
				}
			}
			require.NoError(t, s.WithFileEditingContextReader(t.Context(), func(_ context.Context, r graph.FileEditingContextRows) error {
				require.Len(t, r.GetOutEdgesByNodeIDs(ids)["r/a.go::F"], 4)
				require.Len(t, r.GetInEdgesByNodeIDs(ids)["r/a.go::F"], 3)
				return nil
			}))
			readStatementObserver = nil
			require.Len(t, seen, 2)
			require.Contains(t, planOfUnbound(t, s, seen[0]), "(view_gen=? AND from_key=?", "%s, %d nodes, outgoing", stats.name, n)
			require.Contains(t, planOfUnbound(t, s, seen[1]), "edges_by_to (view_gen=? AND to_key=?", "%s, %d nodes, incoming", stats.name, n)
		}
	}
}
