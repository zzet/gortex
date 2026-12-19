//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func TestBareOwnerFenceJoinsWriterAndPublisherAndRevokesOldCapabilities(t *testing.T) {
	source := graphview.RepositoryOwner{GraphID: "graph", RepoPrefix: "src", CheckoutID: "old", Incarnation: "old-inc"}
	target := graphview.RepositoryOwner{GraphID: "graph", RepoPrefix: "src", CheckoutID: "new", Incarnation: "new-inc"}
	f := &bareOwnerFence{source: source, target: target}
	writer := NewOutputGenerationAuthority(nil)
	oldOutput := legacyOutputTargetFor("live", "src", "/old", "")
	newOutput := legacyOutputTargetFor("live", "src", "/new", "")
	oldWriter, err := writer.Begin(t.Context(), OutputEntryIndexRepo, oldOutput)
	require.NoError(t, err)
	gate, err := writer.fenceBareOwnerWriters([]string{oldOutput.OwnerKey, newOutput.OwnerKey, oldOutput.prefixKey})
	require.NoError(t, err)
	require.False(t, channelClosed(gate.drained))
	for _, output := range []OutputMutationTarget{oldOutput, newOutput, legacyOutputTargetFor("live", "", "/old", ""), legacyOutputTargetFor("live", "src", "/different", "")} {
		_, err := writer.Begin(t.Context(), OutputEntryIndexRepo, output)
		require.ErrorIs(t, err, graphview.ErrRepositoryAdmissionClosed)
	}
	isolated, err := writer.Begin(t.Context(), OutputEntryIndexRepo, legacyOutputTargetFor("other", "src", "/old", ""))
	require.NoError(t, err)
	isolated.Abandon()
	require.NoError(t, oldWriter.Complete())
	require.True(t, channelClosed(gate.drained))
	runtime := &dedicatedBaseRuntime{}
	old := publicationOwner(source)
	require.NoError(t, runtime.RegisterDedicatedBaseOwner("graph", old))
	done, oldSlot, err := runtime.admitOwnerState(t.Context(), "graph", old, nil)
	require.NoError(t, err)
	f.publisher, err = runtime.fenceBareOwnerPublisher(f)
	require.NoError(t, err)
	require.False(t, channelClosed(f.publisher))
	require.Error(t, runtime.replaceBareOwnerPublisher(f, target, true))
	done()
	require.True(t, channelClosed(f.publisher))
	require.Error(t, runtime.RegisterDedicatedBaseOwner("graph", publicationOwner(target)))
	require.Error(t, runtime.FinalizeDedicatedBaseOwner("graph", old, f.publisher))
	require.NoError(t, runtime.replaceBareOwnerPublisher(f, target, true))
	_, _, err = runtime.admitOwnerState(t.Context(), "graph", old, oldSlot)
	require.Error(t, err)
	_, _, err = runtime.admitOwnerState(t.Context(), "graph", publicationOwner(target), nil)
	require.Error(t, err)
}

func TestBareOwnerReloadWaitsForAdmittedMutableReaderWriterAndPublisher(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, f.lc.RegisterRepositoryOwner(ctx, f.graphID))
	reader, err := f.lc.AcquireRepositoryRead(f.graphID)
	require.NoError(t, err)
	defer reader.Release()
	immutable := f.lc.ViewLeases().Acquire(f.oldGeneration)
	defer immutable.Release()
	runtime := f.lc.DedicatedBasePublisherRuntime().(*DedicatedBaseRuntime)
	old := store_sqlite.DedicatedBaseOwner{CheckoutID: "bare-checkout", Incarnation: "bare-incarnation"}
	release, slot, err := runtime.admitOwnerState(ctx, f.graphID, old, nil)
	require.NoError(t, err)
	defer release()
	output := legacyOutputTargetFor(outputStoreIdentity(f.mi.graph), "src", f.bare, "")
	writer, err := f.mi.outputGenerationAuthority().Begin(ctx, OutputEntryIndexRepo, output)
	require.NoError(t, err)
	defer writer.Abandon()
	lane := f.mi.repositoryMutationCoordinator("src")
	laneRelease, acquired := lane.tryExclusive(OutputEntryIndexRepo)
	require.True(t, acquired)
	// Register the release once so the failure path can also unblock the reload.
	laneRelease = sync.OnceFunc(laneRelease)
	defer laneRelease()
	done := make(chan error, 1)
	go func() { _, err := f.lc.ApplyReload(ctx); done <- err }()
	require.Eventually(t, func() bool { return f.lc.RepositoryAdmissionClosed("src") }, 5*time.Second, time.Millisecond)
	_, err = f.lc.AcquireRepositoryRead(f.graphID)
	require.ErrorIs(t, err, graphview.ErrRepositoryAdmissionClosed)
	_, err = f.mi.outputGenerationAuthority().Begin(ctx, OutputEntryIndexRepo, output)
	require.ErrorIs(t, err, graphview.ErrRepositoryAdmissionClosed)
	_, _, err = runtime.admitOwnerState(ctx, f.graphID, old, slot)
	require.Error(t, err)
	requested, err := f.lc.refViewManager("src", nil)
	require.Nil(t, requested)
	require.Error(t, err)
	require.ErrorIs(t, lane.runExclusive(ctx, func() error { return nil }), graphview.ErrRepositoryAdmissionClosed)
	for _, finish := range []func(){reader.Release, writer.Abandon, laneRelease} {
		finish()
		record, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, store_sqlite.BareOwnerDraining, record.Phase)
	}
	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.True(t, f.lc.ViewLeases().InUse(f.oldGeneration))
	_, _, err = runtime.admitOwnerState(ctx, f.graphID, old, slot)
	require.Error(t, err)
	reader, err = f.lc.AcquireRepositoryRead(f.graphID)
	require.NoError(t, err)
	reader.Release()
}
