package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// With several wanted targets and several spare rows, which spare (with
// its own Meta) lands on which target must not depend on map iteration
// order: the smallest target takes the first spare, and so on.
func TestRustMountReplaceAssignsSparesInSortedTargetOrder(t *testing.T) {
	mk := func(marker string) *graph.Edge {
		return &graph.Edge{
			From: "app/tests/f.rs::run", To: "unresolved::mark",
			Kind: graph.EdgeCalls, FilePath: "app/tests/f.rs", Line: 3,
			Meta: map[string]any{"marker": marker},
		}
	}
	for i := range 16 {
		a, b := mk("a"), mk("b")
		var delta rustMountDelta
		delta.replace([]*graph.Edge{a, b}, "mark", map[string][]string{
			"z/target.rs::mark": {"root2"},
			"a/target.rs::mark": {"root1"},
			"m/target.rs::mark": {"root3"},
		})
		require.Empty(t, delta.remove)
		require.Len(t, delta.update, 2)
		require.Len(t, delta.add, 1)
		require.Equal(t, "a/target.rs::mark", a.To, "first spare takes the smallest target (run %d)", i)
		require.Equal(t, "m/target.rs::mark", b.To, "run %d", i)
		require.Equal(t, "z/target.rs::mark", delta.add[0].To, "run %d", i)
		// The copy is taken from group[0] after both spares were picked:
		// spare removal shifts the shared backing array, leaving the
		// last spare ("b") at group[0]. That aliasing is the existing
		// allocation semantics; sorted target order makes it stable.
		require.Equal(t, "b", delta.add[0].Meta["marker"], "copy comes from group[0] after spare picks (run %d)", i)
	}
}
