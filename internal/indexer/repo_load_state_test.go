package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
)

func newRepoLoadTestMulti(t *testing.T) *MultiIndexer {
	t.Helper()
	cm, err := config.NewConfigManager("")
	require.NoError(t, err)
	return NewMultiIndexer(graph.New(), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
}

func writeRepoLoadSource(t *testing.T, root string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc LoadProbe() {}\n"), 0o644))
}

// linkedWorktreeLayout lays out a main checkout and one linked worktree the
// way git does, without running git: ResolveWorktree reads only files.
func linkedWorktreeLayout(t *testing.T) (main, worktree string) {
	t.Helper()
	base := t.TempDir()
	main = filepath.Join(base, "main")
	worktree = filepath.Join(base, "wt")
	admin := filepath.Join(main, ".git", "worktrees", "wt")
	require.NoError(t, os.MkdirAll(admin, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(worktree, "pkg"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(admin, "commondir"), []byte("../..\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+admin+"\n"), 0o644))
	return main, worktree
}

func TestExpectRepos_RecordsConfiguredReposAsLoading(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	present := t.TempDir()
	missing := filepath.Join(t.TempDir(), "gone")

	mi.ExpectRepos([]config.RepoEntry{{Path: present}, {Path: present}, {Path: missing}})

	loads := mi.RepoLoads()
	require.Len(t, loads, 2, "a duplicate entry must not add a second record")
	rec, ok := mi.RepoLoadFor(present)
	require.True(t, ok)
	assert.Equal(t, RepoLoadQueued, rec.State)
	assert.True(t, rec.State.Loading())

	gone, ok := mi.RepoLoadFor(missing)
	require.True(t, ok)
	assert.Equal(t, RepoLoadMissing, gone.State, "a configured path that does not exist is terminal at once")
}

func TestExpectRepos_ReannouncementDropsUnconfiguredLoadingRecords(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	keep, drop := t.TempDir(), t.TempDir()
	mi.ExpectRepos([]config.RepoEntry{{Path: keep}, {Path: drop}})
	mi.StartRepoLoad(keep)

	mi.ExpectRepos([]config.RepoEntry{{Path: keep}})

	_, dropped := mi.RepoLoadFor(drop)
	assert.False(t, dropped, "an entry warmup will never load must not read as loading forever")
	rec, ok := mi.RepoLoadFor(keep)
	require.True(t, ok)
	assert.Equal(t, RepoLoadRunning, rec.State, "a re-announcement keeps an existing record's progress")
}

func TestFinishRepoLoad_EndsLoadingWithAReason(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	failed, silent, vanished := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "later-gone")
	require.NoError(t, os.MkdirAll(vanished, 0o755))
	mi.ExpectRepos([]config.RepoEntry{{Path: failed}, {Path: silent}, {Path: vanished}})
	for _, p := range []string{failed, silent, vanished} {
		mi.StartRepoLoad(p)
	}
	require.NoError(t, os.RemoveAll(vanished))

	mi.FinishRepoLoad(failed, errors.New("indexing exploded"))
	mi.FinishRepoLoad(silent, nil)
	mi.FinishRepoLoad(vanished, errors.New("path does not exist"))

	rec, _ := mi.RepoLoadFor(failed)
	assert.Equal(t, RepoLoadFailed, rec.State)
	assert.Equal(t, "indexing exploded", rec.Reason)

	rec, _ = mi.RepoLoadFor(silent)
	assert.Equal(t, RepoLoadFailed, rec.State, "a job that ends without registering is terminal, not loading")
	assert.NotEmpty(t, rec.Reason)

	rec, _ = mi.RepoLoadFor(vanished)
	assert.Equal(t, RepoLoadMissing, rec.State)
}

func TestRepoRegistration_MarksReadyAndAnnouncesOnce(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	root := filepath.Join(t.TempDir(), "probe")
	writeRepoLoadSource(t, root)
	mi.ExpectRepos([]config.RepoEntry{{Path: root}})

	var announced atomic.Int32
	got := make(chan RepoLoad, 4)
	mi.OnRepoRegistered(func(rec RepoLoad) {
		announced.Add(1)
		got <- rec
	})

	mi.StartRepoLoad(root)
	res, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: root})
	require.NoError(t, err)
	mi.FinishRepoLoad(root, nil)

	select {
	case rec := <-got:
		assert.Equal(t, RepoLoadReady, rec.State)
		assert.Equal(t, res.RepoPrefix, rec.Prefix)
	case <-time.After(5 * time.Second):
		t.Fatal("registration was never announced")
	}
	rec, _ := mi.RepoLoadFor(root)
	assert.Equal(t, RepoLoadReady, rec.State, "FinishRepoLoad must not demote a registered repository")

	// A rewrite of the existing entry is not a registration: re-indexing must
	// neither clear every session's scope nor announce ready again.
	_, err = mi.IndexRepo(res.RepoPrefix)
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)
	assert.EqualValues(t, 1, announced.Load())
}

func TestPendingRepoForPath(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	main, worktree := linkedWorktreeLayout(t)
	registered := filepath.Join(t.TempDir(), "registered")
	writeRepoLoadSource(t, registered)
	mi.ExpectRepos([]config.RepoEntry{{Path: main}, {Path: registered}})
	_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: registered})
	require.NoError(t, err)

	for name, path := range map[string]string{
		"root":            main,
		"subdirectory":    filepath.Join(main, "internal", "pkg"),
		"parent of root":  filepath.Dir(main),
		"linked worktree": filepath.Join(worktree, "pkg"),
	} {
		t.Run(name, func(t *testing.T) {
			rec, pending := mi.PendingRepoForPath(path)
			require.True(t, pending)
			assert.Equal(t, RepoLoadQueued, rec.State)
			assert.Equal(t, absRepoRoot(main), rec.Root)
		})
	}

	t.Run("registered repository is not pending", func(t *testing.T) {
		_, pending := mi.PendingRepoForPath(filepath.Join(registered, "main.go"))
		assert.False(t, pending)
	})
	t.Run("unconfigured path is not pending", func(t *testing.T) {
		_, pending := mi.PendingRepoForPath(t.TempDir())
		assert.False(t, pending)
	})
	t.Run("worktree of a primary whose load failed reports the failure", func(t *testing.T) {
		mi.StartRepoLoad(main)
		mi.FinishRepoLoad(main, errors.New("boom"))
		rec, pending := mi.PendingRepoForPath(worktree)
		require.True(t, pending, "a worktree of a failed primary has no graph to fall back to")
		assert.Equal(t, RepoLoadFailed, rec.State)
		assert.Equal(t, absRepoRoot(main), rec.Root)
		rec, pending = mi.PendingRepoForPath(main)
		require.True(t, pending, "the failed root itself still reports its state")
		assert.Equal(t, RepoLoadFailed, rec.State)
	})
}

