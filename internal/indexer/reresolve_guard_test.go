//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func TestCountPointFileEdges(t *testing.T) {
	file := &graph.Node{ID: "a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "a.go"}
	foo := &graph.Node{ID: "a.go::Foo", Kind: graph.KindFunction, Name: "Foo", FilePath: "a.go"}
	gone := &graph.Node{ID: "a.go::Gone", Kind: graph.KindFunction, Name: "Gone", FilePath: "a.go"}
	bar := &graph.Node{ID: "b.go::Bar", Kind: graph.KindFunction, Name: "Bar", FilePath: "b.go"}
	g := graph.New()
	g.AddBatch([]*graph.Node{file, foo, gone, bar}, []*graph.Edge{
		{From: foo.ID, To: bar.ID, Kind: graph.EdgeCalls, FilePath: "a.go"},
		{From: foo.ID, To: "unresolved::Baz", Kind: graph.EdgeCalls, FilePath: "a.go"},
		{From: foo.ID, To: gone.ID, Kind: graph.EdgeCalls, FilePath: "a.go"},
		{From: bar.ID, To: foo.ID, Kind: graph.EdgeCalls, FilePath: "b.go"},
		{From: bar.ID, To: gone.ID, Kind: graph.EdgeCalls, FilePath: "b.go"},
		{From: bar.ID, To: file.ID, Kind: graph.EdgeReferences, FilePath: "b.go"},
	})

	before := countPointFileEdges(g, g.GetFileNodes("a.go"), true)
	assert.Equal(t, 6, before.incident, "count an intra-file edge once")
	assert.Equal(t, 2, before.resolvedOutgoing, "do not credit an unresolved target")
	assert.Equal(t, map[string]int{foo.ID: 1, gone.ID: 2}, before.incoming)

	updated := graph.New()
	updated.AddBatch([]*graph.Node{file, foo, bar}, nil)
	freshNodes := updated.GetFileNodes("a.go")
	after := countPointFileEdges(updated, freshNodes, true)
	oldRefs, newRefs := incomingRegressionForSurvivors(before.incoming, after.incoming, freshNodes)
	assert.Equal(t, 1, oldRefs, "do not charge deleted definitions' callers as regressions")
	assert.Zero(t, newRefs, "a surviving definition can lose its last incoming edge")
}

// TestGuardResolvedEdgeRegression covers the F4.1 shape-degradation guard: a
// modify that kept its symbols but lost more than half its resolved edges
// enqueues a forced scoped re-resolve and bumps the regression counter, while
// below-floor / symbol-removal / modest-drop cases stay quiet.
func TestGuardResolvedEdgeRegression(t *testing.T) {
	idx, _, _ := newToggleIndexer(t)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 10}, zap.NewNop())
	require.NoError(t, err)

	reresolved := make(chan map[string]struct{}, 4)
	w.reconcileMu.Lock()
	w.reresolveFn = func(files map[string]struct{}) { reresolved <- files }
	w.reconcileMu.Unlock()

	// Resolved edges more than halved, symbols intact, above the floor: fires.
	before := ResolutionRegressions()
	w.guardResolvedEdgeRegression("a.go", 5, 5, 10, 2, 0, 0)
	select {
	case files := <-reresolved:
		_, ok := files["a.go"]
		assert.True(t, ok, "the degraded file must be enqueued for a forced re-resolve")
	case <-time.After(2 * time.Second):
		t.Fatal("a resolved-edge collapse must enqueue a forced re-resolve")
	}
	assert.Equal(t, before+1, ResolutionRegressions(), "the regression counter must increment")

	// None of the negatives may fire.
	base := ResolutionRegressions()
	w.guardResolvedEdgeRegression("below-floor.go", 5, 5, 3, 0, 0, 0) // resolvedBefore < floor
	w.guardResolvedEdgeRegression("symbol-removed.go", 5, 3, 10, 2, 0, 0)
	w.guardResolvedEdgeRegression("modest-drop.go", 5, 5, 10, 6, 0, 0) // dropped <= 50%
	select {
	case f := <-reresolved:
		t.Fatalf("a non-regression must not enqueue a re-resolve, got %v", f)
	case <-time.After(150 * time.Millisecond):
	}
	assert.Equal(t, base, ResolutionRegressions(), "non-regressions must not bump the counter")
}
