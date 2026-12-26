//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The same library file reached through two #[path] declarations has two
// proven compilations with different super:: parents. Both parents must
// survive: go() calls each parent's mark(), whichever the walk reaches
// first in map order must not decide the result.
func TestRustMountLibraryTwoPathParentsBothKept(t *testing.T) {
	g := indexRustMounts(t, map[string]string{
		"app/Cargo.toml":    "[package]\nname = 'app'\nedition = '2021'\n",
		"app/src/lib.rs":    "pub mod left; pub mod right;",
		"app/src/left.rs":   "pub fn mark() {}\n#[path = \"shared.rs\"] pub mod shared;",
		"app/src/right.rs":  "pub fn mark() {}\n#[path = \"shared.rs\"] pub mod shared;",
		"app/src/shared.rs": "pub fn go() { super::mark(); }",
		"app/tests/t.rs":    "#[path = \"../src/shared.rs\"] mod shared;\n#[test] fn t() { shared::go(); }",
	})
	var got []string
	for _, e := range g.GetOutEdges("app/src/shared.rs::go") {
		if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
			got = append(got, e.To)
		}
	}
	slices.Sort(got)
	require.Equal(t, []string{"app/src/left.rs::mark", "app/src/right.rs::mark"}, got)
}
