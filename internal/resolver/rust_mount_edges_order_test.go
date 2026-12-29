package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Two external globs with no local anchor used to ask each other for
// their own prefixes up to the alias depth limit (over 2^31 paths).
func TestRustMountUnknownGlobPrefixes(t *testing.T) {
	m := &rustTestModule{rustMountSite: rustMountSite{file: "tests/check.rs"}}
	m.root = m
	src := &rustMountSource{globs: []string{"external::tools", "other"}}
	idx := rustMountIndex{sources: map[rustMountSite]*rustMountSource{m.rustMountSite: src}}
	item, known := idx.lookup(m, "check")
	require.Nil(t, item)
	require.False(t, known, "unknown imports cannot disprove an existing binding")
}

// With several wanted targets and several spare rows, which spare (with
// its own Meta) lands on which target must not depend on map iteration
// order: the smallest target takes the first spare, and so on.
func TestRustMountReplaceAssignsSparesInSortedTargetOrder(t *testing.T) {
	mk := func(marker string) *graph.Edge {
		return &graph.Edge{
			From: "app/tests/f.rs::run", To: "old/" + marker + ".rs::mark",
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
		require.Equal(t, "a", a.Meta["marker"])
		require.Equal(t, "b", b.Meta["marker"])
	}
}
