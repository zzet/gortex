//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestContractCompletedNamesAvoidRepeatedCoreAndKeepLiveScratch(t *testing.T) {
	e, counts := completedNameSelectedFixture(t)
	first := e.FindNodesByNames([]string{"Match", "Missing"})
	require.NoError(t, e.err)
	var ids []string
	for _, n := range first["Match"] {
		ids = append(ids, n.ID)
	}
	require.ElementsMatch(t, []string{"a/current.go::Match", "b/base.go::Match"}, ids)
	require.Empty(t, first["Missing"])
	// Derived scratch evidence can appear after a completed negative lookup.
	e.AddNode(&graph.Node{ID: "a/derived.go::Missing", Name: "Missing", Kind: graph.KindFunction, RepoPrefix: "a", FilePath: "a/derived.go", Meta: map[string]any{"derived": true}})
	second := e.FindNodesByNames([]string{"Match", "Missing"})
	require.NoError(t, e.err)
	require.Equal(t, first["Match"], second["Match"], "full selected node fields remain exact")
	require.Len(t, second["Missing"], 1, "negative core completion cannot freeze scratch results")
	require.Equal(t, "a/derived.go::Missing", second["Missing"][0].ID)
	third := e.FindNodesByName("Match")
	require.Equal(t, first["Match"], third)
	for _, r := range counts {
		require.Equal(t, 1, r.scoped, "each selected repository should hydrate these names exactly once")
		require.Equal(t, 1, r.decoded)
		require.Zero(t, r.broad)
	}
}