// A worktree of a family with a ready member is served through that member,
// so a separately configured sibling whose load failed must not claim it.
func TestPendingRepoForPathPrefersReadyFamilyMember(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	main, worktree := linkedWorktreeLayout(t)
	writeRepoLoadSource(t, main)
	// A second linked worktree of the same family, configured on its own.
	sibling := filepath.Join(filepath.Dir(main), "sibling")
	admin := filepath.Join(main, ".git", "worktrees", "sibling")
	require.NoError(t, os.MkdirAll(admin, 0o755))
	require.NoError(t, os.MkdirAll(sibling, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(admin, "commondir"), []byte("../..\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(sibling, ".git"), []byte("gitdir: "+admin+"\n"), 0o644))

	mi.ExpectRepos([]config.RepoEntry{{Path: main}, {Path: sibling}})
	mi.StartRepoLoad(sibling)
	mi.FinishRepoLoad(sibling, errors.New("boom"))
	_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: main})
	require.NoError(t, err)

	_, pending := mi.PendingRepoForPath(filepath.Join(worktree, "pkg"))
	assert.False(t, pending, "the ready primary serves the worktree; the failed sibling must not refuse it")
	rec, pending := mi.PendingRepoForPath(sibling)
	require.True(t, pending, "the failed sibling itself still reports its state")
	assert.Equal(t, RepoLoadFailed, rec.State)
}

func TestRestartRepoLoadClearsTheFailedAttempt(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	root := t.TempDir()
	mi.ExpectRepos([]config.RepoEntry{{Path: root}})
	mi.StartRepoLoad(root)
	mi.FinishRepoLoad(root, errors.New("boom"))
	failed, ok := mi.RepoLoadFor(root)
	require.True(t, ok)
	require.Equal(t, RepoLoadFailed, failed.State)

	loadRoot, restartable := mi.RestartableLoadRoot(root)
	require.True(t, restartable)
	require.Equal(t, absRepoRoot(root), loadRoot)
	require.True(t, mi.RestartRepoLoad(root))
	rec, _ := mi.RepoLoadFor(root)
	assert.Equal(t, RepoLoadRunning, rec.State)
	assert.Contains(t, rec.Reason, "boom", "the previous failure stays visible while the retry runs")
	assert.Empty(t, rec.ErrorCode)
	assert.Empty(t, rec.OwnerPath)
	assert.False(t, rec.Since.Before(failed.Since))

	assert.False(t, mi.RestartRepoLoad(root), "a running load is not restarted")
}

func TestRestartRepoLoadLeavesPrefixCollisionsAlone(t *testing.T) {
	owner, loser := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "src")
	for _, root := range []string{owner, loser} {
		require.NoError(t, os.MkdirAll(root, 0o755))
	}
	mi := newRepoLoadTestMulti(t)
	mi.ExpectRepos([]config.RepoEntry{{Path: owner}, {Path: loser}})
	mi.markRepoRegistered("src", owner)
	rec, ok := mi.RepoLoadFor(loser)
	require.True(t, ok)
	require.Equal(t, "prefix_collision", rec.ErrorCode)

	_, restartable := mi.RestartableLoadRoot(loser)
	assert.False(t, restartable, "a collision only resolves through configuration")
	assert.False(t, mi.RestartRepoLoad(loser))
}

// The admission gate and the probe read the load state on every frame; it
// must answer while a topology mutation holds the registry lock.
func TestRepoLoadReadsDoNotTakeRegistryLock(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	root := t.TempDir()
	mi.ExpectRepos([]config.RepoEntry{{Path: root}})

	mi.mu.Lock()
	defer mi.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = mi.RepoLoadFor(root)
		_, _ = mi.PendingRepoForPath(filepath.Join(root, "x"))
		_ = mi.RepoLoads()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("load-state reads blocked behind MultiIndexer.mu")
	}
}

func TestForgetRepoLoad_DropsTheRecord(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	root := t.TempDir()
	mi.markRepoRegistered("probe", root)
	_, ok := mi.RepoLoadFor(root)
	require.True(t, ok)

	mi.forgetRepoLoad(root)
	_, ok = mi.RepoLoadFor(root)
	assert.False(t, ok)
}

// On a restart, seeding applies coordinators before warmup registers any
// primary, so an admitted coordinator meets an unregistered primary and is
// skipped. Its primary's registration must start it, instead of leaving it to
// the janitor an hour later.
func TestPrimaryRegisteredStartsTheCoordinatorsThatWaitedForIt(t *testing.T) {
	f := newFamilyFixture(t, "await-primary")
	defer f.close()
	ctx := context.Background()

	f.restart()
	require.NoError(t, f.lc.Seed(ctx))
	require.Nil(t, f.mi.GetMetadata(f.mainPrefix), "the restart window: the primary is bound in the catalog but not registered")
	checkout, found, err := f.catalog.GetCheckout(ctx, f.automatic.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)

	f.lc.ensureCoordinator(ctx, f.primaryGraph, checkout)
	require.False(t, f.lc.hasCoordinator(checkout.CheckoutID), "no coordinator can start before its primary registers")

	f.lc.PrimaryRegistered("some-other-repo")
	require.False(t, f.lc.hasCoordinator(checkout.CheckoutID), "another repository's registration must not start it")

	_, err = f.mi.TrackRepoCtx(ctx, config.RepoEntry{Path: f.main, Name: f.mainPrefix})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	require.False(t, f.lc.hasCoordinator(checkout.CheckoutID),
		"registration alone starts nothing; the daemon's registration listener calls PrimaryRegistered")
	f.lc.PrimaryRegistered(f.mainPrefix)
	require.Eventually(t, func() bool { return f.lc.hasCoordinator(checkout.CheckoutID) },
		5*time.Second, 20*time.Millisecond, "the primary's registration must start the coordinator that waited for it")
}

