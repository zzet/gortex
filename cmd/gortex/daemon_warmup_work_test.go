package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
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

	t.Run("store_without_the_capability", func(t *testing.T) {
		w := newWarmupGlobalWork(nil, nil)
		_, _, ok := w.resume(nil)
		assert.False(t, ok)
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
