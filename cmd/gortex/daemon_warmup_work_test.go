package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func openWarmupWorkStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func globalWorkRow(t *testing.T, store *store_sqlite.Store) (graph.RepoWork, bool) {
	t.Helper()
	return graph.FindRepoWork(store.RepoWork(""), graph.RepoWorkGlobalPasses)
}

// A repository whose deferred passes an interrupted start re-armed did no
// file work, yet the workspace passes owe it a run.
func TestReconcileResultChangedCountsRearmedPasses(t *testing.T) {
	assert.False(t, reconcileResultChanged(nil))
	assert.False(t, reconcileResultChanged(&indexer.IndexResult{RepoPrefix: "r"}), "a clean warm no-op")
	assert.True(t, reconcileResultChanged(&indexer.IndexResult{RepoPrefix: "r", StaleFileCount: 1}))
	assert.True(t, reconcileResultChanged(&indexer.IndexResult{RepoPrefix: "r", FullRetrack: true}))
	assert.True(t, reconcileResultChanged(&indexer.IndexResult{RepoPrefix: "r",
		RearmedDeferredPasses: []string{graph.DeferredPassEnrich, graph.DeferredPassResolve}}))
	assert.False(t, reconcileResultChanged(&indexer.IndexResult{RepoPrefix: "r",
		RearmedDeferredPasses: []string{graph.DeferredPassEnrich}}),
		"re-armed enrichment runs through the pending count, not the changed path")
}

