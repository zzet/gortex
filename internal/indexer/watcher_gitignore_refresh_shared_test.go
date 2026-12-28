package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

// No native event delivery or timers are required: these are the production
// backend/admission predicates and the real synchronous point producer.
func newGitignoreRefreshWatcher(t *testing.T, tracked, initialIgnoreDir, initialPatterns string) (*MultiIndexer, *Watcher, <-chan error) {
	t.Helper()
	writeFile(t, filepath.Join(tracked, "keep.go"), "package app\n\nfunc Kept() {}\n")
	if initialIgnoreDir != "" {
		require.NoError(t, os.WriteFile(filepath.Join(initialIgnoreDir, ".gitignore"), []byte(initialPatterns), 0o644))
	}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: tracked, Name: "app"}})
	mi := NewMultiIndexer(graph.New(), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err := mi.IndexAll()
	require.NoError(t, err)
	mw, err := NewConfigManagedMultiWatcher(mi, map[string]config.WatchConfig{"app": cm.GetRepoConfig("app").Watch}, zap.NewNop())
	require.NoError(t, err)
	w := mw.watchers["app"]
	require.NotNil(t, w)
	w.degradedNoFsnotify = true // Stop joins work without an unstarted native loop.
	t.Cleanup(func() { require.NoError(t, w.Stop()) })
	require.NotEmpty(t, mi.graph.FindNodesByName("Kept"))
	reconciled := make(chan error, 8)
	w.reconcileFn = func() {
		_, err := mi.IncrementalReindexRepo("app", nil)
		reconciled <- err
	}
	return mi, w, reconciled
}

func awaitGitignoreReconcile(t *testing.T, reconciled <-chan error) {
	t.Helper()
	select {
	case err := <-reconciled:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("policy-change reconcile did not finish")
	}
}

// awaitBackendExclusion waits until the backend filter drops path. The filter
// may reuse a policy check for excludePolicyReuse.
func awaitBackendExclusion(t *testing.T, filter *watcherExcludeFilter, path, message string) {
	t.Helper()
	require.Eventually(t, func() bool { return !filter.ShouldInclude(path) }, 30*time.Second, 5*time.Millisecond, message)
}
