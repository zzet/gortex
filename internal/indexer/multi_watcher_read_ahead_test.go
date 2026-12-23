//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
)

// The first save after a start must not be the one that reads the resolver's
// repository listings from disk: it would do so holding the repository lane.
func TestMultiWatcherReadsResolverInputsAheadOfTheFirstSave(t *testing.T) {
	f := newContractJobFixture(t, map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper})
	core, logs := observer.New(zap.InfoLevel)
	mw, err := NewMultiWatcher(f.mi, map[string]config.WatchConfig{"fixture": {Enabled: true, DebounceMs: 10}}, zap.New(core))
	require.NoError(t, err)
	// A held lane shows that the reads do not wait for it.
	release, ok := f.mi.TryRepositoryMutationLanes([]string{"fixture"})
	require.True(t, ok)
	defer release()
	require.NoError(t, mw.Start())
	require.Eventually(t, func() bool {
		return logs.FilterMessage("multi-watcher: resolver inputs read ahead").FilterField(zap.String("repo", "fixture")).Len() == 1
	}, 10*time.Second, 5*time.Millisecond)
	require.NoError(t, mw.Stop())
}
