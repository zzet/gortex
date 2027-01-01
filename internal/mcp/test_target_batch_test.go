//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
)

type testTargetStore struct {
	*store_sqlite.Store
	batches                                   [][]string
	loads, points, pointNodes, uncheckedLoads int
	cancelClassification                      context.CancelFunc
	onNode                                    func(string)
	afterRead                                 func(int, map[string][]*graph.Edge) (bool, error)
}

func (s *testTargetStore) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	s.batches = append(s.batches, slices.Clone(ids))
	batch, err := s.Store.ReadImpactEdges(ctx, ids, q)
	if s.afterRead != nil && err == nil && !batch.Truncated {
		batch.Truncated, err = s.afterRead(len(s.batches), batch.Rows)
	}
	return batch, err
}

func (s *testTargetStore) GetNodeIDsByKindsContext(ctx context.Context, ids []string, kinds []graph.NodeKind) (map[string]struct{}, error) {
	if s.cancelClassification != nil {
		s.cancelClassification()
	}
	return s.Store.GetNodeIDsByKindsContext(ctx, ids, kinds)
}

func (s *testTargetStore) GetNode(id string) *graph.Node {
	s.pointNodes++
	if s.onNode != nil {
		s.onNode(id)
	}
	return s.Store.GetNode(id)
}

func (s *testTargetStore) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.uncheckedLoads++
	return s.Store.GetNodesByIDs(ids)
}

func (s *testTargetStore) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	s.loads++
	return s.Store.GetNodesByIDsContext(ctx, ids)
}

func (s *testTargetStore) GetInEdges(id string) []*graph.Edge {
	s.points++
	return s.Store.GetInEdges(id)
}

func newBatchTargetServer(t *testing.T, nodes []*graph.Node, edges []*graph.Edge) (*Server, *testTargetStore) {
	t.Helper()
	db, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.AddBatch(nodes, edges)
	store := &testTargetStore{Store: db}
	s := newTestTargetsServer(t)
	s.graph, s.engine = store, query.NewEngine(store)
	installContractCoreKindTestRuntime(t, s)
	return s, store
}

func targetFunc(name, file string) *graph.Node {
	return &graph.Node{ID: name, Kind: graph.KindFunction, Name: name, FilePath: file, Language: "go"}
}

func TestTestTargetBatchSharedCallers(t *testing.T) {
	ctx := withContractCoreReadErrors(t.Context())
	nodes := []*graph.Node{
		targetFunc("Helper", "api.go"), targetFunc("TestShared", "api_test.go"),
		targetFunc("TestDirect", "api_test.go"), targetFunc("TestMasked", "api_test.go"),
		{ID: "Secret", Kind: graph.KindContract, FilePath: "secret_test.go"},
	}
	edges := []*graph.Edge{
		{From: "TestShared", To: "Helper", Kind: graph.EdgeReferences},
		{From: "Seed00", To: "Helper", Kind: graph.EdgeCalls}, // cycle back to a seed
		{From: "TestDirect", To: "Seed90", Kind: graph.EdgeTests},
		{From: "TestMasked", To: "Seed91", Kind: graph.EdgeCalls, Meta: map[string]any{"via": "spring.Bean"}},
		{From: "Secret", To: "Seed91", Kind: graph.EdgeTests},
		{From: "MissingCaller", To: "Seed91", Kind: graph.EdgeCalls},
	}
	var ids []string
	for i := range 92 {
		id := fmt.Sprintf("Seed%02d", i)
		ids = append(ids, id)
		nodes = append(nodes, targetFunc(id, "api.go"))
		if i < 90 {
			edges = append(edges, &graph.Edge{From: "Helper", To: id, Kind: graph.EdgeCalls})
		}
	}
	s, store := newBatchTargetServer(t, nodes, edges)
	ids = append(ids, "Seed00", "missing", "Seed91")
	got := s.testTargetsFor(ctx, ids, 0) // default depth
	require.NoError(t, contractCoreReadError(ctx))
	require.Equal(t, 91, got.covered)
	require.Equal(t, []string{"Seed91", "missing", "Seed91"}, got.uncovered)
	require.Equal(t, []testTarget{{File: "api_test.go", Functions: []string{"TestDirect", "TestShared"}}}, got.targets)
	require.Zero(t, store.points)
	require.Equal(t, 2, store.loads, "seeds and distinct neighbors")
	require.Len(t, store.batches, 3)
	require.Len(t, store.batches[0], 92)
	require.Equal(t, []string{"TestShared"}, store.batches[2])

	// Hide only the optional bulk capability; keep the same checked view.
	plain := struct{ graph.Store }{store}
	s.graph, s.engine = plain, query.NewEngine(plain)
	require.Equal(t, s.testTargetsFor(ctx, ids, 3), got)
	require.Positive(t, store.points)
}

