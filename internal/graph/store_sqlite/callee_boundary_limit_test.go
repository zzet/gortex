package store_sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Regression: with limit 1, a resolved call (and a derive reference)
// ahead of the unresolved handler must not spend the only admission
// slot — non-boundary rows are compacted before the limit through the
// SQLite metadata projection, without changing the scan budget.
func TestCalleeBoundariesContextLimitOneResolvedCallDoesNotHideBoundary(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "callee_boundary.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	seed := &graph.Node{ID: "src/lib.rs::S", Kind: graph.KindFunction, Name: "S", FilePath: "src/lib.rs", Language: "rust"}
	real := &graph.Node{ID: "src/lib.rs::Real", Kind: graph.KindFunction, Name: "Real", FilePath: "src/lib.rs", Language: "rust"}
	edges := []*graph.Edge{
		{From: seed.ID, To: real.ID, Kind: graph.EdgeCalls, FilePath: "src/lib.rs", Line: 1},
		{From: seed.ID, To: "unresolved::thiserror::Error", Kind: graph.EdgeReferences, FilePath: "src/lib.rs", Line: 2,
			Meta: map[string]any{"via": "derive", "rust_type_path": "thiserror::Error", "ref_context": "static_access"}},
		{From: seed.ID, To: "unresolved::handler", Kind: graph.EdgeCalls, FilePath: "src/lib.rs", Line: 3},
	}
	s.AddBatch([]*graph.Node{seed, real}, edges)

	ctx := context.Background()
	boundaries, truncated := graph.CalleeBoundariesContext(ctx, s, []string{seed.ID}, 1)
	require.False(t, truncated, "resolved/derive rows must not cause false truncation")
	require.Len(t, boundaries, 1, "boundaries: %+v", boundaries)
	require.Equal(t, "handler", boundaries[0].Target)
	require.Equal(t, graph.BoundaryDynamicDispatch, boundaries[0].Reason)

	ordinary := graph.CalleeBoundaries(s, []string{seed.ID}, 1)
	require.Len(t, ordinary, 1, "ordinary boundaries: %+v", ordinary)
	require.Equal(t, "handler", ordinary[0].Target)
}