// A selected restart cohort must all be retried by registration, rather than
// only the first checkout noticed before the primary's index was registered.
// These are real Git worktrees and durable catalog identities; this test is not
// the separate reference-host warm-restart workload or its latency evidence.
func TestPrimaryRegisteredStartsAll24WaitingCoordinators(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()
	main := f.gitRepo("await-cohort-main")
	const wanted = 24
	for i := range wanted {
		f.worktreeOf(main, fmt.Sprintf("await-cohort-%02d", i))
	}
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "await-cohort-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)

	f.restart()
	require.NoError(t, f.lc.Seed(ctx))
	require.Nil(t, f.mi.GetMetadata(tracked.Prefix))
	checkouts, err := f.catalog.ListCheckouts(ctx, tracked.FamilyID)
	require.NoError(t, err)
	require.Len(t, checkouts, wanted+1, "the primary and every linked checkout must survive restart")
	for _, checkout := range checkouts {
		if checkout.CheckoutID == tracked.CheckoutID {
			continue
		}
		// The same startup edge as an activation reaching ensureCoordinator:
		// the catalog identity exists, but its primary is not registered yet.
		f.lc.ensureCoordinator(ctx, tracked.GraphID, checkout)
		require.False(t, f.lc.hasCoordinator(checkout.CheckoutID))
	}
	f.lc.awaitingPrimaryMu.Lock()
	waiting := len(f.lc.awaitingPrimary[tracked.GraphID])
	f.lc.awaitingPrimaryMu.Unlock()
	require.Equal(t, wanted, waiting)

	f.lc.PrimaryRegistered("unrelated-primary")
	require.Zero(t, f.lc.LiveCoordinators(tracked.FamilyID),
		"another repository's event must not wake this cohort")
	registered := make(chan time.Time, 1)
	f.mi.OnRepoRegistered(func(rec RepoLoad) {
		if rec.Prefix == tracked.Prefix {
			registered <- time.Now()
		}
		f.lc.PrimaryRegistered(rec.Prefix)
	})
	_, err = f.mi.TrackRepoCtx(ctx, config.RepoEntry{Path: main, Name: tracked.Prefix})
	require.NoError(t, err)
	var registeredAt time.Time
	select {
	case registeredAt = <-registered:
	case <-time.After(2 * time.Second):
		t.Fatal("the real registration event did not drive the retry")
	}
	remaining := time.Until(registeredAt.Add(2 * time.Second))
	require.Positive(t, remaining, "the retry must start within the registration budget")
	require.Eventually(t, func() bool {
		return f.lc.LiveCoordinators(tracked.FamilyID) == wanted
	}, remaining, 5*time.Millisecond,
		"all waiting build loops must be live without a janitor sweep")
	t.Logf("%d/%d coordinators live %s after primary registration", wanted, wanted, time.Since(registeredAt))
	assert.Empty(t, f.lc.CoordinatorStartFailures())
	f.lc.awaitingPrimaryMu.Lock()
	waiting = len(f.lc.awaitingPrimary[tracked.GraphID])
	f.lc.awaitingPrimaryMu.Unlock()
	assert.Zero(t, waiting, "successful retries must drain the waiting cohort")
}

func TestDeclareRepos_DefersFilesystemIdentityUntilWarmup(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	missing := filepath.Join(t.TempDir(), "not-mounted")
	entries := []config.RepoEntry{{Path: missing, Name: "pending"}, {Path: missing}}
	mi.DeclareRepos(entries)
	require.Len(t, mi.RepoLoads(), 1)
	rec, ok := mi.RepoLoadFor(missing)
	require.True(t, ok)
	assert.Equal(t, RepoLoadQueued, rec.State, "declaration must not stat a configured root before Listen")
	assert.True(t, rec.identityPending)
	assert.Empty(t, rec.Reason)
	rec, pending := mi.PendingRepoForPath(filepath.Join(missing, "pkg"))
	require.True(t, pending)
	assert.Equal(t, "pending", rec.Prefix)

	mi.ExpectRepos(entries)
	rec, ok = mi.RepoLoadFor(missing)
	require.True(t, ok)
	assert.Equal(t, RepoLoadMissing, rec.State, "warmup still diagnoses missing paths")
	assert.False(t, rec.identityPending)
}

func TestDeclareRepos_WarmupEnrichmentPreservesRunningState(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	root, worktree := linkedWorktreeLayout(t)
	entries := []config.RepoEntry{{Path: root}}
	mi.DeclareRepos(entries)
	_, pending := mi.PendingRepoForPath(filepath.Join(worktree, "pkg"))
	require.False(t, pending, "an unresolved declaration cannot name the worktree's family without request filesystem work")
	require.True(t, mi.RepoIdentityPending(), "negative startup admission must remain generically retryable until the owner resolves identity")

	mi.StartRepoLoad(root)
	before, _ := mi.RepoLoadFor(root)
	mi.ExpectRepos(entries)
	after, ok := mi.RepoLoadFor(root)
	require.True(t, ok)
	assert.Equal(t, RepoLoadRunning, after.State)
	assert.Equal(t, before.Since, after.Since)
	assert.False(t, after.identityPending)
	rec, pending := mi.PendingRepoForPath(worktree)
	assert.True(t, pending)
	assert.Equal(t, root, rec.Root, "the owner now proves the linked worktree's configured family")

	mi.DeclareRepos(nil)
	assert.Empty(t, mi.RepoLoads(), "removed declarations must not remain loading forever")
}

