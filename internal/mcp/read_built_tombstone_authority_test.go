//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

type readBuiltMissingTierAuthorityWatcher struct {
	*readBuiltRetirementWatcher
}

func (*readBuiltMissingTierAuthorityWatcher) TierAuthority(string) bool { return false }

func TestReadBuiltTombstoneRetainsWithoutDelegatedTierAuthority(t *testing.T) {
	const path = "main.go"
	catchUp := make(chan indexer.MutationResult)
	close(catchUp)
	f := newReadBuiltRetirementFixture(t, readBuiltHead+readBuiltOld+"\n", catchUp)
	require.NoError(t, os.Remove(f.path))

	entry, err := f.s.projectCurrentTrackedFile(f.ctx, f.ctx, f.path, path, path)
	require.NoError(t, err)
	require.NotNil(t, entry)
	require.True(t, entry.tombstone)
	require.NotNil(t, entry.readDelete)

	nodes, _ := f.s.indexer.EvictFile(path)
	require.Positive(t, nodes)
	require.False(t, f.s.indexer.IsTracked(path))
	absent, err := f.store.FilePayloadAbsentContext(f.ctx, entry.repoPrefix, path)
	require.NoError(t, err)
	require.True(t, absent)

	watcher := &readBuiltMissingTierAuthorityWatcher{f.watcher}
	require.Zero(t, watcher.TierState(f.path).Generation)
	f.s.SetWatcher(watcher)
	retained, err := f.s.projectCurrentTrackedFile(f.ctx, f.ctx, f.path, path, path)
	require.NoError(t, err)
	require.Same(t, entry, retained)
	require.Same(t, entry, pendingFileProjections.snap.Load().entries[f.key])
}
