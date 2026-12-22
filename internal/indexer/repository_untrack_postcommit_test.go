//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type postcommitUntrackWatcher struct {
	onRemove func(context.Context, string)
}

func (w postcommitUntrackWatcher) AddRepo(string, config.WatchConfig) error { return nil }
func (w postcommitUntrackWatcher) AddRepoContext(context.Context, string, config.WatchConfig) error {
	return nil
}
func (w postcommitUntrackWatcher) RemoveRepo(string) error {
	panic("postcommit teardown must pass the owned context")
}
func (w postcommitUntrackWatcher) RemoveRepoContext(ctx context.Context, prefix string) error {
	w.onRemove(ctx, prefix)
	return nil
}

func TestCommittedRepositoryUntrackUsesExactOwnerAndSkipsPurge(t *testing.T) {
	const prefix, nodeID = "notes", "notes/main.go::CommittedNote"
	root := t.TempDir()
	path := filepath.Join(root, "config.yaml")
	configured := &config.GlobalConfig{Repos: []config.RepoEntry{{Name: prefix, Path: root}}}
	configured.SetConfigPath(path)
	require.NoError(t, configured.Save())
	configManager, err := config.NewConfigManager(path)
	require.NoError(t, err)
	raw, err := store_sqlite.Open(filepath.Join(root, "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	raw.AddNode(&graph.Node{ID: nodeID, Name: "CommittedNote", Kind: graph.KindFunction, FilePath: "notes/main.go", RepoPrefix: prefix})
	require.NotNil(t, raw.GetNode(nodeID))
	store := &retryableRepositoryCleanupStore{Store: raw, purgeFailures: 1}
	mi := NewMultiIndexer(store, nil, nil, configManager, zap.NewNop())
	meta := &RepoMetadata{RepoPrefix: prefix, RootPath: root}
	mi.repos[prefix] = meta
	lc, err := NewCheckoutLifecycle(CheckoutLifecycleConfig{
		MultiIndexer: mi, ConfigManager: configManager, Graph: store, Logger: zap.NewNop(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lc.Close()) })
	a, err := mi.beginRepositoryUntrackAdmission(prefixOwnerWitness{prefix: prefix, root: root, meta: meta})
	require.NoError(t, err)
	defer a.release()
	require.NoError(t, a.wait(t.Context()))
	payload := committedRepositoryUntrack{admission: a, nodesRemoved: 1, edgesRemoved: 2}

	watcherCalled := false
	lc.SetWatcherSource(func() RepoWatcher {
		return postcommitUntrackWatcher{onRemove: func(ctx context.Context, removed string) {
			require.Equal(t, prefix, removed)
			require.NoError(t, ctx.Err())
			require.Nil(t, mi.GetMetadata(prefix), "watcher detaches after registry withdrawal")
			require.Nil(t, raw.GetNode(nodeID), "watcher detaches after the committed SQL")
			require.ErrorIs(t, a.claimFinalization(mi), errRepositoryUntrackInProgress)
			a.release()
			waitCtx, cancelWait := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancelWait()
			require.ErrorIs(t, a.coordinator.wait(waitCtx), context.DeadlineExceeded, "shutdown still owns the finalizer join")
			watcherCalled = true
		}}
	})

	_, _, err = lc.finishCommittedRepositoryUntrack(t.Context(), payload)
	require.ErrorIs(t, err, errPrefixOwnerChanged, "a provisional owner cannot invoke postcommit cleanup")
	foreign := &CheckoutLifecycle{mi: &MultiIndexer{}}
	_, _, err = foreign.finishCommittedRepositoryUntrack(t.Context(), payload)
	require.ErrorIs(t, err, errPrefixOwnerChanged)
	require.False(t, watcherCalled)
	require.Same(t, meta, mi.GetMetadata(prefix))

	require.NoError(t, raw.PurgeRepoContext(t.Context(), prefix))
	require.NoError(t, a.commit())
	copied := *a
	wrong := payload
	wrong.admission = &copied
	_, _, err = lc.finishCommittedRepositoryUntrack(t.Context(), wrong)
	require.ErrorIs(t, err, errPrefixOwnerChanged, "copied ownership facts do not convey the exact token")
	require.False(t, watcherCalled)
	require.Same(t, meta, mi.GetMetadata(prefix))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	nodes, edges, err := lc.finishCommittedRepositoryUntrack(ctx, payload)
	require.NoError(t, err)
	require.Equal(t, 1, nodes)
	require.Equal(t, 2, edges)
	require.True(t, watcherCalled)
	purge, vector := store.calls()
	require.Zero(t, purge, "already committed payload must not be purged again")
	require.Equal(t, 1, vector)
	persisted, err := config.LoadGlobal(path)
	require.NoError(t, err)
	require.Nil(t, persisted.FindRepoByPath(root))
	require.Nil(t, mi.GetMetadata(prefix))
	require.Nil(t, mi.existingRepositoryMutationCoordinator(prefix))
	require.NoError(t, a.coordinator.wait(t.Context()))
	_, _, err = lc.finishCommittedRepositoryUntrack(t.Context(), payload)
	require.ErrorIs(t, err, errPrefixOwnerChanged, "released committed token cannot tear down twice")
}