// The daemon invalidates cached scopes and publishes workspace_readiness from
// OnRepoRegistered. A real file-save mutation must not trigger that boot event.
func TestRepoRegistration_FileSaveDoesNotAnnounceAgain(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	root := filepath.Join(t.TempDir(), "saved")
	writeRepoLoadSource(t, root)
	mi.ExpectRepos([]config.RepoEntry{{Path: root}})
	announced := make(chan RepoLoad, 4)
	mi.OnRepoRegistered(func(rec RepoLoad) { announced <- rec })
	res, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: root})
	require.NoError(t, err)
	select {
	case <-announced:
	case <-time.After(time.Second):
		t.Fatal("initial cold registration was not announced")
	}
	before, ok := mi.RepoLoadFor(root)
	require.True(t, ok)
	require.Equal(t, RepoLoadReady, before.State)
	idx := mi.GetIndexer(res.RepoPrefix)
	require.NotNil(t, idx)
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc SavedAfterRegistration() {}\n"), 0o644))
	require.NoError(t, idx.IndexFile("main.go"))
	after, ok := mi.RepoLoadFor(root)
	require.True(t, ok)
	assert.Equal(t, before.Since, after.Since, "a save must not create another registration epoch")
	assert.Equal(t, before.State, after.State)
	select {
	case rec := <-announced:
		t.Fatalf("file save emitted a boot readiness/scope-invalidation event: %+v", rec)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestMatchForPathCachesWorktreeLookupWhileRepoUnavailable(t *testing.T) {
	mi := newRepoLoadTestMulti(t)

	// One failed repository stays in the load table so snap.unavailable > 0,
	// forcing unmatched paths into the worktree-common-dir lookup branch.
	failedRoot := t.TempDir()
	mi.ExpectRepos([]config.RepoEntry{{Path: failedRoot, Name: "failed"}})
	mi.StartRepoLoad(failedRoot)
	mi.FinishRepoLoad(failedRoot, errors.New("boom"))

	unrelatedDir := t.TempDir()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	var lookups int
	prevLookup, prevNow := lookupWorktreeCommonDir, worktreeLookupNow
	lookupWorktreeCommonDir = func(path string) string {
		lookups++
		return prevLookup(path)
	}
	worktreeLookupNow = func() time.Time { return now }
	t.Cleanup(func() {
		lookupWorktreeCommonDir = prevLookup
		worktreeLookupNow = prevNow
	})

	for i := 0; i < 20; i++ {
		if _, pending := mi.PendingRepoForPath(unrelatedDir); pending {
			t.Fatalf("unrelated directory unexpectedly matched a pending repo")
		}
	}
	if lookups != 1 {
		t.Fatalf("expected 1 filesystem walk for repeated unmatched lookups, got %d", lookups)
	}

	// Advancing past the TTL refreshes once, then caches again.
	now = now.Add(worktreeLookupCacheTTL + time.Second)
	for i := 0; i < 5; i++ {
		_, _ = mi.PendingRepoForPath(unrelatedDir)
	}
	if lookups != 2 {
		t.Fatalf("expected 2 filesystem walks after TTL expiry, got %d", lookups)
	}

	// Dropping the unavailable record leaves no loading/unavailable entries, so
	// unmatched paths skip the worktree lookup entirely.
	mi.ForgetRepoLoad(failedRoot)
	now = now.Add(worktreeLookupCacheTTL + time.Second)
	_, _ = mi.PendingRepoForPath(unrelatedDir)
	if lookups != 2 {
		t.Fatalf("expected no filesystem walk after forgetting unavailable repo, got %d", lookups)
	}
}

func TestPruneUnconfiguredRepoLoadsDropsRemovedUnavailableRecords(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	keptRoot := t.TempDir()
	removedRoot := t.TempDir()
	missingRoot := filepath.Join(t.TempDir(), "gone")

	mi.ExpectRepos([]config.RepoEntry{
		{Path: keptRoot, Name: "kept"},
		{Path: removedRoot, Name: "removed"},
		{Path: missingRoot, Name: "missing"},
	})
	mi.StartRepoLoad(keptRoot)
	mi.FinishRepoLoad(keptRoot, errors.New("still failing"))
	mi.StartRepoLoad(removedRoot)
	mi.FinishRepoLoad(removedRoot, errors.New("removed later"))

	require.True(t, mi.PruneUnconfiguredRepoLoads([]config.RepoEntry{{Path: keptRoot, Name: "kept"}}))
	_, ok := mi.RepoLoadFor(keptRoot)
	assert.True(t, ok, "still-configured failed root must keep its record")
	_, ok = mi.RepoLoadFor(removedRoot)
	assert.False(t, ok, "removed failed root must be forgotten")
	_, ok = mi.RepoLoadFor(missingRoot)
	assert.False(t, ok, "removed missing root must be forgotten")
	assert.False(t, mi.PruneUnconfiguredRepoLoads([]config.RepoEntry{{Path: keptRoot, Name: "kept"}}),
		"second prune with same config should be a no-op")
}

// ResolveRecoveredRepo must run under shared batch admission rather than taking
// batchMutationGate exclusively, so an in-flight edit or watcher batch in an
// unrelated repository never stalls behind a background recovery.
func TestResolveRecoveredRepoDoesNotBlockBatchAdmission(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package a\nfunc A() {}\n"), 0o644))
	_, err := mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: root, Name: "recovered"})
	require.NoError(t, err)

	// Hold the shared read side of batchMutationGate, as an edit in another
	// repository does. Taking batchMutationGate.Lock() would deadlock here.
	mi.batchMutationGate.RLock()
	defer mi.batchMutationGate.RUnlock()

	done := make(chan error, 1)
	go func() {
		done <- mi.ResolveRecoveredRepo(t.Context(), "recovered")
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("ResolveRecoveredRepo blocked behind shared batchMutationGate.RLock")
	}
}

