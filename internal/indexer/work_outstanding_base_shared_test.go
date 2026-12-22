package indexer

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// workTestRepo writes a two-function Go repository and the config entry that
// tracks it as "repo".
func workTestRepo(t *testing.T) (config.RepoEntry, *config.ConfigManager) {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "main.go"), "package sample\nfunc Alpha() {}\nfunc Beta() { Alpha() }\n")
	entry := config.RepoEntry{Path: root, Name: "repo"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	return entry, cm
}

// workTestSeed indexes the repository once, the way a completed track leaves
// it, and returns the mtimes a restart would read back.
func workTestSeed(t *testing.T, store *store_sqlite.Store, cm *config.ConfigManager) map[string]int64 {
	t.Helper()
	seed := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	_, err := seed.IndexAll()
	require.NoError(t, err)
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found, "the seed index stored no freshness row")
	return seed.GetIndexer("repo").FileMtimes()
}

// reconcileRoute returns the route and reason the restart logged.
func reconcileRoute(t *testing.T, logs *observer.ObservedLogs) (route, reason string) {
	t.Helper()
	entries := logs.FilterMessage("daemon: reconciled repo from snapshot").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	route, _ = fields["route"].(string)
	reason, _ = fields["reason"].(string)
	return route, reason
}

func restartReconcile(t *testing.T, store *store_sqlite.Store, cm *config.ConfigManager, entry config.RepoEntry, prior map[string]int64) (*IndexResult, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	restarted := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.New(core))
	result, err := restarted.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result, logs
}

// coldTrackThenDie runs the warmup-shaped cold index of repo into store —
// deferGlobalPasses + deferResolve, exactly what BeginParallelBatch applies to
// every per-repo Indexer — and returns without running any deferred pass,
// modelling a daemon killed between the coordinated bulk flush and
// RunDeferredPassesAll.
func coldTrackThenDie(t *testing.T, store graph.Store, repo, prefix string, spy *spyEnrichProvider) {
	t.Helper()
	idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix(prefix)
	idx.SetSemanticManager(newSpyManager(spy))
	idx.SetDeferGlobalPasses(true)
	idx.SetDeferResolve(true)
	_, err := idx.Index(repo)
	require.NoError(t, err)
	require.Empty(t, spy.invoked(),
		"the batch-deferred cold track must not run enrichment inline")
	require.True(t, idx.pendingEnrich.Load(),
		"the cold track arms the in-memory gate — which dies with the process")
	// Process killed here: idx is dropped, no deferred pass ever runs.
}

// dropIndexStateRow deletes the freshness row behind the store's back, as a
// first index cut before its publish leaves it.
func dropIndexStateRow(t *testing.T, store *store_sqlite.Store, prefix string) {
	t.Helper()
	db, err := sql.Open("sqlite", store.Path()+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM repo_index_state WHERE repo_prefix = ?`, prefix)
	require.NoError(t, db.Close())
	require.NoError(t, err)
}
