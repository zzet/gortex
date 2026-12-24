//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Enriching the main checkout changes its graph again and again, for minutes
// in a large project. From the main checkout, a worktree's text index only
// takes the list of files.
func TestTextIndexStaysValidWhileTheMainCheckoutIsEnriched(t *testing.T) {
	var main *store_sqlite.Store
	lifecycle, query, builds := changingRoute(t, 0, func(build int) {
		before := main.PayloadInputRevision()
		main.AddNode(&graph.Node{
			ID:         fmt.Sprintf("%s/core.go::Enriched%d", builderRepoPrefix, build),
			Kind:       graph.KindFunction,
			Name:       fmt.Sprintf("Enriched%d", build),
			FilePath:   builderRepoPrefix + "/core.go",
			RepoPrefix: builderRepoPrefix,
		})
		require.NotEqual(t, before, main.PayloadInputRevision(), "fixture: nothing was written")
	})
	main = lifecycle.coordinators[query.CheckoutID].store.AtGeneration(0)

	answer, err := lifecycle.SearchCheckoutText(t.Context(), query)
	require.NoError(t, err)
	require.Equal(t, []string{"saved.go"}, grepPaths(answer.Matches))
	require.Equal(t, 1, *builds)
}

func TestTextIndexIsBuiltAgainWhenTheListOfFilesHasChanged(t *testing.T) {
	var main *store_sqlite.Store
	lifecycle, query, builds := changingRoute(t, 0, func(build int) {
		if build == 1 {
			require.NoError(t, main.DeleteFileMetasByFiles(builderRepoPrefix, []string{builderRepoPrefix + "/island.go"}))
		}
	})
	c := lifecycle.coordinators[query.CheckoutID]
	main = c.store.AtGeneration(0)

	answer, err := lifecycle.SearchCheckoutText(t.Context(), query)
	require.NoError(t, err)
	require.Equal(t, []string{"saved.go"}, grepPaths(answer.Matches))
	require.Equal(t, 2, *builds)
	require.NotContains(t, c.textState.corpus.paths(), "island.go")
}