func batchTargetSeeds(first string) ([]string, []*graph.Node) {
	ids := []string{first}
	nodes := []*graph.Node{targetFunc(first, "api.go")}
	for i := 1; i < minTestTargetBatch; i++ {
		id := fmt.Sprintf("Other%02d", i)
		ids = append(ids, id)
		nodes = append(nodes, targetFunc(id, "api.go"))
	}
	return ids, nodes
}

func TestTestTargetBatchCapKeepsPointReadOrder(t *testing.T) {
	ids, nodes := batchTargetSeeds("A")
	nodes = append(nodes, targetFunc("Left", "api.go"), targetFunc("Right", "api.go"))
	edges := []*graph.Edge{{From: "Left", To: "A", Kind: graph.EdgeCalls}, {From: "Right", To: "A", Kind: graph.EdgeCalls}}
	for i := range 120 {
		id := fmt.Sprintf("Test%03d", i)
		nodes = append(nodes, targetFunc(id, "api_test.go"))
		edges = append(edges, &graph.Edge{From: id, To: []string{"Left", "Right"}[i%2], Kind: graph.EdgeCalls})
	}
	s, store := newBatchTargetServer(t, nodes, edges)
	ctx := withContractCoreReadErrors(t.Context())
	want := s.testTargetsFor(ctx, []string{"A"}, 2)
	require.Len(t, want.targets[0].Functions, 97)
	store.afterRead = func(_ int, rows map[string][]*graph.Edge) (bool, error) {
		slices.Reverse(rows["A"]) // a different first helper changes the capped page
		return false, nil
	}
	got := s.testTargetsFor(ctx, ids, 2)
	require.Len(t, store.batches, 2)
	require.Equal(t, want.targets, got.targets)
	require.Equal(t, ids[1:], got.uncovered)
}

func TestTestTargetBatchFallback(t *testing.T) {
	ids, nodes := batchTargetSeeds("A")
	s, store := newBatchTargetServer(t,
		append(nodes, targetFunc("Helper", "api.go"), targetFunc("TestA", "api_test.go")),
		[]*graph.Edge{{From: "Helper", To: "A", Kind: graph.EdgeCalls}, {From: "TestA", To: "Helper", Kind: graph.EdgeCalls, FilePath: "api_test.go"}})
	ctx := withContractCoreReadErrors(t.Context())
	require.Equal(t, 0, s.testTargetsFor(ctx, ids, 1).covered)
	for _, failure := range []error{nil, errors.New("read failed")} {
		store.batches, store.points = nil, 0
		store.afterRead = func(hop int, rows map[string][]*graph.Edge) (bool, error) {
			if hop == 2 {
				clear(rows)
				return failure == nil, failure
			}
			return false, nil
		}
		require.Equal(t, 1, s.testTargetsFor(ctx, ids, 2).covered)
		require.Len(t, store.batches, 2)
		require.Positive(t, store.points)
	}

	layer := graph.NewOverlayLayer()
	layer.MarkFile("api_test.go", true)
	overlay := WithOverlayView(ctx, graph.NewOverlaidView(store, layer))
	store.batches, store.points = nil, 0
	require.Zero(t, s.testTargetsFor(overlay, ids, 2).covered)
	require.Empty(t, store.batches)
}

