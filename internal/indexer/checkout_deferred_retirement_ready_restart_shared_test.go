package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func sweepUntilReadyOrphanRetired(t *testing.T, l *CheckoutLifecycle, id int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for attempt := 0; attempt < 64 && ctx.Err() == nil; attempt++ {
		_, _, err := l.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		_, found, err := l.catalog.GetViewGeneration(ctx, id)
		require.NoError(t, err)
		if !found {
			return
		}
	}
	t.Fatalf("served Ready orphan %d was not rediscovered and retired", id)
}
