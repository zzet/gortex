//go:build linux && (!gortex_indexer_sharded || gortex_indexer_shard2)

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gortexhq/fswatcher/v2"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

func TestRelationCoverageLossWatchStatus(t *testing.T) {
	for _, tc := range []struct {
		event  fswatcher.EventType
		reason string
	}{
		{fswatcher.EventCreate, "directory registration"},
		{fswatcher.EventOverflow, "overflow"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			root := canonicalTempRoot(t)
			w := newBarrierTestWatcher(t, root, config.WatchConfig{})
			w.degradedNoFsnotify = true
			t.Cleanup(func() { require.NoError(t, w.Stop()); w.indexer.Close() })
			w.publishWatchStatus()
			var mw MultiWatcher
			w.setStatusChangeCallback(mw.refreshWatchStatuses)
			mw.setWatchStatusEntry("repo", multiWatchStatusEntry{watcher: w})
			before := w.statusSnap.Load()

			event := fswatcher.WatchEvent{Types: []fswatcher.EventType{tc.event}}
			if tc.event == fswatcher.EventCreate {
				event.Path = filepath.Join(root, "child")
				require.NoError(t, os.Mkdir(event.Path, 0755))
			}
			w.handleEvent(event)
			statuses := mw.RepoWatchStatuses()
			st := statuses["repo"]
			require.Contains(t, st.StrictRelationFallbackReason, tc.reason)
			require.Empty(t, before.StrictRelationFallbackReason, "an earlier snapshot was modified")
			require.Equal(t, WatchModeLive, st.Mode)
			require.False(t, st.PollerFallback)
			require.Empty(t, degradedReasonFromSnap(statuses))

			// Later gaps and backend status updates cannot restore coverage.
			if tc.event == fswatcher.EventCreate {
				w.handleEvent(fswatcher.WatchEvent{Types: []fswatcher.EventType{fswatcher.EventOverflow}})
			}
			w.publishWatchStatus()
			require.Equal(t, st.StrictRelationFallbackReason, mw.RepoWatchStatuses()["repo"].StrictRelationFallbackReason)
		})
	}
}
