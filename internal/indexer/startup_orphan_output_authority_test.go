package indexer

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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
	}, nil))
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
	}, func() { t.Error("closed authority must not publish completion") })
	require.ErrorIs(t, err, ErrOutputMutationAuthorityClosed)
	require.False(t, called)
	require.True(t, f.store.StartupOrphanPending("gone"))
	require.Zero(t, authority.Stats().Issued)
}

func TestStartupOrphanCompletionPrecedesQueuedTrackAdmission(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	authority := NewOutputGenerationAuthority(nil)
	f.mi.SetOutputGenerationAuthority(authority)
	const prefix = "gone"
	const freshID = "gone/replacement.go::A"
	entry := config.RepoEntry{Path: f.gitRepo("replacement"), Name: prefix}

	cleanupEntered, releaseCleanup := make(chan struct{}), make(chan struct{})
	completionEntered, releaseCompletion := make(chan struct{}), make(chan struct{})
	unblockCleanup := sync.OnceFunc(func() { close(releaseCleanup) })
	unblockCompletion := sync.OnceFunc(func() { close(releaseCompletion) })
	purgeDone := make(chan error, 1)
	trackDone := make(chan error, 1)
	var joined sync.WaitGroup
	defer func() {
		cancel()
		unblockCleanup()
		unblockCompletion()
		joined.Wait()
	}()
	joined.Go(func() {
		purgeDone <- f.mi.PurgeUnownedStartupPrefix(ctx, prefix, func() bool { return false }, func() error {
			if err := f.store.ClaimStartupOrphan(ctx, prefix); err != nil {
				return err
			}
			close(cleanupEntered)
			<-releaseCleanup
			return f.store.AdvanceStartupOrphan(ctx, prefix, nil)
		}, func() {
			close(completionEntered)
			<-releaseCompletion
		})
	})

	select {
	case <-cleanupEntered:
	case err := <-purgeDone:
		t.Fatalf("cleanup exited before its claimed write: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	joined.Go(func() {
		_, err := f.mi.TrackRepoCtx(ctx, entry)
		trackDone <- err
	})
	require.Eventually(t, func() bool {
		lane, ok := f.mi.RepositoryLane(prefix)
		return ok && lane.LaneWaiting > 0
	}, 3*time.Second, time.Millisecond, "real Track did not queue behind cleanup")
	unblockCleanup()
	select {
	case <-completionEntered:
	case err := <-purgeDone:
		t.Fatalf("cleanup exited without completion publication: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	stats := authority.Stats()
	require.EqualValues(t, 1, stats.Entries[OutputEntryStartupOrphanPurge])
	require.EqualValues(t, 1, stats.Settled, "the completion callback starts after receipt settlement")
	require.Zero(t, stats.LiveOwners)
	require.False(t, f.store.StartupOrphanPending(prefix), "terminal SQLite cut is committed")
	second, err := f.mi.reserveStartupPrefix(prefix, false)
	require.ErrorIs(t, err, ErrStartupOrphanPending, "completion still holds the exact prefix reservation")
	require.Nil(t, second)
	lane, ok := f.mi.RepositoryLane(prefix)
	require.True(t, ok)
	require.Positive(t, lane.LaneWaiting, "Track is still queued while success is published")
	require.Nil(t, f.store.GetNode(freshID))
	select {
	case err := <-trackDone:
		t.Fatalf("Track finished before completion released the lane: %v", err)
	default:
	}
	unblockCompletion()
	require.NoError(t, <-purgeDone)
	require.NoError(t, <-trackDone)
	require.NotNil(t, f.store.GetNode(freshID))
}

func TestStartupOrphanCompletionWithheldOnDeferralAndReceiptFailure(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()
	authority := NewOutputGenerationAuthority(nil)
	f.mi.SetOutputGenerationAuthority(authority)
	const prefix = "gone"
	for _, tc := range []struct {
		name string
		work func() error
		want error
	}{
		{
			name: "deferred",
			work: func() error { return store_sqlite.ErrStartupOrphanDeferred },
			want: store_sqlite.ErrStartupOrphanDeferred,
		},
		{
			name: "superseded during body",
			work: func() error {
				target := legacyOutputTargetFor(outputStoreIdentity(f.mi.graph), prefix, "", "")
				newer, err := authority.Begin(ctx, OutputEntryStartupOrphanPurge, target)
				if err != nil {
					return err
				}
				newer.Abandon()
				return nil
			},
			want: ErrOutputMutationReceiptSuperseded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := f.mi.PurgeUnownedStartupPrefix(ctx, prefix, func() bool { return false }, tc.work, func() {
				t.Error("unsuccessful cleanup must not announce completion")
			})
			require.ErrorIs(t, err, tc.want)
			require.Zero(t, authority.Stats().LiveOwners)
		})
	}
}
