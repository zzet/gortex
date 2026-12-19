//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/reach"
)

// A patch in one repository that adds an edge into another must retire the
// other repository's reach records too, or impact keeps answering from a
// record that misses the new caller.
func TestCrossRepoPatchInvalidatesBothRepos(t *testing.T) {
	mi, g, roots := repoTopologyFixture(t)
	reach.BuildIndex(g)
	d1, _, _, hit, _ := reach.LookupCached(g, "lib/lib.go::Hello")
	require.True(t, hit, "fixture must start from a published record")
	require.Equal(t, []string{"lib/lib.go::Local"}, reachIDs(d1))

	main := filepath.Join(roots["app"], "main.go")
	writeFile(t, main, "package app\nimport library \"example.org/library\"\nfunc Run() {}\nfunc Start() { Run(); library.Hello() }\n")
	_, err := mi.IncrementalReindexRepo("app", []string{main})
	require.NoError(t, err)
	var bound bool
	for _, e := range g.GetOutEdges("app/main.go::Start") {
		bound = bound || e.To == "lib/lib.go::Hello"
	}
	require.True(t, bound, "the patch must bind the cross-repository call")

	d1, _, _, hit, status := reach.LookupContext(t.Context(), g, "lib/lib.go::Hello")
	require.True(t, hit)
	require.False(t, status.Incomplete())
	require.ElementsMatch(t, []string{"lib/lib.go::Local", "app/main.go::Start"}, reachIDs(d1),
		"the record published before the patch was served")
}
