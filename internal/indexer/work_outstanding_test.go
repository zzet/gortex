package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/semantic"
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

// The production store behind the multi-indexer carries the capability, and
// the indexer finds it the way the marker writes do. A wrapping store that
// stopped forwarding it would silently skip every marker.
func TestStoreCapabilityWiring(t *testing.T) {
	store := openTestSqlite(t)
	_, ok := graph.Store(store).(graph.RepoWorkStore)
	require.True(t, ok, "the SQLite store does not implement the work-outstanding capability")
	_, ok = graph.Store(store.AtGeneration(0)).(graph.RepoWorkStore)
	require.True(t, ok, "the base generation handle does not implement the capability")

	idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	defer idx.Close()
	idx.SetRepoPrefix("repo")
	require.NotNil(t, idx.repoWorkStoreFor(idx.graph), "the indexer does not find the capability on its store")
	// Derived generations never carry the marker: only generation zero is
	// served after a restart.
	require.Nil(t, idx.repoWorkStoreFor(store.AtGeneration(9)))
	unprefixed := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	defer unprefixed.Close()
	require.Nil(t, unprefixed.repoWorkStoreFor(unprefixed.graph),
		"the empty prefix is the workspace row's key, never a repository's")
}

func TestWorkOutstandingPublish(t *testing.T) {
	t.Run("completed_index_owes_nothing", func(t *testing.T) {
		// The fixture index defers resolve and contracts like a warmup and
		// then runs both, so every bit it recorded must be gone again.
		_, cm := workTestRepo(t)
		store := openTestSqlite(t)
		var begun []string
		afterRepoWorkBegun = func(prefix, phase string) {
			_, present := graph.FindRepoWork(store.RepoWork(prefix), graph.RepoWorkRetrack)
			assert.True(t, present, "the marker hook ran before the row was durable")
			begun = append(begun, prefix+":"+phase)
		}
		t.Cleanup(func() { afterRepoWorkBegun = nil })
		workTestSeed(t, store, cm)
		assert.Equal(t, []string{"repo:" + graph.RetrackPhaseFirstIndex}, begun,
			"a first track must mark the repository once, as a first index, before it writes")
		assert.Empty(t, store.RepoWork("repo"), "a completed index left work outstanding")
	})

	t.Run("batch_publish_records_deferred_passes", func(t *testing.T) {
		repo := t.TempDir()
		writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n")
		store := openTestSqlite(t)
		coldTrackThenDie(t, store, repo, "r", &spyEnrichProvider{})
		_, found, err := store.GetRepoIndexState("r")
		require.NoError(t, err)
		require.True(t, found)
		_, retrack := graph.FindRepoWork(store.RepoWork("r"), graph.RepoWorkRetrack)
		assert.False(t, retrack, "publish left the re-track row")
		work, ok := graph.FindRepoWork(store.RepoWork("r"), graph.RepoWorkDeferredPasses)
		require.True(t, ok, "a batch-deferred publish recorded no deferred passes")
		assert.Equal(t, []string{graph.DeferredPassContracts, graph.DeferredPassEnrich, graph.DeferredPassResolve}, work.Passes)
	})

	t.Run("batch_publish_without_providers_owes_no_enrichment", func(t *testing.T) {
		repo := t.TempDir()
		writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() {}\n")
		store := openTestSqlite(t)
		idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
		defer idx.Close()
		idx.SetRepoPrefix("r")
		idx.SetDeferGlobalPasses(true)
		idx.SetDeferResolve(true)
		_, err := idx.Index(repo)
		require.NoError(t, err)
		work, ok := graph.FindRepoWork(store.RepoWork("r"), graph.RepoWorkDeferredPasses)
		require.True(t, ok)
		assert.Equal(t, []string{graph.DeferredPassContracts, graph.DeferredPassResolve}, work.Passes,
			"an enrich bit nothing would ever clear must not be recorded")
	})

	t.Run("publish_retries_then_returns", func(t *testing.T) {
		saved := publishRetryBackoff
		publishRetryBackoff = []time.Duration{0, 0, 0}
		t.Cleanup(func() { publishRetryBackoff = saved })
		st := graph.RepoIndexState{RepoPrefix: "repo"}

		once := &flakyPublisher{failures: 1}
		require.NoError(t, publishRepoIndexStateRetrying(context.Background(), once, st, nil))
		assert.Equal(t, 2, once.calls, "a transient refusal was not retried")

		always := &flakyPublisher{failures: 1 << 20}
		err := publishRepoIndexStateRetrying(context.Background(), always, st, nil)
		require.Error(t, err, "a publish that never lands must fail the index, not leave a silent re-track")
		assert.Equal(t, 1+len(publishRetryBackoff), always.calls)

		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		stopped := &flakyPublisher{failures: 1 << 20}
		require.Error(t, publishRepoIndexStateRetrying(cancelled, stopped, st, nil))
		assert.Equal(t, 1, stopped.calls, "a cancelled publish kept retrying")
	})
}