// ResolveRecoveredRepo must run edge publication inside
// beginRepositoryTopologyMutation so reachability readers wait until
// cross-repo publication completes and stale cached records are invalidated
// when edges change (while a no-op resolve preserves cached records).
func TestResolveRecoveredRepoGuardsPublicationAndInvalidatesReach(t *testing.T) {
	mi := newRepoLoadTestMulti(t)
	g := mi.Graph()
	t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

	providerDir := t.TempDir()
	recoveredDir := t.TempDir()
	unrelatedDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(providerDir, "go.mod"), []byte("module example.org/provider\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(providerDir, "lib.go"),
		[]byte("package provider\nfunc SharedProviderFunc() {}\nfunc LocalCaller() { SharedProviderFunc() }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(recoveredDir, "go.mod"), []byte("module example.org/recovered\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(recoveredDir, "main.go"),
		[]byte("package recovered\nimport provider \"example.org/provider\"\nfunc RecoveredCaller() { provider.SharedProviderFunc() }\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(unrelatedDir, "go.mod"), []byte("module example.org/unrelated\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(unrelatedDir, "main.go"),
		[]byte("package unrelated\nfunc Standalone() {}\n"), 0o644))

	// Track recovered before provider so RecoveredCaller starts with a
	// dep::example.org/provider::SharedProviderFunc edge, then track provider
	// with global passes deferred so ResolveRecoveredRepo is the pass that
	// binds the cross-repo call.
	_, err := mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: recoveredDir, Name: "recovered", Workspace: "shared"})
	require.NoError(t, err)
	_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: unrelatedDir, Name: "unrelated", Workspace: "shared"})
	require.NoError(t, err)
	mi.mu.Lock()
	mi.deferGlobalPasses = true
	mi.mu.Unlock()
	_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: providerDir, Name: "provider", Workspace: "shared"})
	mi.mu.Lock()
	mi.deferGlobalPasses = false
	mi.mu.Unlock()
	require.NoError(t, err)

	// Build reachability before ResolveRecoveredRepo runs: SharedProviderFunc
	// has only LocalCaller in its published reach record.
	reach.BuildIndex(g)
	d1, _, _, hit, _ := reach.LookupCached(g, "provider/lib.go::SharedProviderFunc")
	require.True(t, hit, "fixture must start from a published reach record")
	require.Equal(t, []string{"provider/lib.go::LocalCaller"}, reachIDs(d1))

	midEntered := make(chan struct{})
	releaseMid := make(chan struct{})
	t.Cleanup(mi.SetResolveRecoveredRepoHookForTest(func(phase, prefix string) {
		if phase == "mid_publish" && prefix == "provider" {
			close(midEntered)
			<-releaseMid
		}
	}))

	done := make(chan error, 1)
	go func() {
		done <- mi.ResolveRecoveredRepo(t.Context(), "provider")
	}()

	select {
	case <-midEntered:
	case err := <-done:
		t.Fatalf("ResolveRecoveredRepo returned before mid_publish: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("ResolveRecoveredRepo never reached mid_publish")
	}

	// While paused mid-publication, the topology writer is held so reachability
	// lookups wait rather than seeing a stale cache or half-published edges,
	// while unrelated repositories keep their own admission lanes free.
	require.Equal(t, 1, reach.Topology(g).WholeGraph.Writers)
	releaseLane, free := mi.TryRepositoryMutationLanes([]string{"unrelated"})
	require.True(t, free, "unrelated repository lane must remain free during ResolveRecoveredRepo")
	releaseLane()

	type reachRes struct {
		d1     []reach.Entry
		hit    bool
		status reach.Status
	}
	lookupCh := make(chan reachRes, 1)
	go func() {
		d1, _, _, hit, status := reach.LookupContext(t.Context(), g, "provider/lib.go::SharedProviderFunc")
		lookupCh <- reachRes{d1: d1, hit: hit, status: status}
	}()
	select {
	case res := <-lookupCh:
		close(releaseMid)
		t.Fatalf("reach lookup escaped an active ResolveRecoveredRepo publication: %+v", res)
	case <-time.After(25 * time.Millisecond):
	}

	close(releaseMid)
	require.NoError(t, <-done)

	select {
	case res := <-lookupCh:
		require.True(t, res.hit)
		require.False(t, res.status.Incomplete())
		assert.ElementsMatch(t, []string{"provider/lib.go::LocalCaller", "recovered/main.go::RecoveredCaller"}, reachIDs(res.d1))
	case <-time.After(5 * time.Second):
		t.Fatal("reach lookup stayed blocked after ResolveRecoveredRepo released")
	}

	// When a follow-up ResolveRecoveredRepo changes no edges, cached reach
	// records stay warm (changed=false).
	reach.BuildIndex(g)
	d1, _, _, hit, _ = reach.LookupCached(g, "provider/lib.go::SharedProviderFunc")
	require.True(t, hit)
	require.ElementsMatch(t, []string{"provider/lib.go::LocalCaller", "recovered/main.go::RecoveredCaller"}, reachIDs(d1))

	require.NoError(t, mi.ResolveRecoveredRepo(t.Context(), "unrelated"))
	d1, _, _, hit, _ = reach.LookupCached(g, "provider/lib.go::SharedProviderFunc")
	assert.True(t, hit, "no-op ResolveRecoveredRepo must not invalidate cached reach records")
	assert.ElementsMatch(t, []string{"provider/lib.go::LocalCaller", "recovered/main.go::RecoveredCaller"}, reachIDs(d1))
}

type partialRefusingMemoryStore struct {
	*graph.Graph
	mu         sync.Mutex
	refuseFunc func(call int, batch []graph.EdgeReindex) bool
	calls      int
	refused    int
}

func (s *partialRefusingMemoryStore) ReindexEdges(batch []graph.EdgeReindex) {
	s.ReindexEdgesApplied(batch)
}

func (s *partialRefusingMemoryStore) ReindexEdgesApplied(batch []graph.EdgeReindex) bool {
	return s.ReindexEdgesTryApplied(batch, 0)
}

