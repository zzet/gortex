package indexer

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestStartupOrphanAdmissionFencesEquivalentTrack(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()
	idx := f.mi.newPerRepoIndexerForMutation(ctx, config.Default().Index)
	idx.SetRepoPrefix("Keep")

	entered, done := make(chan struct{}), make(chan error, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	go func() {
		done <- f.mi.coordinateRepositoryTopologyMutation(ctx, idx, func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("track failed before admission: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cleanupRan := false
	cleanup := func() error {
		cleanupRan = true
		return nil
	}
	require.ErrorIs(t, f.mi.PurgeUnownedStartupPrefix(ctx, "keep", func() bool { return false }, cleanup, nil), ErrStartupOrphanAdmissionBusy)
	require.False(t, cleanupRan)
	unblock()
	require.NoError(t, <-done)

	require.NoError(t, f.mi.PurgeUnownedStartupPrefix(ctx, "keep", func() bool { return false }, func() error {
		admit, err := f.mi.reserveStartupPrefix("Keep", false)
		require.ErrorIs(t, err, ErrStartupOrphanPending)
		require.Nil(t, admit)
		return nil
	}, nil))
}

func TestStartupOrphanWaiterReplaysConfiguredSeedAfterRestart(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := t.Context()
	root := f.gitRepo("waiter")
	entry := config.RepoEntry{Path: root, Name: "waiter"}
	require.NoError(t, f.cm.Global().AddRepo(entry))
	require.NoError(t, f.cm.Global().Save())
	require.NoError(t, f.store.SetFileMtime("waiter", "old.go", 7))
	const oldID = "waiter/old.go::Old"
	require.NoError(t, f.store.AddBatchChecked([]*graph.Node{{
		ID: oldID, Kind: graph.KindFunction, Name: "Old", RepoPrefix: entry.Name, FilePath: "waiter/old.go",
	}}, nil))
	require.NoError(t, f.store.ClaimStartupOrphan(ctx, "waiter"))
	f.restart()
	require.NoError(t, f.lc.Seed(ctx))

	_, found, err := f.catalog.GetDedicatedGraph(ctx, GraphIDFor(entry.Name))
	require.NoError(t, err)
	require.False(t, found)
	release, err := f.lc.PrepareStartupOrphanWaiter(ctx, entry)
	require.ErrorIs(t, err, ErrStartupOrphanPending)
	require.Nil(t, release)
	require.NotNil(t, f.store.GetNode(oldID), "restart must retain the old rows until cleanup")
	require.ErrorIs(t, f.store.PurgeRepoContext(ctx, "WAITER"), store_sqlite.ErrStartupOrphanDeferred)
	require.ErrorIs(t, f.store.RekeyRepoPrefix("waiter", "other"), store_sqlite.ErrStartupOrphanDeferred)

	require.NoError(t, f.mi.PurgeUnownedStartupPrefix(ctx, entry.Name, func() bool { return false }, func() error {
		return f.store.AdvanceStartupOrphan(ctx, entry.Name, nil)
	}, nil))
	require.Empty(t, f.store.LoadFileMtimes(entry.Name))
	func() {
		release, err = f.lc.PrepareStartupOrphanWaiter(ctx, entry)
		require.NoError(t, err)
		require.NotNil(t, release)
		defer release()
		_, err = f.mi.TrackRepoCtx(ctx, entry)
		require.NoError(t, err)
	}()
	f.assertIndexedRegistration(entry.Name, root, TrackSourceConfig)
	require.Nil(t, f.store.GetNode(oldID))
	require.NotNil(t, f.store.GetNode("waiter/waiter.go::A"), "the fresh index remains after the old cleanup joined")
	release, err = f.lc.PrepareStartupOrphanWaiter(ctx, entry)
	require.NoError(t, err)
	require.Nil(t, release)
}