type flakyPublisher struct {
	failures int
	calls    int
}

func (f *flakyPublisher) PublishRepoIndexState(graph.RepoIndexState, []string) error {
	f.calls++
	if f.calls <= f.failures {
		return errors.New("database is locked")
	}
	return nil
}

// A kill after indexRepoRaw evicted the repository, before the rebuild wrote
// anything, leaves an empty repository whose mtimes, alias digest and
// freshness row are all current. Today the restart takes census_noop and
// serves it empty.
func TestRetrackMarkerRoutesFullRetrack(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	prior := workTestSeed(t, store, cm)
	control, _, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)

	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseReplace, StartedAt: time.Now().Unix()}))
	_, _, err = evictRepoCurrentGeneration(store, "repo")
	require.NoError(t, err)
	require.Zero(t, store.RepoMemoryEstimate("repo").NodeCount, "the simulated kill left rows behind")

	result, logs := restartReconcile(t, store, cm, entry, prior)
	route, reason := reconcileRoute(t, logs)
	assert.Equal(t, "full_retrack", route)
	assert.Equal(t, "retrack_marker", reason)
	assert.True(t, result.FullRetrack)
	assert.Equal(t, control.NodeCount, store.RepoMemoryEstimate("repo").NodeCount, "recovery did not restore the repository")
	assert.Empty(t, store.RepoWork("repo"), "a completed recovery left its marker")
}

