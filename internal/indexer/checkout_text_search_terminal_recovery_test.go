//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestCheckoutTextSearchSurvivesTerminalCoordinatorSweep(t *testing.T) {
	f := newFamilyFixture(t, "text-terminal")
	defer f.close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	const marker = "linked-terminal-coordinator-marker"
	const file = "island.go"
	id := f.automatic.CheckoutID
	worktreeWrite(t, f.worktree, file, "package a\n\n// "+marker+"\nfunc Island() {}\n")

	refresh := func() {
		t.Helper()
		ticket, err := f.lc.RequestCheckoutRefresh(ctx, id, f.worktree)
		require.NoError(t, err)
		result := awaitCheckoutRefresh(t, ticket)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed, "refresh did not confirm a usable generation")
		route, found := f.routeOf(id)
		require.True(t, found)
		require.True(t, graphview.RouteReady(route))
		require.Equal(t, uint64(route.DirtyGenerationID), result.AppliedGeneration)
	}
	refresh()
	original := lifecycleCoordinator(t, f.lc, id)
	require.True(t, original.Running())
	ready, found := f.routeOf(id)
	require.True(t, found)
	fingerprint := original.dirtyKey()
	require.NotEmpty(t, fingerprint)

	query := CheckoutTextQuery{CheckoutID: id, Query: marker}
	want := []trigram.Match{{Path: file, Line: 3, Text: "// " + marker}}
	before := viewmetrics.Read().Counters[viewmetrics.CheckoutSearcherBuiltTotal]
	first, served, err := f.lc.GrepCheckout(ctx, query)
	require.NoError(t, err)
	require.True(t, served)
	require.Equal(t, want, first)
	warm := viewmetrics.Read().Counters[viewmetrics.CheckoutSearcherBuiltTotal]
	require.Equal(t, before+1, warm, "initial search must build once")

	// Join the actor directly, leaving its registry entry for the lifecycle join.
	require.NoError(t, original.CloseContext(ctx))
	require.False(t, original.Running())
	require.Same(t, original, lifecycleCoordinator(t, f.lc, id), "the terminal actor must still be registered")
	stillTracked, found, err := f.catalog.GetCheckout(ctx, id)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, f.automatic.Incarnation, stillTracked.Incarnation)
	afterStop, found := f.routeOf(id)
	require.True(t, found)
	require.Equal(t, ready, afterStop, "the stop must preserve the exact route")

	// Use the same family reconciliation that runs in the production janitor.
	report, err := f.lc.Sweep(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, report.Coordinators)
	replacement := lifecycleCoordinator(t, f.lc, id)
	require.NotSame(t, original, replacement)
	require.True(t, replacement.Running())
	require.True(t, replacement.awaitRacyIndexHeal(10*time.Second), "replacement index refresh never joined")
	refresh()
	afterRestart, found := f.routeOf(id)
	require.True(t, found)
	require.Equal(t, ready, afterRestart, "replacement must confirm the same route")
	require.Equal(t, fingerprint, replacement.dirtyKey(), "replacement sampled different bytes")

	matches, served, err := f.lc.GrepCheckout(ctx, query)
	require.NoError(t, err)
	require.True(t, served)
	require.Equal(t, want, matches)
	assert.Zero(t, replacement.textSearchStats().Rebuilds[textRebuildFirstUse],
		"same-route coordinator replacement paid first use")
	assert.Equal(t, warm, viewmetrics.Read().Counters[viewmetrics.CheckoutSearcherBuiltTotal],
		"same-route coordinator replacement rebuilt the checkout index")

	result, err := f.lc.Untrack(ctx, f.main)
	require.NoError(t, err)
	require.Equal(t, UntrackPlanPrimaryClosure, result.Plan)
	if result.Pending {
		finishRepositoryCleanup(t, f.lc, f.mainPrefix)
	}
	_, found, err = f.catalog.GetCheckout(ctx, id)
	require.NoError(t, err)
	require.False(t, found, "untrack must retire the automatic dependent")
	_, found = f.routeOf(id)
	require.False(t, found)
	require.False(t, replacement.Running())
	matches, served, err = f.lc.GrepCheckout(ctx, query)
	require.NoError(t, err)
	require.False(t, served)
	require.Empty(t, matches)
}
