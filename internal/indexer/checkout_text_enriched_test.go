//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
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

func TestTextSearchKeepsFilesLostByTheMainCheckout(t *testing.T) {
	f := newUnpublishedCommittedBaseFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.primary, "island.go")))
	require.NoError(t, os.Rename(filepath.Join(f.primary, "oldname.go"), filepath.Join(f.primary, "moved.go")))
	builderWriteFile(t, f.primary, ".gortexignore", "gone.go\n")
	builderIndex(t, f.store, f.primary)

	check := func(c *CheckoutCoordinator) {
		t.Helper()
		coordinatorReconcile(t, c)
		l := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
		require.Equal(t, []string{"island.go"}, firstLookFound(t, l, f.checkoutID, "func Island"))
		require.Equal(t, []string{"oldname.go"}, firstLookFound(t, l, f.checkoutID, "func Renamed"))
		require.Empty(t, firstLookFound(t, l, f.checkoutID, "func Gone"))
	}

	// The first request can arrive before a dedicated base is published.
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	check(c)
	require.NoError(t, c.Close())
	f.publishBase(t)
	c = f.coordinator(t, CheckoutCoordinatorConfig{})
	check(c)
	builderWriteFile(t, f.worktree, "extra.go", "package fixture\n\nfunc Extra() {}\n")
	builderGit(t, f.worktree, "add", "extra.go")
	builderGit(t, f.worktree, "commit", "-m", "unrelated worktree commit")
	check(c)
}

func TestRecoveredTextOwnerRequiresTheServingRoute(t *testing.T) {
	f := newUnpublishedCommittedBaseFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.primary, "island.go")))
	builderIndex(t, f.store, f.primary)
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	l := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	require.Equal(t, []string{"island.go"}, firstLookFound(t, l, f.checkoutID, "func Island"))
	route := f.route()
	older := route
	older.RouteEpoch--
	require.Nil(t, (*CheckoutLifecycle)(nil).RecoveredTextOwner(route, builderRepoPrefix))
	require.Nil(t, l.RecoveredTextOwner(older, builderRepoPrefix))
	require.Nil(t, l.RecoveredTextOwner(route, "other"))
	owner := l.RecoveredTextOwner(route, builderRepoPrefix)
	require.NotNil(t, owner)
	require.NotNil(t, owner("island.go"))
	require.Nil(t, owner("core.go"), "an ordinary indexed file is not recovered")

	builderWriteFile(t, f.worktree, "extra.go", "package fixture\n\nfunc Extra() {}\n")
	coordinatorReconcile(t, c)
	require.Equal(t, []string{"extra.go"}, firstLookFound(t, l, f.checkoutID, "func Extra"))
	require.Nil(t, owner("island.go"), "a batch must not keep using an older publication")
	owner = l.RecoveredTextOwner(f.route(), builderRepoPrefix)
	require.NotNil(t, owner)
	require.NotNil(t, owner("island.go"))
	c.releaseTextSearcher()
	require.Nil(t, owner("island.go"), "dropping the index revokes the batch's evidence")
}

// Recovering lost files is a best effort: when their tree can't be read, the
// search still covers the rest. A cancelled search still ends.
func TestTextSearchGoesOnWhenLostFilesCannotBeListed(t *testing.T) {
	f := newUnpublishedCommittedBaseFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.primary, "island.go")))
	builderIndex(t, f.store, f.primary)
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)

	tree := builderGit(t, f.primary, "rev-parse", "HEAD^{tree}")
	require.NoError(t, os.Remove(filepath.Join(f.primary, ".git", "objects", tree[:2], tree[2:])))

	l := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	require.Empty(t, firstLookFound(t, l, f.checkoutID, "func Island"))
	require.Equal(t, []string{"oldname.go"}, firstLookFound(t, l, f.checkoutID, "func Renamed"))
}
