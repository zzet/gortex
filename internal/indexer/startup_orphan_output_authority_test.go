package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

func TestStartupOrphanCleanupSettlesRootlessOutputReceipt(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()
	authority := NewOutputGenerationAuthority(graphview.NewLeaseManager())
	f.mi.SetOutputGenerationAuthority(authority)
	const prefix = "gone"
	const oldID = "gone/old.go::Old"
	require.NoError(t, f.store.AddBatchChecked([]*graph.Node{{
		ID: oldID, Kind: graph.KindFunction, Name: "Old", RepoPrefix: prefix, FilePath: "gone/old.go",
	}}, nil))

	require.NoError(t, f.mi.PurgeUnownedStartupPrefix(ctx, prefix, func() bool { return false }, func() error {
		live := authority.Stats()
		require.EqualValues(t, 1, live.Entries[OutputEntryStartupOrphanPurge])
		require.EqualValues(t, 1, live.LiveOwners)
		require.Zero(t, live.Settled)
		require.Zero(t, live.Witnessed)
		target := legacyOutputTargetFor(outputStoreIdentity(f.mi.graph), prefix, "", "")
		authority.mu.Lock()
		_, found := authority.owners[target.OwnerKey]
		authority.mu.Unlock()
		require.True(t, found, "the admitted receipt uses the exact rootless store/prefix owner")
		require.NoError(t, f.store.ClaimStartupOrphan(ctx, prefix))
		return f.store.AdvanceStartupOrphan(ctx, prefix, nil)
	}))
	require.Nil(t, f.store.GetNode(oldID))
	require.False(t, f.store.StartupOrphanPending(prefix))
	stats := authority.Stats()
	require.EqualValues(t, 1, stats.Issued)
	require.EqualValues(t, 1, stats.Settled)
	require.Zero(t, stats.Superseded)
	require.Zero(t, stats.Witnessed)
	require.Zero(t, stats.LiveOwners)
}

func TestStartupOrphanCleanupRefusesClosedOutputAuthority(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()
	authority := NewOutputGenerationAuthority(nil)
	f.mi.SetOutputGenerationAuthority(authority)
	authority.Close()
	require.NoError(t, f.store.ClaimStartupOrphan(ctx, "gone"))

	called := false
	err := f.mi.PurgeUnownedStartupPrefix(ctx, "gone", func() bool { return false }, func() error {
		called = true
		return f.store.AdvanceStartupOrphan(ctx, "gone", nil)
	})
	require.ErrorIs(t, err, ErrOutputMutationAuthorityClosed)
	require.False(t, called)
	require.True(t, f.store.StartupOrphanPending("gone"))
	require.Zero(t, authority.Stats().Issued)
}
