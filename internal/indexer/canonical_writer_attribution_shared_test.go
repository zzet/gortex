package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"go.uber.org/zap"
)

// writerWriteFixture indexes files into g under a fresh root and returns a
// watcher whose mutations are admitted explicitly.
func writerWriteFixture(t *testing.T, g graph.Store, files map[string]string) (string, *Indexer, *Watcher) {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		writeTestFile(t, filepath.Join(root, name), content)
	}
	idx := newTestIndexer(g)
	t.Cleanup(idx.Close)
	idx.SetRootPath(root)
	_, err := idx.Index(root)
	require.NoError(t, err)
	w, err := NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 5}, zap.NewNop())
	require.NoError(t, err)
	w.degradedNoFsnotify = true
	t.Cleanup(func() {
		if !w.mutationAdmissionStopped() {
			require.NoError(t, w.Stop())
		}
	})
	return root, idx, w
}