// The workspace record lives from the moment warmup knows what changed until
// the end-of-batch passes finish; a startup that finds one left behind owes
// its repositories the passes again, and the resume counts toward the bound.
func TestWarmupGlobalWorkLifecycle(t *testing.T) {
	t.Run("begin_then_end", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		w := newWarmupGlobalWork(store, zap.NewNop())
		_, _, ok := w.resume(nil)
		require.False(t, ok, "nothing to resume on a clean store")
		w.begin(map[string]struct{}{"b": {}, "a": {}}, false)
		row, found := globalWorkRow(t, store)
		require.True(t, found)
		assert.Equal(t, []string{"a", "b"}, row.Passes)
		assert.Empty(t, row.Phase)
		w.end()
		_, found = globalWorkRow(t, store)
		assert.False(t, found)
	})

	t.Run("resume_scoped_counts_an_attempt", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		newWarmupGlobalWork(store, zap.NewNop()).begin(map[string]struct{}{"a": {}, "gone": {}}, false)
		// Killed here. The next startup:
		w := newWarmupGlobalWork(store, zap.NewNop())
		prefixes, whole, ok := w.resume(func(prefix string) bool { return prefix != "gone" })
		require.True(t, ok)
		assert.False(t, whole)
		assert.Equal(t, []string{"a"}, prefixes, "an untracked prefix is not resumed")
		row, _ := globalWorkRow(t, store)
		assert.Equal(t, 1, row.Attempts)
	})

	t.Run("resume_whole_workspace", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		newWarmupGlobalWork(store, zap.NewNop()).begin(nil, true)
		_, whole, ok := newWarmupGlobalWork(store, zap.NewNop()).resume(nil)
		require.True(t, ok)
		assert.True(t, whole)
	})

	t.Run("cancelled_startup_restores_the_attempt", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		newWarmupGlobalWork(store, zap.NewNop()).begin(map[string]struct{}{"a": {}}, false)
		w := newWarmupGlobalWork(store, zap.NewNop())
		_, _, ok := w.resume(nil)
		require.True(t, ok)
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		w.settle(cancelled)
		row, _ := globalWorkRow(t, store)
		assert.Equal(t, 0, row.Attempts, "a graceful stop counted as an interrupted attempt")

		w = newWarmupGlobalWork(store, zap.NewNop())
		_, _, ok = w.resume(nil)
		require.True(t, ok)
		w.settle(context.Background())
		row, _ = globalWorkRow(t, store)
		assert.Equal(t, 1, row.Attempts, "a startup that died without cancelling keeps its count")
	})

	t.Run("past_the_bound_forces_nothing", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		newWarmupGlobalWork(store, zap.NewNop()).begin(map[string]struct{}{"a": {}}, false)
		require.NoError(t, store.SetRepoWorkAttempts("", graph.RepoWorkGlobalPasses, graph.RepoWorkRecoveryLimit))
		_, _, ok := newWarmupGlobalWork(store, zap.NewNop()).resume(nil)
		assert.False(t, ok)
		_, found := globalWorkRow(t, store)
		assert.True(t, found, "the record stays so status can report it")
	})

	t.Run("loads_join_the_record_an_earlier_startup_left", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		newWarmupGlobalWork(store, zap.NewNop()).begin(map[string]struct{}{"a": {}}, false)
		// Three startups stopped while they load their repositories.
		for range graph.RepoWorkRecoveryLimit {
			w := newWarmupGlobalWork(store, zap.NewNop())
			require.NoError(t, w.owe("b"))
			require.NoError(t, w.owe("a"))
			stopped, stop := context.WithCancel(context.Background())
			stop()
			w.settle(stopped)
		}
		row, found := globalWorkRow(t, store)
		require.True(t, found)
		assert.Equal(t, []string{"a", "b"}, row.Passes)
		assert.Equal(t, 0, row.Attempts, "a startup that never reached the passes used up an attempt")
		prefixes, whole, ok := newWarmupGlobalWork(store, zap.NewNop()).resume(nil)
		require.True(t, ok)
		assert.False(t, whole)
		assert.Equal(t, []string{"a", "b"}, prefixes)
	})

	t.Run("a_new_repository_restarts_a_used_up_count", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		newWarmupGlobalWork(store, zap.NewNop()).begin(map[string]struct{}{"a": {}}, false)
		require.NoError(t, store.SetRepoWorkAttempts("", graph.RepoWorkGlobalPasses, graph.RepoWorkRecoveryLimit))

		require.NoError(t, newWarmupGlobalWork(store, zap.NewNop()).owe("a"))
		row, _ := globalWorkRow(t, store)
		assert.Equal(t, graph.RepoWorkRecoveryLimit, row.Attempts, "a repository already in the record restarted the count")

		require.NoError(t, newWarmupGlobalWork(store, zap.NewNop()).owe("b"))
		// Killed here. The next startup:
		prefixes, _, ok := newWarmupGlobalWork(store, zap.NewNop()).resume(nil)
		require.True(t, ok, "b was never tried and is not resolved")
		assert.Equal(t, []string{"a", "b"}, prefixes)
	})

	t.Run("own_loads_are_not_resumed", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		w := newWarmupGlobalWork(store, zap.NewNop())
		require.NoError(t, w.owe("a"))
		_, _, ok := w.resume(nil)
		assert.False(t, ok, "a startup took its own record for an interrupted one")
	})

	t.Run("loads_keep_a_whole_workspace_record", func(t *testing.T) {
		store := openWarmupWorkStore(t)
		newWarmupGlobalWork(store, zap.NewNop()).begin(nil, true)
		require.NoError(t, newWarmupGlobalWork(store, zap.NewNop()).owe("a"))
		row, _ := globalWorkRow(t, store)
		assert.Equal(t, graph.GlobalPassesPhaseWorkspace, row.Phase)
		assert.Empty(t, row.Passes)
	})

	t.Run("store_without_the_capability", func(t *testing.T) {
		w := newWarmupGlobalWork(nil, nil)
		_, _, ok := w.resume(nil)
		assert.False(t, ok)
		assert.NoError(t, w.owe("a"))
		w.begin(map[string]struct{}{"a": {}}, false)
		w.end()
		w.settle(context.Background())
	})
}