func TestTestTargetBatchPhysicalLimit(t *testing.T) {
	// The decoder suppresses legacy structural edges to parameter nodes.
	// Even those rows must consume the scan budget before the final test link.
	const first = "A#param:x"
	ids, nodes := batchTargetSeeds(first)
	edges := []*graph.Edge{{From: "legacy", To: first, Kind: graph.EdgeImports}}
	for i := range testTargetScanLimit(len(ids)) {
		edges = append(edges, &graph.Edge{From: fmt.Sprintf("src%d", i), To: first, Kind: graph.EdgeReferences, Line: i + 1})
	}
	edges = append(edges, &graph.Edge{From: "TestLast", To: ids[len(ids)-1], Kind: graph.EdgeTests})
	s, store := newBatchTargetServer(t, append(nodes, targetFunc("TestLast", "api_test.go")), edges)
	db, err := sql.Open("sqlite", store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`UPDATE edges SET kind = ? WHERE kind = ?`, graph.EdgeImplements, graph.EdgeImports)
	require.NoError(t, err)
	require.Len(t, store.Store.GetInEdges(first), testTargetScanLimit(len(ids)))
	got := s.testTargetsFor(withContractCoreReadErrors(t.Context()), ids, 1)
	require.Len(t, store.batches, 1)
	require.Positive(t, store.points, "discard the partial snapshot")
	require.Equal(t, 1, got.covered)
	require.Equal(t, ids[:len(ids)-1], got.uncovered)
}

func TestTestTargetBatchSessionCancellation(t *testing.T) {
	// A session writer does not install withContractCoreReadErrors. Its
	// speculative edge classification must still honor the phase context.
	ids, nodes := batchTargetSeeds("owner#param:p")
	ids = append([]string{"Rust"}, ids...)
	nodes = append(nodes, &graph.Node{ID: "Rust", Kind: graph.KindFunction, Language: "rust", FilePath: "src/lib.rs"})
	s, store := newBatchTargetServer(t, append(nodes, targetFunc("TestP", filepath.Join(t.TempDir(), "api_test.go"))),
		[]*graph.Edge{{From: "TestP", To: "owner#param:p", Kind: graph.EdgeTests}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.cancelClassification = cancel
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"ids": strings.Join(ids, ",")}
	out, err := s.handleGetTestTargets(ctx, req)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, out)
	require.Len(t, store.batches, 1)
	require.Zero(t, store.points, "no per-symbol retry after cancellation")
	require.Zero(t, store.uncheckedLoads)

	// Cancel after the first Go seed's direct test was linked. Neither the
	// deferred Rust seed nor later Go seeds have been examined.
	store.cancelClassification = nil
	phase, stop := context.WithCancel(t.Context())
	defer stop()
	store.onNode = func(id string) {
		if id == "owner" {
			stop()
		}
	}
	got := s.testTargetsFor(phase, ids, 3)
	require.ErrorIs(t, phase.Err(), context.Canceled)
	require.Equal(t, 1, got.covered)
	require.Empty(t, got.uncovered)
	require.Len(t, got.runCommands, 1)
	require.Contains(t, got.runCommands[0], "TestP")
}

func TestTestTargetBatchReusesRustSeeds(t *testing.T) {
	ids, nodes := batchTargetSeeds("Seed")
	for _, n := range nodes {
		n.Language, n.FilePath = "rust", "src/lib.rs"
	}
	ids = append(ids, "Go")
	s, store := newBatchTargetServer(t, append(nodes, targetFunc("Go", "api.go")), nil)
	ctx := t.Context()
	for _, seeds := range [][]string{ids[:len(ids)-1], ids} {
		store.loads, store.pointNodes = 0, 0
		walk := newTestTargetWalk(ctx, s.engineFor(ctx), seeds, 3)
		for _, id := range seeds {
			require.Equal(t, id, walk.lookup(id).ID)
		}
		require.Equal(t, 1, store.loads)
		require.Zero(t, store.pointNodes)
		require.Empty(t, store.batches)
		require.Equal(t, seeds, s.testTargetsFor(ctx, seeds, 3).uncovered)
	}
}
