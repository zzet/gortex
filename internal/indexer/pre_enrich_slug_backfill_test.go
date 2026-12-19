//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunPreEnrichResolveBackfillsBeforeFullCross(t *testing.T) {
	mi, store, call := newPreEnrichSlugFixture(t, false)
	hooks := 0

	err := mi.RunPreEnrichResolve(context.Background(), nil, func() {
		hooks++
		call.To = "unresolved::Serve"
	})

	require.NoError(t, err)
	require.Equal(t, 1, hooks)
	require.Equal(t, "b/b.go::Serve", call.To)
	require.Equal(t, "shared", store.GetNode("a/a.go::Call").WorkspaceID)
	require.Equal(t, "shared", store.GetNode("b/b.go::Serve").WorkspaceID)
}

func TestRunPreEnrichResolveFilesEscalatesCrossAfterLegacyNodeStamp(t *testing.T) {
	mi, _, call := newPreEnrichSlugFixture(t, false)
	hooks := 0

	err := mi.RunPreEnrichResolveFiles(context.Background(), []string{"c/c.go"}, func() {
		hooks++
		call.To = "unresolved::Serve"
	})

	require.NoError(t, err)
	require.Equal(t, 1, hooks)
	require.Equal(t, "b/b.go::Serve", call.To, "full migration catch-up missed an edge outside the exact file frontier")
}

func TestRunPreEnrichResolveFilesKeepsStampedGraphFileScoped(t *testing.T) {
	mi, _, call := newPreEnrichSlugFixture(t, true)
	hooks := 0

	err := mi.RunPreEnrichResolveFiles(context.Background(), []string{"c/c.go"}, func() {
		hooks++
		call.To = "unresolved::Serve"
	})

	require.NoError(t, err)
	require.Equal(t, 1, hooks)
	require.Equal(t, "unresolved::Serve", call.To, "exact cross pass leaked outside its file frontier")
}

func TestRunPreEnrichResolveFilesCanceledBeforeComputePreservesHookBoundary(t *testing.T) {
	mi, store, call := newPreEnrichSlugFixture(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hooks := 0

	err := mi.RunPreEnrichResolveFiles(ctx, []string{"c/c.go"}, func() { hooks++ })

	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, hooks)
	require.Equal(t, "unresolved::Serve", call.To)
	require.Empty(t, store.GetNode("a/a.go::Call").WorkspaceID)
}
