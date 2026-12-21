package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// cohortStale reads a coordinator's stale mark under the lock that guards it.
func cohortStale(c *CheckoutCoordinator) bool {
	c.revisionMu.RLock()
	defer c.revisionMu.RUnlock()
	return c.cohortStale
}

const cohortTestWorkspace = "cohort-workspace"

// settledCoordinator stops one checkout's build loop and leaves its cohort
// cache described and settled.
//
// The loop is stopped for the reason runCoordinator stops it: its poll is a
// wall-clock timer, and a cycle it fires on its own describes the cohort at a
// moment the test did not order — which is exactly the mark being asserted on.
// Describing once afterwards is what a build does, and it is what makes "the
// event marked it stale" a statement about the event.
func settledCoordinator(t *testing.T, l *CheckoutLifecycle, checkoutID string) *CheckoutCoordinator {
	t.Helper()
	coordinator := lifecycleCoordinator(t, l, checkoutID)
	require.NoError(t, coordinator.Close())
	coordinator.describeDependencyCohort(context.Background())
	require.False(t, cohortStale(coordinator),
		"the coordinator's cohort was stale before the test did anything to it")
	return coordinator
}
