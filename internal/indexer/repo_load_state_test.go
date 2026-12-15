package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/reach"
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
		d1        []reach.Entry
		hit       bool
		truncated bool
	}
	lookupCh := make(chan reachRes, 1)
	go func() {
		d1, _, _, hit, truncated := reach.LookupContext(t.Context(), g, "provider/lib.go::SharedProviderFunc")
		lookupCh <- reachRes{d1: d1, hit: hit, truncated: truncated}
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
		require.False(t, res.truncated)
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
