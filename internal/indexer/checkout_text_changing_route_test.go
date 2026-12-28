//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search/trigram"
)

// A worktree that is being built again exchanges the layers of its route. A
// text search that meets this prepares its index again until the route stays,
// for as long as the request may wait.

// changingRoute returns a worktree with a saved file, whose route changes
// during each of the first times builds of its text index, and the number of
// those builds.
func changingRoute(t *testing.T, times int, during func(build int)) (*CheckoutLifecycle, CheckoutTextQuery, *int) {
	t.Helper()
	f := newCoordinatorFixture(t)
	worktreeWrite(t, f.worktree, "saved.go", "package fixture\n\n// "+firstLookMarker+"\n")
	c := f.coordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)

	builds := 0
	build := buildTextIndex
	t.Cleanup(func() { buildTextIndex = build })
	buildTextIndex = func(root string, paths []string) *trigram.Searcher {
		builds++
		if builds <= times {
			route := f.route()
			require.NoError(t, f.catalog.FlipCheckoutRouteSlot(t.Context(), store_sqlite.FlipCheckoutRouteSlotRequest{
				CheckoutID:         f.checkoutID,
				Slot:               store_sqlite.RouteSlotDirty,
				GenerationID:       route.DirtyGenerationID,
				State:              store_sqlite.RouteActive,
				ExpectedRouteEpoch: route.RouteEpoch,
			}))
		}
		if during != nil {
			during(builds)
		}
		return build(root, paths)
	}
	lifecycle := &CheckoutLifecycle{coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	return lifecycle, CheckoutTextQuery{CheckoutID: f.checkoutID, Query: firstLookMarker}, &builds
}

func TestTextSearchTriesAgainUntilTheRouteStays(t *testing.T) {
	lifecycle, query, builds := changingRoute(t, textRouteAttempts+2, nil)
	lifecycle.SetSearchActivationWait(time.Minute)
	answer, err := lifecycle.SearchCheckoutText(t.Context(), query)
	require.NoError(t, err)
	require.True(t, answer.Served, answer.Unserved)
	require.Equal(t, []string{"saved.go"}, grepPaths(answer.Matches))
	require.Equal(t, textRouteAttempts+3, *builds)
}

func TestTextSearchIsRefusedWhileTheRouteKeepsChanging(t *testing.T) {
	lifecycle, query, builds := changingRoute(t, math.MaxInt, nil)
	lifecycle.SetSearchActivationWait(2 * time.Second)
	begin := time.Now()
	answer, err := lifecycle.SearchCheckoutText(t.Context(), query)
	require.NoError(t, err)
	require.False(t, answer.Served)
	require.Equal(t, searchUnservedIndexing, answer.Unserved)
	require.Greater(t, *builds, textRouteAttempts)
	require.Less(t, time.Since(begin), 20*time.Second)

	// The time counts from the start of the request.
	*builds = 0
	query.Since = time.Now().Add(-time.Minute)
	answer, err = lifecycle.SearchCheckoutText(t.Context(), query)
	require.NoError(t, err)
	require.Equal(t, searchUnservedIndexing, answer.Unserved)
	require.Equal(t, textRouteAttempts, *builds)
}

func TestTextSearchOnAChangingRouteEndsWithItsRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lifecycle, query, builds := changingRoute(t, math.MaxInt, func(build int) {
		if build == textRouteAttempts+2 {
			cancel()
		}
	})
	lifecycle.SetSearchActivationWait(time.Minute)
	_, err := lifecycle.SearchCheckoutText(ctx, query)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, textRouteAttempts+2, *builds)
}