// Status surfaces read the same records: daemon status filters them to the
// listed repositories, and `gortex repos` labels the freshness cell.
func TestWorkOutstandingStatusSurfaces(t *testing.T) {
	store := openWarmupWorkStore(t)
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "a", Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseReplace}))
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "b", Kind: graph.RepoWorkDeferredPasses,
		Passes: []string{graph.DeferredPassResolve, graph.DeferredPassEnrich}}))
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "untracked", Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseReplace}))
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{Kind: graph.RepoWorkGlobalPasses, Passes: []string{"a"}}))

	work := daemon.WorkOutstandingFor(store, trackedPrefixFilter([]daemon.TrackedRepoStatus{{Prefix: "a"}, {Prefix: "b"}}))
	assert.Equal(t, []string{
		"workspace: workspace passes pending for 1 repository",
		"a: recovering: interrupted re-track",
		"b: deferred passes pending: [enrich, resolve]",
	}, workOutstandingLines(work))
	assert.Len(t, daemon.WorkOutstandingFor(store, trackedPrefixFilter(nil)), 4,
		"an unknown repo table hides nothing")

	label, stopped := workOutstandingLabel(daemon.WorkOutstandingFromRows(store.RepoWork("a"), nil))
	assert.Equal(t, "recovering", label)
	assert.False(t, stopped)
	label, _ = workOutstandingLabel(daemon.WorkOutstandingFromRows(store.RepoWork("b"), nil))
	assert.Equal(t, "passes pending", label)
	require.NoError(t, store.SetRepoWorkAttempts("a", graph.RepoWorkRetrack, graph.RepoWorkRecoveryLimit))
	label, stopped = workOutstandingLabel(daemon.WorkOutstandingFromRows(store.RepoWork("a"), nil))
	assert.Equal(t, "recovery stopped", label)
	assert.True(t, stopped)
	assert.Equal(t, "recovery stopped", freshnessCell(repoStatus{Indexed: true,
		WorkOutstanding: daemon.WorkOutstandingFromRows(store.RepoWork("a"), nil)}, false))
}

// warmupWorkBoot runs one startup over store: a fresh multi-indexer, as after
// a restart, and the production warmup.
func warmupWorkBoot(t *testing.T, store *store_sqlite.Store, cm *config.ConfigManager) *observer.ObservedLogs {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	idx := indexer.New(store, reg, config.Default().Index, logger)
	mi := indexer.NewMultiIndexer(store, reg, idx.Search(), cm, logger)
	state := &daemonState{graph: store, indexer: idx, multiIndexer: mi, configManager: cm}
	_, _ = warmupDaemonState(state, logger, func() {})
	require.NoError(t, mi.Close(context.Background()))
	idx.Close()
	return logs
}

// The startup that follows an interrupted one runs what the records say is
// owed: a repository re-armed with its resolve is resolved and its bit
// cleared, and a workspace record left behind joins the changed set and is
// ended once the workspace passes finish.
func TestWarmupRunsOwedPassesAndEndsTheRecords(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.Mkdir(repo, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"),
		[]byte("package main\nfunc Main() { helper() }\nfunc helper() {}\n"), 0o600))
	store, err := store_sqlite.Open(filepath.Join(root, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	cm, err := config.NewConfigManager(filepath.Join(root, "config.yaml"))
	require.NoError(t, err)
	require.NoError(t, cm.Global().AddRepo(config.RepoEntry{Path: repo}))

	warmupWorkBoot(t, store, cm)
	require.Empty(t, store.AllRepoWork(), "control: a completed startup owes nothing")

	// What a startup killed after its loads, before resolve, leaves.
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkDeferredPasses,
		Passes: []string{graph.DeferredPassResolve}}))
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{Kind: graph.RepoWorkGlobalPasses,
		Passes: []string{"repo"}}))

	logs := warmupWorkBoot(t, store, cm)
	assert.NotEmpty(t, logs.FilterMessage("daemon: resuming workspace passes an interrupted startup left").All())
	reconciled := logs.FilterMessage("daemon: reconciled repo from snapshot").All()
	require.Len(t, reconciled, 1)
	assert.NotEqual(t, "full_retrack", reconciled[0].ContextMap()["route"], "a resolve owed needs no re-parse")
	assert.Empty(t, store.RepoWork("repo"), "the re-armed resolve did not run or did not clear its bit")
	_, found := globalWorkRow(t, store)
	assert.False(t, found, "the resumed workspace record was not ended")
}