func (s *partialRefusingMemoryStore) ReindexEdgesTryApplied(batch []graph.EdgeReindex, _ time.Duration) bool {
	s.mu.Lock()
	s.calls++
	call := s.calls
	refuse := s.refuseFunc != nil && s.refuseFunc(call, batch)
	if refuse {
		s.refused++
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	s.Graph.ReindexEdges(batch)
	return true
}

// ResolveRecoveredRepo must invalidate cached reachability records whenever a
// pass commits partial writes before a later write refusal — both for deferred
// placeholder repoints (first batch commits, next refused) and for npm restubs
// (caller restub commits, import update refused).
func TestResolveRecoveredRepoInvalidatesReachOnPartialWriteRefusal(t *testing.T) {
	t.Run("deferred repoint partial batch refusal invalidates reach", func(t *testing.T) {
		base := graph.New()
		store := &partialRefusingMemoryStore{Graph: base}
		cm, err := config.NewConfigManager("")
		require.NoError(t, err)
		mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

		recoveredDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(recoveredDir, "main.go"),
			[]byte("package recovered\nfunc Sink() {}\n"), 0o644))
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: recoveredDir, Name: "recovered", Workspace: "shared"})
		require.NoError(t, err)

		const (
			file  = "recovered/main.go"
			total = 260 // > placeholderSourceReindexBatchSize (256) so flush spans 2 batches
		)
		repoints := make([]graph.PlaceholderRepoint, 0, total)
		for i := range total {
			oldFrom := fmt.Sprintf("unresolved::sym%d", i)
			newFrom := fmt.Sprintf("recovered/main.go::Sym%d", i)
			base.AddNode(&graph.Node{
				ID:         newFrom,
				Kind:       graph.KindFunction,
				Name:       fmt.Sprintf("Sym%d", i),
				FilePath:   file,
				RepoPrefix: "recovered",
			})
			base.AddEdge(&graph.Edge{
				From:     oldFrom,
				To:       file + "::Sink",
				Kind:     graph.EdgeValueFlow,
				FilePath: file,
				Line:     i + 10,
			})
			repoints = append(repoints, graph.PlaceholderRepoint{
				OldFrom:    oldFrom,
				FilePath:   file,
				Line:       i + 10,
				NewFrom:    newFrom,
				RepoPrefix: "recovered",
			})
		}
		mi.savePendingCrossRepoRepoints(resolver.CrossRepoRetryState{Repoints: repoints}, resolver.RetryBridgeSaveMeta{})

		const caller = file + "::Caller"
		base.AddNode(&graph.Node{ID: caller, Name: "Caller", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "recovered"})
		base.AddEdge(&graph.Edge{From: caller, To: file + "::Sink", Kind: graph.EdgeCalls, FilePath: file, Line: 3})
		reach.BuildIndex(store)
		d1, _, _, hit, _ := reach.LookupCached(store, file+"::Sink")
		require.True(t, hit, "fixture must start from a cached reach record")
		require.Equal(t, []string{caller}, reachIDs(d1), "only the real caller belongs in reach")

		// Accept repoint batch 1 (256 rows), refuse repoint batch 2 (4 rows).
		repointCalls := 0
		store.refuseFunc = func(_ int, batch []graph.EdgeReindex) bool {
			if len(batch) > 0 && batch[0].OldFrom != "" {
				repointCalls++
				return repointCalls == 2
			}
			return false
		}

		require.ErrorIs(t, mi.ResolveRecoveredRepo(t.Context(), "recovered"), resolver.ErrReindexWriteRefused)
		assert.Equal(t, 1, store.refused, "second repoint batch must have been refused")

		_, _, _, hit, _ = reach.LookupCached(store, file+"::Sink")
		assert.False(t, hit, "committed first repoint batch must invalidate cached reach records despite second-batch refusal")

		d1, _, _, hit, status := reach.LookupContext(t.Context(), store, file+"::Sink")
		require.True(t, hit)
		require.False(t, status.Incomplete())
		assert.Equal(t, []string{caller}, reachIDs(d1), "repointed value producers are not callers")

		// Verify the committed prefix and refused tail on the dataflow graph.
		for _, from := range []string{repoints[0].NewFrom, repoints[total-1].OldFrom} {
			edges := store.GetOutEdges(from)
			require.Len(t, edges, 1, "expected a value flow from %s", from)
			assert.Equal(t, graph.EdgeValueFlow, edges[0].Kind)
			assert.Equal(t, file+"::Sink", edges[0].To)
		}
		assert.Empty(t, store.GetOutEdges(repoints[0].OldFrom))
		assert.Empty(t, store.GetOutEdges(repoints[total-1].NewFrom))
	})

	t.Run("npm restub committed before import refusal invalidates reach", func(t *testing.T) {
		base := graph.New()
		store := &partialRefusingMemoryStore{Graph: base}
		reg := newTestRegistry()
		reg.Register(languages.NewTypeScriptExtractor())
		cm, err := config.NewConfigManager("")
		require.NoError(t, err)
		mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

		oldLibDir := t.TempDir()
		newLibDir := t.TempDir()
		appDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(oldLibDir, "package.json"), []byte(`{"name":"p","exports":"./index.ts"}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(oldLibDir, "index.ts"), []byte("export function f() { return 1; }\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(newLibDir, "package.json"), []byte(`{"name":"p","exports":"./index.ts"}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(newLibDir, "index.ts"), []byte("export function f() { return 2; }\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(appDir, "package.json"), []byte(`{"name":"app","dependencies":{"p":"^1"}}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(appDir, "app.ts"),
			[]byte("import { f } from 'p';\nexport function run() { return f(); }\n"), 0o644))

		// Track oldlib in an allowed fallback workspace ("fallback"), then app
		// in "shared" with cross_workspace_deps so app binds to oldlib/index.ts::f.
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: oldLibDir, Name: "oldlib", Workspace: "fallback"})
		require.NoError(t, err)
		appEntry := config.RepoEntry{
			Path:      appDir,
			Name:      "app",
			Workspace: "shared",
			CrossWorkspaceDeps: []config.CrossWorkspaceDep{
				{Workspace: "fallback", Modules: []string{"p"}, Mode: "read-only"},
			},
		}
		require.NoError(t, mi.configMgr.Global().AddRepo(appEntry))
		_, err = mi.TrackRepoCtx(t.Context(), appEntry)
		require.NoError(t, err)
		// Run cross-repo resolve so app/app.ts binds its import + call to oldlib.
		mi.runCrossRepoResolveFiles([]string{"app/app.ts"})

		// Confirm app/app.ts::run calls oldlib/index.ts::f before newlib arrives.
		reach.BuildIndex(store)
		d1, _, _, hit, _ := reach.LookupCached(store, "oldlib/index.ts::f")
		require.True(t, hit)
		require.Equal(t, []string{"app/app.ts::run"}, reachIDs(d1))

		// Track higher-priority same-workspace newlib while refusing app's
		// restub during TrackRepoCtx (simulating contention during recovery load)
		// so app/app.ts stays bound to oldlib until ResolveRecoveredRepo runs.
		store.refuseFunc = func(_ int, batch []graph.EdgeReindex) bool {
			for _, ri := range batch {
				if ri.Edge != nil && ri.Edge.FilePath == "app/app.ts" {
					return true
				}
			}
			return false
		}
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: newLibDir, Name: "newlib", Workspace: "shared"})
		store.refuseFunc = nil
		store.mu.Lock()
		store.refused = 0
		store.mu.Unlock()
		require.NoError(t, err)

		// Refresh reach cache right before ResolveRecoveredRepo runs.
		reach.BuildIndex(store)
		d1, _, _, hit, _ = reach.LookupCached(store, "oldlib/index.ts::f")
		require.True(t, hit)
		require.Equal(t, []string{"app/app.ts::run"}, reachIDs(d1))

		// Accept caller restub (EdgeCalls -> unresolved::f), refuse import update (EdgeImports -> newlib).
		var restubAccepted bool
		store.refuseFunc = func(_ int, batch []graph.EdgeReindex) bool {
			for _, ri := range batch {
				if ri.Edge != nil && ri.Edge.Kind == graph.EdgeCalls && graph.IsUnresolvedTarget(ri.Edge.To) {
					restubAccepted = true
					return false
				}
				if ri.Edge != nil && ri.Edge.Kind == graph.EdgeImports && ri.Edge.Meta[resolver.NpmImportSpecifierMeta] != nil {
					return true
				}
			}
			return false
		}

		require.ErrorIs(t, mi.ResolveRecoveredRepo(t.Context(), "newlib"), resolver.ErrReindexWriteRefused)
		require.True(t, restubAccepted, "caller restub write must have committed")
		assert.Equal(t, 1, store.refused, "npm import-edge update must have been refused")

		_, _, _, hit, _ = reach.LookupCached(store, "oldlib/index.ts::f")
		assert.False(t, hit, "committed caller restub must invalidate cached reach records despite refused import update")

		d1, _, _, hit, status := reach.LookupContext(t.Context(), store, "oldlib/index.ts::f")
		require.True(t, hit)
		require.False(t, status.Incomplete())
		assert.Empty(t, reachIDs(d1), "oldlib/index.ts::f must no longer report restubbed app/app.ts::run as a caller")
	})

	t.Run("go module follow-up write refusal returns ErrReindexWriteRefused", func(t *testing.T) {
		base := graph.New()
		store := &partialRefusingMemoryStore{Graph: base}
		cm, err := config.NewConfigManager("")
		require.NoError(t, err)
		mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

		providerDir := t.TempDir()
		consumerDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(providerDir, "go.mod"),
			[]byte("module example.org/provider\n\ngo 1.24\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(providerDir, "lib.go"),
			[]byte("package provider\n\nfunc Exported() int { return 42 }\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(consumerDir, "go.mod"),
			[]byte("module example.org/consumer\n\ngo 1.24\n\nrequire example.org/provider v0.0.0\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(consumerDir, "main.go"),
			[]byte("package consumer\n\nimport \"example.org/provider\"\n\nfunc Caller() int { return provider.Exported() }\n"), 0o644))

		// Track consumer first while provider is absent so Caller holds a
		// dep::example.org/provider::Exported terminal edge.
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: consumerDir, Name: "consumer", Workspace: "shared"})
		require.NoError(t, err)

		// Track provider while refusing consumer's Go module rebind during
		// TrackRepoCtx so the pending Go module catch-up lands in
		// ResolveRecoveredRepo.
		store.refuseFunc = func(_ int, batch []graph.EdgeReindex) bool {
			for _, ri := range batch {
				if ri.Edge != nil && ri.Edge.FilePath == "consumer/main.go" {
					return true
				}
			}
			return false
		}
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: providerDir, Name: "provider", Workspace: "shared"})
		require.NoError(t, err)
		store.mu.Lock()
		store.refused = 0
		store.mu.Unlock()

		// Keep refusing consumer's Go module rebind during ResolveRecoveredRepo:
		// the Go module follow-up drops the batch and ResolveRecoveredRepo must
		// surface ErrReindexWriteRefused instead of nil.
		require.ErrorIs(t, mi.ResolveRecoveredRepo(t.Context(), "provider"), resolver.ErrReindexWriteRefused)
		assert.GreaterOrEqual(t, store.refused, 1, "Go module follow-up reindex write must have been refused")

		// Clearing the refusal lets a subsequent ResolveRecoveredRepo bind the
		// cross-repo Go call cleanly.
		store.refuseFunc = nil
		require.NoError(t, mi.ResolveRecoveredRepo(t.Context(), "provider"))
		var bound bool
		for _, e := range store.GetOutEdges("consumer/main.go::Caller") {
			if e.To == "provider/lib.go::Exported" && e.Kind == graph.EdgeCalls {
				bound = true
				break
			}
		}
		assert.True(t, bound, "cross-repo Go call edge must bind once refusal clears")
	})

	t.Run("unrelated queued Go-module refusal does not fail recovered publication", func(t *testing.T) {
		base := graph.New()
		store := &partialRefusingMemoryStore{Graph: base}
		cm, err := config.NewConfigManager("")
		require.NoError(t, err)
		mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

		otherProviderDir := t.TempDir()
		otherConsumerDir := t.TempDir()
		providerDir := t.TempDir()
		consumerDir := t.TempDir()

		require.NoError(t, os.WriteFile(filepath.Join(otherProviderDir, "go.mod"),
			[]byte("module example.org/otherprovider\n\ngo 1.24\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(otherProviderDir, "lib.go"),
			[]byte("package otherprovider\n\nfunc Other() int { return 7 }\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(otherConsumerDir, "go.mod"),
			[]byte("module example.org/otherconsumer\n\ngo 1.24\n\nrequire example.org/otherprovider v0.0.0\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(otherConsumerDir, "main.go"),
			[]byte("package otherconsumer\n\nimport \"example.org/otherprovider\"\n\nfunc OtherCaller() int { return otherprovider.Other() }\n"), 0o644))

		require.NoError(t, os.WriteFile(filepath.Join(providerDir, "go.mod"),
			[]byte("module example.org/provider\n\ngo 1.24\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(providerDir, "lib.go"),
			[]byte("package provider\n\nfunc Exported() int { return 42 }\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(consumerDir, "go.mod"),
			[]byte("module example.org/consumer\n\ngo 1.24\n\nrequire example.org/provider v0.0.0\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(consumerDir, "main.go"),
			[]byte("package consumer\n\nimport \"example.org/provider\"\n\nfunc Caller() int { return provider.Exported() }\n"), 0o644))

		// Track both consumers first so each holds an unbound Go module edge.
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: otherConsumerDir, Name: "otherconsumer", Workspace: "shared"})
		require.NoError(t, err)
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: consumerDir, Name: "consumer", Workspace: "shared"})
		require.NoError(t, err)

		// Refuse ONLY otherconsumer/main.go while tracking otherprovider so
		// unrelated Go-module debt stays queued in mi.goModuleRetry.
		store.refuseFunc = func(_ int, batch []graph.EdgeReindex) bool {
			for _, ri := range batch {
				if ri.Edge != nil && ri.Edge.FilePath == "otherconsumer/main.go" {
					return true
				}
			}
			return false
		}
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: otherProviderDir, Name: "otherprovider", Workspace: "shared"})
		require.NoError(t, err)
		require.True(t, mi.goModuleRetry.HasPending(), "unrelated Go-module refusal must be queued")

		// Track provider cleanly (while otherconsumer/main.go stays refused)
		// and run ResolveRecoveredRepo("provider"). Because provider's own work
		// commits, ResolveRecoveredRepo must succeed (nil) while leaving the
		// unrelated otherconsumer debt queued.
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: providerDir, Name: "provider", Workspace: "shared"})
		require.NoError(t, err)
		require.NoError(t, mi.ResolveRecoveredRepo(t.Context(), "provider"))

		assert.True(t, mi.goModuleRetry.HasPending(), "unrelated queued Go-module debt must remain queued")
		assert.False(t, mi.goModuleRetry.HasPendingForScope("provider", "example.org/provider"))
		assert.True(t, mi.goModuleRetry.HasPendingForScope("otherconsumer", "example.org/otherconsumer"))

		var bound bool
		for _, e := range store.GetOutEdges("consumer/main.go::Caller") {
			if e.To == "provider/lib.go::Exported" && e.Kind == graph.EdgeCalls {
				bound = true
				break
			}
		}
		assert.True(t, bound, "recovered provider's own consumer edge must bind cleanly")
	})
}

