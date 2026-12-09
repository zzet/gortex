package indexer

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func TestParkedToolPointSurvivesReversibleRepositoryUntrack(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	direct := filepath.Join(root, "direct.go")
	writeTestFile(t, direct, "package main\nfunc Target() {}\n")
	store := openTestSqlite(t)
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	tracked, err := mi.TrackRepoCtx(ctx, config.RepoEntry{Path: root, Name: "repo"})
	require.NoError(t, err)
	require.NotNil(t, tracked)
	owner, err := mi.registeredOwnerForExactRoot(ctx, tracked.RepoPrefix, root)
	require.NoError(t, err)
	idx := mi.GetIndexer(owner.prefix)
	require.NotNil(t, idx)
	require.Same(t, mi, idx.repositoryMutationOwner)

	multi, err := NewMultiWatcher(mi, map[string]config.WatchConfig{
		owner.prefix: {Enabled: true, DebounceMs: 5},
	}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, multi.Stop()) })
	watcher := multi.watchers[owner.prefix]
	require.NotNil(t, watcher)
	require.Same(t, idx, watcher.currentMutationIndexer())
	// Give the real configured watcher its tool lane without native echoes,
	// following the existing daemon-owned coalescence fixture.
	watcher.degradedNoFsnotify = true
	multi.started[owner.prefix] = true

	entered := make(chan struct{})
	unblock := make(chan struct{})
	finishDirect := sync.OnceFunc(func() { close(unblock) })
	var enterOnce sync.Once
	idx.incrementalCatchupHook = func(kind string, _ []string) {
		if kind == "resolve" {
			enterOnce.Do(func() {
				close(entered)
				<-unblock
			})
		}
	}
	writeTestFile(t, direct, "package main\nfunc Target() {}\nfunc Direct() { Target() }\n")
	directDone := make(chan struct{})
	var directErr error
	go func() {
		defer close(directDone)
		directErr = idx.IndexFile(direct)
	}()
	t.Cleanup(func() {
		finishDirect()
		select {
		case <-directDone:
		case <-time.After(5 * time.Second):
			t.Error("owned direct mutation did not join")
		}
	})
	select {
	case <-entered:
	case <-directDone:
		t.Fatalf("IndexFile returned before its resolver was held: %v", directErr)
	case <-ctx.Done():
		t.Fatal("IndexFile did not reach its lane-held resolver")
	}
	coordinator := idx.repositoryMutations()
	status := coordinator.laneStatus(owner.prefix, time.Now())
	require.NotNil(t, status.Holder)
	require.Equal(t, string(OutputEntryIndexFile), status.Holder.Kind)

	follower := filepath.Join(root, "follower.go")
	followerClaimed := make(chan struct{})
	markFollowerClaimed := sync.OnceFunc(func() { close(followerClaimed) })
	watcher.pointMutationClaimed = func(path string) {
		if path == follower {
			markFollowerClaimed()
		}
	}
	writeTestFile(t, follower, "package main\nfunc Follower() { Target() }\n")
	ticket, err := multi.EnqueueToolMutation(ctx, follower)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	slots := watcher.mutationSlots()
	require.Eventually(t, func() bool {
		watcher.mu.Lock()
		defer watcher.mu.Unlock()
		ready := watcher.readyToolPoints.byPath[ticket.Path]
		return len(slots) == 0 && ready != nil && ready.generation == ticket.Generation && watcher.drainingToolPoints
	}, 3*time.Second, time.Millisecond, "fired tool generation must park behind this IndexFile before cohort admission")

	lease, err := mi.beginRepositoryUntrackAdmission(owner)
	require.NoError(t, err)
	t.Cleanup(lease.release)
	require.Same(t, coordinator, lease.coordinator)
	require.Same(t, owner.meta, mi.GetMetadata(owner.prefix), "the reservation captures metadata before the admitted edit finishes")
	finishDirect()
	select {
	case <-directDone:
		require.NoError(t, directErr)
	case <-ctx.Done():
		t.Fatal("IndexFile did not release its lane")
	}
	refreshed := mi.GetMetadata(owner.prefix)
	require.NotNil(t, refreshed)
	require.NotSame(t, owner.meta, refreshed, "the admitted IndexFile must refresh the metadata without replacing its registration")
	require.NotNil(t, owner.meta.Identity)
	require.Same(t, owner.meta.Identity, refreshed.Identity)
	require.Same(t, idx, mi.GetIndexer(owner.prefix))
	require.Equal(t, owner.root, refreshed.RootPath)
	require.NotNil(t, store.GetNode(owner.prefix+"/direct.go::Direct"), "the admitted mutation must publish before the drain is verified")
	require.NoError(t, lease.wait(ctx), "the previous real mutation must drain while the reversible fence stays owned")
	require.Same(t, refreshed, lease.expected.meta)
	require.Same(t, refreshed, mi.GetMetadata(owner.prefix))
	require.ErrorIs(t, coordinator.runExclusive(ctx, func() error {
		t.Error("a new mutation ran while the reversible fence was held")
		return nil
	}), errRepositoryUntrackInProgress)

	select {
	case <-followerClaimed:
	case <-ctx.Done():
		t.Fatal("parked follower did not reach its point attempt while the fence was held")
	}

	// A refused publication must not consume this already-fired tool receipt.
	// Keep the fence held after the original lane wake so this detects the
	// terminal response itself, without requiring the retry strategy to use
	// a particular queue or timer.
	quiet := time.NewTimer(500 * time.Millisecond)
	defer quiet.Stop()
	select {
	case result := <-ticket.Done:
		require.ErrorIs(t, result.Err, errRepositoryUntrackInProgress)
		require.Equal(t, ticket.Generation, result.RequestedGeneration)
		t.Fatal("the sole parked tool receipt was dropped while untrack could still roll back")
	case <-quiet.C:
	case <-ctx.Done():
		t.Fatal("caller deadline expired while checking the reversible fence")
	}
	id := owner.prefix + "/follower.go::Follower"
	require.Nil(t, store.GetNode(id), "follower must not enter the graph under the reversible fence")
	lease.release()
	require.Same(t, refreshed, mi.GetMetadata(owner.prefix), "rollback keeps the same refreshed registration")

	result := awaitMutationSetTicket(t, ticket)
	require.NoError(t, result.Err)
	require.True(t, result.Reindexed)
	require.Equal(t, ticket.Generation, result.RequestedGeneration)
	require.Equal(t, ticket.Generation, result.AppliedGeneration)
	require.NotNil(t, store.GetNode(id))
	edges := store.GetOutEdges(id)
	require.Len(t, edges, 1)
	require.Equal(t, owner.prefix+"/direct.go::Target", edges[0].To)
}
