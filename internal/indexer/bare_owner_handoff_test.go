package indexer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A forced second checkout of the HEAD branch leaves no unique target, so the transfer never starts.
func TestBareOwnerRefusesADuplicateHeadWorktree(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx := t.Context()
	familyTestGit(t)(f.common, "worktree", "add", "-q", "-f", filepath.Join(f.dir, "duplicate"), "main")
	_, ok, err := f.lc.stageBareOwner(ctx, 0, f.cm.Global().ReposSnapshot()[0])
	require.ErrorIs(t, err, errBareOwnerMapping)
	require.ErrorContains(t, err, "several worktrees")
	require.False(t, ok)
	_, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
	require.NoError(t, err)
	require.False(t, found, "a transfer was staged against an ambiguous target")
}

// An interrupted Git observation says nothing about the mapping, so it must not ask for the operator.
func TestBareOwnerInterruptedObservationStaysRetryable(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	_, err := f.lc.bareOwnerMapping(t.Context(), f.bare, "src")
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		cause error
	}{{"canceled", canceled, context.Canceled}, {"deadline", expired, context.DeadlineExceeded}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.lc.bareOwnerMapping(tc.ctx, f.bare, "src")
			require.ErrorIs(t, err, tc.cause)
			require.NotErrorIs(t, err, errBareOwnerMapping)
			require.True(t, retryableBareOwnerFailure(t.Context(), err))
		})
	}
}