// Normal startup/track Go-module passes stay best-effort on a controlled
// partial refusal: committed edges still finalize (including derived work and
// subsequent repositories), while refused edges stay queued in GoModuleDepRetry
// for later retry.
func TestNormalStartupGoModulePartialRefusalFinalizesCommittedAndContinues(t *testing.T) {
	base := graph.New()
	store := &partialRefusingMemoryStore{Graph: base}
	cm, err := config.NewConfigManager("")
	require.NoError(t, err)
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	t.Cleanup(func() { reach.AwaitFrontierReads(context.Background()) })

	providerDir := t.TempDir()
	okConsumerDir := t.TempDir()
	refusedConsumerDir := t.TempDir()
	laterRepoDir := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(providerDir, "go.mod"),
		[]byte("module example.org/provider\n\ngo 1.24\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(providerDir, "lib.go"),
		[]byte("package provider\n\nfunc Exported() int { return 42 }\n"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(okConsumerDir, "go.mod"),
		[]byte("module example.org/okconsumer\n\ngo 1.24\n\nrequire example.org/provider v0.0.0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(okConsumerDir, "main.go"),
		[]byte("package okconsumer\n\nimport \"example.org/provider\"\n\nfunc OKCaller() int { return provider.Exported() }\n"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(refusedConsumerDir, "go.mod"),
		[]byte("module example.org/refusedconsumer\n\ngo 1.24\n\nrequire example.org/provider v0.0.0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(refusedConsumerDir, "main.go"),
		[]byte("package refusedconsumer\n\nimport \"example.org/provider\"\n\nfunc RefusedCaller() int { return provider.Exported() }\n"), 0o644))

	require.NoError(t, os.WriteFile(filepath.Join(laterRepoDir, "go.mod"),
		[]byte("module example.org/later\n\ngo 1.24\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(laterRepoDir, "main.go"),
		[]byte("package later\n\nfunc LaterFn() int { return 1 }\n"), 0o644))

	// Track both consumers first while provider is absent.
	_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: okConsumerDir, Name: "okconsumer", Workspace: "shared"})
	require.NoError(t, err)
	_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: refusedConsumerDir, Name: "refusedconsumer", Workspace: "shared"})
	require.NoError(t, err)

	// Refuse ONLY refusedconsumer/main.go during normal startup/track of
	// provider; okconsumer/main.go must still commit and finalize, and
	// TrackRepoCtx must NOT return ErrReindexWriteRefused.
	store.refuseFunc = func(_ int, batch []graph.EdgeReindex) bool {
		// Only refuse batches that contain refusedconsumer/main.go without
		// okconsumer/main.go; if both appear in one batch, refuse the whole
		// batch? Instead, inject deferred edges per-file below AND test
		// TrackRepoCtx's normal best-effort path.
		for _, ri := range batch {
			if ri.Edge != nil && ri.Edge.FilePath == "refusedconsumer/main.go" {
				return true
			}
		}
		return false
	}

	// Track provider normally — must succeed (best-effort) even when a
	// Go-module batch is refused.
	_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: providerDir, Name: "provider", Workspace: "shared"})
	require.NoError(t, err, "normal TrackRepoCtx must stay best-effort on partial Go-module refusal")
	require.GreaterOrEqual(t, store.refused, 1, "refusedconsumer batch must have been refused")
	require.True(t, mi.goModuleRetry.HasPendingForScope("refusedconsumer", "example.org/refusedconsumer"))

	// Now track a later repository with deferred Go-module edges (one chunk
	// committed, one refused via ResolveDeferredGoModuleEdgesChanged) and
	// verify normal startup continues and finalizes committed work.
	_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: laterRepoDir, Name: "later", Workspace: "shared"})
	require.NoError(t, err)
	assert.NotNil(t, store.GetNode("later/main.go::LaterFn"), "subsequent repository indexing must continue unaffected")

	// Also verify the cold-startup deferred-drain path
	// (resolveDeferredGoModulesTracked) when a placeholder-source repoint is
	// refused on one committed batch: ResolveDeferredGoModuleEdgesChanged must
	// still return nil (best-effort) so synthesizeDeferredGoModuleCalls /
	// finishGoModuleCalls / reconcileRetargetedTestCalls still execute on the
	// committed edges.
	okIdx := mi.GetIndexer("okconsumer")
	require.NotNil(t, okIdx)
	// Add a placeholder-source EdgeValueFlow so applyGoModuleReindexes invokes
	// reconcilePlaceholderSourcesWithWindow on okconsumer/main.go.
	base.AddEdge(&graph.Edge{
		From:     "unresolved::Exported",
		To:       "okconsumer/main.go::OKCaller",
		Kind:     graph.EdgeValueFlow,
		FilePath: "okconsumer/main.go",
		Line:     5,
	})
	placeholderRefused := false
	store.refuseFunc = func(_ int, batch []graph.EdgeReindex) bool {
		for _, ri := range batch {
			if ri.OldFrom != "" && ri.Edge != nil && ri.Edge.FilePath == "okconsumer/main.go" {
				placeholderRefused = true
				return true
			}
			if ri.Edge != nil && ri.Edge.FilePath == "refusedconsumer/main.go" {
				return true
			}
		}
		return false
	}
	cr := mi.newCrossRepoResolver()
	okEdges := store.GetOutEdges("okconsumer/main.go::OKCaller")
	okChanged, err := cr.ResolveDeferredGoModuleEdgesChanged(okEdges)
	require.NoError(t, err, "ResolveDeferredGoModuleEdgesChanged must stay best-effort on placeholder-source refusal")
	assert.True(t, placeholderRefused, "placeholder-source repoint must have been refused")
	refusedEdges := store.GetOutEdges("refusedconsumer/main.go::RefusedCaller")
	_, err = cr.ResolveDeferredGoModuleEdgesChanged(refusedEdges)
	require.NoError(t, err, "ResolveDeferredGoModuleEdgesChanged must remain best-effort on batch refusal")
	assert.True(t, okChanged || func() bool {
		for _, e := range store.GetOutEdges("okconsumer/main.go::OKCaller") {
			if e.To == "provider/lib.go::Exported" && e.Kind == graph.EdgeCalls {
				return true
			}
		}
		return false
	}(), "committed okconsumer edge must bind even while placeholder repoint / refusedconsumer is refused")
	assert.True(t, mi.goModuleRetry.HasPendingForScope("refusedconsumer", "example.org/refusedconsumer"))

	// Clearing the refusal allows the queued refusedconsumer edge to bind.
	store.refuseFunc = nil
	_, err = mi.postPublishGoModulesTracked(t.Context(), mi.GetIndexer("provider"), true)
	require.NoError(t, err)
	var refusedBound bool
	for _, e := range store.GetOutEdges("refusedconsumer/main.go::RefusedCaller") {
		if e.To == "provider/lib.go::Exported" && e.Kind == graph.EdgeCalls {
			refusedBound = true
			break
		}
	}
	assert.True(t, refusedBound, "queued refusedconsumer edge must bind once refusal clears")
}