// Every shadow eviction deletes the freshness row first, so a repository with
// mtimes and no freshness row was cut mid re-track, by this version or by an
// older one that wrote no marker. Today the restart takes the incremental
// route, which keeps whatever the cut left.
func TestMissingIndexStateRoutesFullRetrack(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	prior := workTestSeed(t, store, cm)

	db, err := sql.Open("sqlite", store.Path()+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM repo_index_state WHERE repo_prefix = ?`, "repo")
	require.NoError(t, db.Close())
	require.NoError(t, err)
	_, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.False(t, found)

	result, logs := restartReconcile(t, store, cm, entry, prior)
	route, reason := reconcileRoute(t, logs)
	assert.Equal(t, "full_retrack", route)
	assert.Equal(t, "missing_index_state", reason)
	assert.True(t, result.FullRetrack)
	_, found, err = store.GetRepoIndexState("repo")
	require.NoError(t, err)
	assert.True(t, found, "recovery did not publish a freshness row")
	assert.Empty(t, store.RepoWork("repo"))
}

// Guard, green before the fix: a clean restart with no marker and a freshness
// row keeps the census no-op and owes no deferred work. It is paired with
// TestMissingIndexStateRoutesFullRetrack, which is red before the fix.
func TestCleanRestartStillCensusNoop(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	prior := workTestSeed(t, store, cm)

	result, logs := restartReconcile(t, store, cm, entry, prior)
	route, reason := reconcileRoute(t, logs)
	assert.Equal(t, "census_noop", route)
	assert.Empty(t, reason)
	assert.False(t, result.FullRetrack)
	assert.Empty(t, result.RearmedDeferredPasses)
	assert.Empty(t, store.RepoWork("repo"))
}

// A cold batch-mode track killed after its bulk flush, before any deferred
// pass, leaves a repository that looks current. Its contract registry existed
// only in memory, so the restart must re-parse it. Today it takes
// census_noop.
func TestColdTrackKillRearmsDeferredPasses(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	cold := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	cold.BeginParallelBatch()
	_, err := cold.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	work, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
	require.True(t, ok, "the cold track recorded no deferred passes")
	require.True(t, work.HasPass(graph.DeferredPassContracts))
	require.True(t, work.HasPass(graph.DeferredPassResolve))
	prior := cold.GetIndexer("repo").FileMtimes()
	// Killed here: no resolve, no deferred pass.

	result, logs := restartReconcile(t, store, cm, entry, prior)
	route, reason := reconcileRoute(t, logs)
	assert.Equal(t, "full_retrack", route)
	assert.Equal(t, "deferred_contracts", reason)
	assert.True(t, result.FullRetrack)
	assert.Empty(t, store.RepoWork("repo"),
		"the non-batch re-parse ran its passes inline and owes nothing")
}

// Each deferred pass clears its own bit when it completes, and only that
// bit; a restart in between sees exactly the passes still owed.
func TestDeferredPassesClearOnePassAtATime(t *testing.T) {
	repo := t.TempDir() // not a git repository: only the row can re-arm enrichment
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n")
	store := openTestSqlite(t)
	spy := &spyEnrichProvider{}
	idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	defer idx.Close()
	idx.SetRepoPrefix("r")
	idx.SetSemanticManager(newSpyManager(spy))
	idx.SetDeferGlobalPasses(true)
	idx.SetDeferResolve(true)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	passes := func() []string {
		work, ok := graph.FindRepoWork(store.RepoWork("r"), graph.RepoWorkDeferredPasses)
		if !ok {
			return nil
		}
		durable, err := store_sqlite.ReadRepoWorkOutstanding(store.Path())
		require.NoError(t, err)
		stored, _ := graph.FindRepoWork(durable["r"], graph.RepoWorkDeferredPasses)
		require.Equal(t, work.Passes, stored.Passes, "the mirror and the table disagree")
		return work.Passes
	}
	restartSeesEnrich := func() bool {
		next := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
		defer next.Close()
		next.SetRepoPrefix("r")
		next.SetRootPath(repo)
		next.SetSemanticManager(newSpyManager(&spyEnrichProvider{}))
		return next.MaybeSeedPendingEnrich()
	}
	require.Equal(t, []string{graph.DeferredPassContracts, graph.DeferredPassEnrich, graph.DeferredPassResolve}, passes())

	idx.runDeferredContracts()
	assert.Equal(t, []string{graph.DeferredPassEnrich, graph.DeferredPassResolve}, passes())
	assert.True(t, restartSeesEnrich(), "a restart after the contract pass must still owe enrichment")

	require.NoError(t, idx.runDeferredEnrichErr(context.Background(), false))
	assert.Equal(t, []string{"r"}, spy.invoked())
	assert.Equal(t, []string{graph.DeferredPassResolve}, passes())
	assert.False(t, restartSeesEnrich(), "a completed enrichment was re-armed")

	mi := newEmptyMultiIndexer(t, store)
	require.NoError(t, mi.RunPreEnrichResolve(context.Background(), map[string]struct{}{"r": {}}, nil))
	assert.Nil(t, passes(), "the row survived its last pass")
}

// A partial enrichment keeps its bit, as it keeps today's pending marker.
func TestDeferredEnrichPartialKeepsItsBit(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() {}\n")
	store := openTestSqlite(t)
	spy := &spyEnrichProvider{partial: true}
	idx := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	defer idx.Close()
	idx.SetRepoPrefix("r")
	idx.SetSemanticManager(newSpyManager(spy))
	idx.SetDeferGlobalPasses(true)
	idx.SetDeferResolve(true)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	require.Error(t, idx.runDeferredEnrichErr(context.Background(), false))
	work, ok := graph.FindRepoWork(store.RepoWork("r"), graph.RepoWorkDeferredPasses)
	require.True(t, ok)
	assert.True(t, work.HasPass(graph.DeferredPassEnrich), "a partial pass cleared its bit")
}

func TestMaybeSeedPendingEnrich_ResumesInterruptedColdTrack_NonGit(t *testing.T) {
	repo := t.TempDir() // deliberately NOT a git repository
	writeFile(t, filepath.Join(repo, "main.go"),
		"package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n")
	store := openTestSqlite(t)

	coldTrackThenDie(t, store, repo, "r", &spyEnrichProvider{})

	spy2 := &spyEnrichProvider{}
	idx2 := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx2.SetRepoPrefix("r")
	idx2.SetRootPath(repo)
	idx2.SetSemanticManager(newSpyManager(spy2))

	assert.True(t, idx2.MaybeSeedPendingEnrich(),
		"an interrupted cold track left enrichment un-run for every file — the restart must resume it")
}

func TestMaybeSeedPendingEnrich_ResumesInterruptedColdTrack_DirtyGit(t *testing.T) {
	repo := commitGitRepo(t)
	store := openTestSqlite(t)

	coldTrackThenDie(t, store, repo, "r", &spyEnrichProvider{})

	// The tree goes dirty before the next start (any uncommitted edit).
	writeFile(t, filepath.Join(repo, "extra.go"), "package main\n\nvar Extra = 1\n")

	spy2 := &spyEnrichProvider{}
	idx2 := New(store, newTestRegistry(), config.Default().Index, zap.NewNop())
	idx2.SetRepoPrefix("r")
	idx2.SetRootPath(repo)
	idx2.SetSemanticManager(newSpyManager(spy2))

	assert.True(t, idx2.MaybeSeedPendingEnrich(),
		"a dirty tree must not hide an interrupted cold track — the deferred passes never ran at this store's content")
}

// Automatic recovery is bounded: a kill counts, a cancelled attempt does not,
// and a repository past the bound is left for the operator instead of being
// re-tracked on every boot.
func TestRecoveryAttemptsBounded(t *testing.T) {
	t.Run("cancelled_attempt_restores_the_count", func(t *testing.T) {
		store := openTestSqlite(t)
		require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace}))
		row, _ := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)

		finish := beginMarkerRecovery(store, row, zap.NewNop())
		started, _ := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
		assert.Equal(t, 1, started.Attempts, "a recovery start is not counted before it runs")
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		finish(cancelled, context.Canceled)
		restored, _ := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
		assert.Equal(t, 0, restored.Attempts, "a graceful stop counted as an interrupted recovery")

		finish = beginMarkerRecovery(store, restored, zap.NewNop())
		finish(context.Background(), errors.New("storage failure"))
		failed, _ := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
		assert.Equal(t, 1, failed.Attempts, "a failed recovery must count")
	})

	t.Run("below_the_bound_recovers", func(t *testing.T) {
		entry, cm := workTestRepo(t)
		store := openTestSqlite(t)
		prior := workTestSeed(t, store, cm)
		require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace}))
		require.NoError(t, store.SetRepoWorkAttempts("repo", graph.RepoWorkRetrack, graph.RepoWorkRecoveryLimit-1))
		_, _, err := evictRepoCurrentGeneration(store, "repo")
		require.NoError(t, err)

		_, logs := restartReconcile(t, store, cm, entry, prior)
		route, reason := reconcileRoute(t, logs)
		assert.Equal(t, "full_retrack", route)
		assert.Equal(t, "retrack_marker", reason)
		assert.Empty(t, store.RepoWork("repo"))
	})

	t.Run("at_the_bound_stops_and_warns", func(t *testing.T) {
		entry, cm := workTestRepo(t)
		store := openTestSqlite(t)
		prior := workTestSeed(t, store, cm)
		require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace}))
		require.NoError(t, store.SetRepoWorkAttempts("repo", graph.RepoWorkRetrack, graph.RepoWorkRecoveryLimit))

		_, logs := restartReconcile(t, store, cm, entry, prior)
		route, reason := reconcileRoute(t, logs)
		assert.NotEqual(t, "full_retrack", route, "a repository past the bound was re-tracked again")
		assert.Empty(t, reason)
		assert.NotEmpty(t, logs.FilterMessage("indexer: automatic recovery stopped").All(),
			"the stop was not reported")
		row, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
		require.True(t, ok, "the row must stay so status can report the stop")
		assert.True(t, row.RecoveryExhausted())
	})
}

// A base copy trusts generation zero's freshness row. While generation zero
// owes work, that row does not describe its graph, so the copy is refused.
func TestClaimedBaseCopyRefusesOutstandingWork(t *testing.T) {
	builder, request, claim, _ := claimedCopyFixture(t)
	indexGenerationZero(t, builder, request)
	handle, err := builder.Store.AtManagedGeneration(claim.GenerationID)
	require.NoError(t, err)
	plan := func() (bool, string) {
		take, _, reason := builder.claimedBaseCopyPlan(context.Background(), handle, request.RootPath,
			request.RepoPrefix, claim.Desire.Identity.TreeOID, claim.Desire.Identity.ExtractorVersions, true, "")
		return take, reason
	}
	take, reason := plan()
	require.True(t, take, "control: the copy route is open before any work is outstanding (%s)", reason)

	require.NoError(t, builder.Store.BeginRepoWork(graph.RepoWork{RepoPrefix: request.RepoPrefix,
		Kind: graph.RepoWorkRetrack, Phase: graph.RetrackPhaseReplace}))
	take, reason = plan()
	assert.False(t, take)
	assert.Equal(t, "generation zero has outstanding work", reason)

	require.NoError(t, builder.Store.EndRepoWork(request.RepoPrefix, graph.RepoWorkRetrack))
	require.NoError(t, builder.Store.BeginRepoWork(graph.RepoWork{RepoPrefix: request.RepoPrefix,
		Kind: graph.RepoWorkDeferredPasses, Passes: []string{graph.DeferredPassEnrich, graph.DeferredPassResolve}}))
	take, reason = plan()
	assert.False(t, take)
	assert.Equal(t, "generation zero has outstanding work", reason)

	// Owed enrichment alone leaves the graph structure the row describes.
	require.NoError(t, builder.Store.ClearRepoWorkPasses(request.RepoPrefix, graph.RepoWorkDeferredPasses, graph.DeferredPassResolve))
	take, reason = plan()
	assert.True(t, take, "owed enrichment alone refused the copy (%s)", reason)
}

// A cold track over a re-track record is a recovery too: a killed shadow first
// index records no mtimes, so its restart comes back through TrackRepoCtx.
// Past the bound the automatic (startup) track is refused; an explicit track
// still runs and its publish removes the record.
func TestColdTrackRecoveryBounded(t *testing.T) {
	t.Run("below_the_bound_counts_and_publishes", func(t *testing.T) {
		entry, cm := workTestRepo(t)
		store := openTestSqlite(t)
		require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseFirstIndex}))
		mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		_, err := mi.TrackRepoCtx(WithAutomaticRecovery(t.Context()), entry)
		require.NoError(t, err)
		assert.Empty(t, store.RepoWork("repo"), "the recovered track published and owes nothing")
	})

	t.Run("at_the_bound_refuses_the_automatic_track", func(t *testing.T) {
		entry, cm := workTestRepo(t)
		store := openTestSqlite(t)
		require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseFirstIndex}))
		require.NoError(t, store.SetRepoWorkAttempts("repo", graph.RepoWorkRetrack, graph.RepoWorkRecoveryLimit))
		core, logs := observer.New(zap.InfoLevel)
		mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.New(core))
		_, err := mi.TrackRepoCtx(WithAutomaticRecovery(t.Context()), entry)
		require.ErrorIs(t, err, ErrAutomaticRecoveryStopped)
		assert.NotEmpty(t, logs.FilterMessage("indexer: automatic recovery stopped").All())
		row, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
		require.True(t, ok)
		assert.Equal(t, graph.RepoWorkRecoveryLimit, row.Attempts, "a refused track is not an attempt")

		explicit := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		_, err = explicit.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
		assert.Empty(t, store.RepoWork("repo"), "an explicit track runs past the bound and resets the record")
	})
}

// batchRestartReconcile is one warmup-shaped start: a batch-mode reconcile
// whose deferred passes never run, because the process dies in them.
func batchRestartReconcile(t *testing.T, store *store_sqlite.Store, cm *config.ConfigManager, entry config.RepoEntry, prior map[string]int64) (*observer.ObservedLogs, map[string]int64) {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.New(core))
	mi.BeginParallelBatch()
	_, err := mi.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)
	next := prior
	if idx := mi.GetIndexer("repo"); idx != nil {
		next = idx.FileMtimes()
	}
	return logs, next
}

// The crash loop the bound exists for: a repository whose deferred passes
// kill the daemon. Each start re-parses it (deferred_contracts), publishes,
// and dies again in the passes. The count must survive each recovery's own
// publish, so the fourth start stops instead of looping forever.
func TestDeferredPassCrashLoopReachesTheBound(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	cold := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	cold.BeginParallelBatch()
	_, err := cold.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	prior := cold.GetIndexer("repo").FileMtimes()
	// Killed in the deferred passes.

	for boot := 1; boot <= graph.RepoWorkRecoveryLimit; boot++ {
		var logs *observer.ObservedLogs
		logs, prior = batchRestartReconcile(t, store, cm, entry, prior)
		route, reason := reconcileRoute(t, logs)
		require.Equal(t, "full_retrack", route, "start %d", boot)
		require.Equal(t, "deferred_contracts", reason, "start %d", boot)
		row, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
		require.True(t, ok, "start %d: the re-parse published no deferred passes", boot)
		require.Equal(t, boot, row.Attempts, "start %d: the recovery's own publish reset the count", boot)
		// Killed in the deferred passes again.
	}

	logs, _ := batchRestartReconcile(t, store, cm, entry, prior)
	route, reason := reconcileRoute(t, logs)
	assert.NotEqual(t, "full_retrack", route, "the loop went past the bound")
	assert.Empty(t, reason)
	assert.NotEmpty(t, logs.FilterMessage("indexer: automatic recovery stopped").All())
	row, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
	require.True(t, ok)
	assert.True(t, row.RecoveryExhausted())
}

// contractsBitProbe records, each time enrichment runs, whether the
// repository still owed its contract pass at that moment.
type contractsBitProbe struct {
	*spyEnrichProvider
	store  *store_sqlite.Store
	prefix string
	mu     sync.Mutex
	owed   []bool
}

func (p *contractsBitProbe) sample() {
	work, _ := graph.FindRepoWork(p.store.RepoWork(p.prefix), graph.RepoWorkDeferredPasses)
	p.mu.Lock()
	p.owed = append(p.owed, work.HasPass(graph.DeferredPassContracts))
	p.mu.Unlock()
}

func (p *contractsBitProbe) EnrichRepo(g graph.Store, repoPrefix, root string) (*semantic.EnrichResult, error) {
	p.sample()
	return p.spyEnrichProvider.EnrichRepo(g, repoPrefix, root)
}

func (p *contractsBitProbe) Enrich(g graph.Store, root string) (*semantic.EnrichResult, error) {
	return p.EnrichRepo(g, "", root)
}

func (p *contractsBitProbe) EnrichFile(g graph.Store, root, filePath string) (*semantic.EnrichResult, error) {
	p.sample()
	return p.spyEnrichProvider.EnrichFile(g, root, filePath)
}

func (p *contractsBitProbe) samples() []bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]bool(nil), p.owed...)
}

// With the asynchronous contract core, a repository's deferred contract pass
// reads no enrichment output, so it runs, and clears its bit, before the
// enrichment pool starts. A restart during enrichment then owes no re-parse.
func TestContractCorePassRunsAheadOfEnrichment(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	probe := &contractsBitProbe{spyEnrichProvider: &spyEnrichProvider{}, store: store, prefix: "repo"}
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	mgr.RegisterProvider(probe)
	mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	mi.SetSemanticManager(mgr)
	mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
	mi.BeginParallelBatch()
	_, err := mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	work, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
	require.True(t, ok)
	require.True(t, work.HasPass(graph.DeferredPassContracts), "control: the batch publish owes the contract pass")

	mi.RunDeferredPassesAllResult(t.Context())
	samples := probe.samples()
	require.NotEmpty(t, samples, "enrichment did not run")
	for _, owed := range samples {
		assert.False(t, owed, "the contracts bit was still set while enrichment ran")
	}
	work, _ = graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
	assert.False(t, work.HasPass(graph.DeferredPassContracts))
}

// A graceful stop before the deferred passes must not force a re-parse on the
// next start. With the contract core it drops the contracts bit and keeps the
// rest; without it (legacy, whose registry lived only in memory) the bit
// stays.
func TestGracefulStopSettlesContractCoreBits(t *testing.T) {
	t.Run("contract_core", func(t *testing.T) {
		entry, cm := workTestRepo(t)
		store := openTestSqlite(t)
		mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		mi.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
		mi.BeginParallelBatch()
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)
		prior := mi.GetIndexer("repo").FileMtimes()

		assert.Equal(t, 1, mi.SettleContractBitsOnGracefulStop())
		work, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
		require.True(t, ok, "the passes a graceful stop does not settle must stay")
		assert.False(t, work.HasPass(graph.DeferredPassContracts))
		assert.True(t, work.HasPass(graph.DeferredPassResolve))

		_, logs := restartReconcile(t, store, cm, entry, prior)
		route, _ := reconcileRoute(t, logs)
		assert.NotEqual(t, "full_retrack", route, "a graceful stop forced a re-parse")
	})

	t.Run("legacy_keeps_the_bit", func(t *testing.T) {
		entry, cm := workTestRepo(t)
		store := openTestSqlite(t)
		mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		mi.BeginParallelBatch()
		_, err := mi.TrackRepoCtx(t.Context(), entry)
		require.NoError(t, err)

		assert.Zero(t, mi.SettleContractBitsOnGracefulStop())
		work, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
		require.True(t, ok)
		assert.True(t, work.HasPass(graph.DeferredPassContracts))
	})
}

// Providers switched off after a kill left enrichment owed: nothing would
// ever run or clear that pass, so the restart drops it instead of re-arming
// it, and counting the repository as changed, on every start.
func TestEnrichOwedWithoutProvidersIsDropped(t *testing.T) {
	entry, cm := workTestRepo(t)
	store := openTestSqlite(t)
	prior := workTestSeed(t, store, cm)
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkDeferredPasses,
		Passes: []string{graph.DeferredPassEnrich, graph.DeferredPassResolve}}))

	result, logs := restartReconcile(t, store, cm, entry, prior)
	route, _ := reconcileRoute(t, logs)
	assert.Equal(t, "census_noop", route)
	assert.Equal(t, []string{graph.DeferredPassResolve}, result.RearmedDeferredPasses)
	work, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
	require.True(t, ok)
	assert.Equal(t, []string{graph.DeferredPassResolve}, work.Passes)

	require.NoError(t, store.ClearRepoWorkPasses("repo", graph.RepoWorkDeferredPasses, graph.DeferredPassResolve))
	require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkDeferredPasses,
		Passes: []string{graph.DeferredPassEnrich}}))
	result, _ = restartReconcile(t, store, cm, entry, prior)
	assert.Empty(t, result.RearmedDeferredPasses, "an enrich-only record without providers re-armed the repository")
	assert.Empty(t, store.RepoWork("repo"))
}

// A shadow pass changes nothing on disk before its eviction, so one that stops
// before then must not leave a record that forces a re-track, and counts
// recovery attempts, for a repository whose rows are intact. A record that
// predated the pass stays: an earlier eviction may have emptied the
// repository.
func TestShadowStopBeforeEvictionWithdrawsItsRecord(t *testing.T) {
	stopInParse := func(t *testing.T, store *store_sqlite.Store) {
		t.Helper()
		begun := false
		afterRepoWorkBegun = func(string, string) { begun = true }
		t.Cleanup(func() { afterRepoWorkBegun = nil })
		evicted := false
		shadowEvictionBranchHook = func(bool) { evicted = true }
		t.Cleanup(func() { shadowEvictionBranchHook = nil })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx = progress.WithReporter(ctx, firstIndexCancelReporter{cancel: cancel})
		idx := newFirstIndexBulkIndexer(t, store, "repo")
		_, err := idx.IndexCtx(ctx, firstIndexFixtureRepo(t))
		require.ErrorIs(t, err, context.Canceled)
		require.True(t, begun, "control: the pass recorded its replacement before it stopped")
		require.False(t, evicted, "control: the pass stopped before its eviction")
	}

	t.Run("record_written_by_the_pass", func(t *testing.T) {
		store, _ := newFirstIndexStore(t)
		stopInParse(t, store)
		assert.Empty(t, store.RepoWork("repo"), "a stopped shadow pass left its record")
	})

	t.Run("record_that_predated_the_pass", func(t *testing.T) {
		store, _ := newFirstIndexStore(t)
		require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace}))
		stopInParse(t, store)
		row, ok := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
		require.True(t, ok, "a record an earlier eviction needs was withdrawn")
		assert.Equal(t, graph.RetrackPhaseReplace, row.Phase)
	})
}

// A transient write refusal is retried by the warmup in the same start; the
// refused attempt must not use up the bound, or one start under WAL pressure
// could burn two of the three attempts without any kill.
func TestTransientRefusalIsNotARecoveryAttempt(t *testing.T) {
	for name, refusal := range map[string]error{
		"wal_pressure":    fmt.Errorf("index: %w", store_sqlite.ErrWarmupWALPressure),
		"reindex_refused": fmt.Errorf("resolve: %w", resolver.ErrReindexWriteRefused),
	} {
		t.Run(name, func(t *testing.T) {
			store := openTestSqlite(t)
			require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
				Phase: graph.RetrackPhaseReplace}))
			row, _ := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
			finish := beginMarkerRecovery(store, row, zap.NewNop())
			finish(context.Background(), refusal)
			after, _ := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
			assert.Zero(t, after.Attempts, "a transient refusal counted as an interrupted recovery")

			finish = beginMarkerRecovery(store, after, zap.NewNop())
			finish(context.Background(), nil)
			retried, _ := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
			assert.Equal(t, 1, retried.Attempts, "the retry in the same start is the one attempt that counts")
		})
	}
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

// A direct first index cut after it recorded some mtimes comes back through
// the census route with a first_index record. That route must never be a
// no-op, and its end publishes what the cut-short index never did: the
// freshness row, the end of the record, and in batch mode the resolve owed.
func TestFirstIndexResumeRoute(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "direct"
		if batch {
			name = "batch"
		}
		t.Run(name, func(t *testing.T) {
			entry, cm := workTestRepo(t)
			store := openTestSqlite(t)
			prior := workTestSeed(t, store, cm)
			dropIndexStateRow(t, store, "repo")
			require.NoError(t, store.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
				Phase: graph.RetrackPhaseFirstIndex}))

			core, logs := observer.New(zap.InfoLevel)
			mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.New(core))
			if batch {
				mi.BeginParallelBatch()
			}
			result, err := mi.ReconcileRepoCtx(t.Context(), entry, prior)
			require.NoError(t, err)
			require.NotNil(t, result)
			route, _ := reconcileRoute(t, logs)
			assert.NotEqual(t, "census_noop", route, "a resumed first index was served as a no-op")
			assert.False(t, result.FullRetrack)

			_, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			assert.True(t, found, "the resume did not publish a freshness row")
			_, retrack := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkRetrack)
			assert.False(t, retrack, "the resume did not end the first-index record")
			work, owes := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
			if batch {
				require.True(t, owes, "a batch resume owes the workspace resolve")
				assert.Equal(t, []string{graph.DeferredPassResolve}, work.Passes,
					"no providers, so no enrichment; the contract pass is not owed again")
				assert.Equal(t, []string{graph.DeferredPassResolve}, result.RearmedDeferredPasses)
			} else {
				assert.False(t, owes, "a direct resume runs its passes inline and owes none")
				assert.Empty(t, result.RearmedDeferredPasses)
			}
		})
	}
}
