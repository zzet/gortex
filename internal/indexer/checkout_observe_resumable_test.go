//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func observationCounter(name string) int64 {
	return viewmetrics.Default().Snapshot().Counters[name]
}

// selectedInventory is the production listing, for seams that wrap it.
func selectedInventory(ctx context.Context, path string) (*gitstate.FamilyInventory, error) {
	m, err := gitstate.ResolveFamilyMarker(ctx, path)
	if err != nil {
		return nil, err
	}
	return gitstate.InventorySelected(ctx, m, path)
}

// A discovery that needs longer than the old five-second budget completes on
// its first entry while requests poll every 100ms: nothing restarts it.
func TestObserveCheckoutPathSevenSecondInventoryCompletesOnFirstEntry(t *testing.T) {
	lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	worktree := filepath.Join(filepath.Dir(primary), "seven-seconds")
	builderGit(t, primary, "worktree", "add", "-b", "seven-seconds", worktree)
	var calls atomic.Int32
	lc.observationInventory = func(ctx context.Context, path string) (*gitstate.FamilyInventory, error) {
		calls.Add(1)
		timer := time.NewTimer(7 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
		return selectedInventory(ctx, path)
	}
	restarts, jobs, resumes := observationCounter(viewmetrics.CheckoutObservationRestartsTotal),
		observationCounter(viewmetrics.CheckoutObservationJobsTotal), observationCounter(viewmetrics.CheckoutObservationResumesTotal)
	ctx, cancel := context.WithTimeout(t.Context(), testTimingSlack(30*time.Second))
	defer cancel()
	var found bool
	for !found {
		var err error
		_, found, err = lc.ObserveCheckoutPath(ctx, worktree)
		if !found {
			var pending *CheckoutDiscoveryPendingError
			if !errors.As(err, &pending) || pending.Reason != checkoutDiscoveryInProgress {
				t.Fatalf("polling request was not a pending refusal: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("slow discovery never completed: %v", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("the listing ran %d times, want once", got)
	}
	if got := observationCounter(viewmetrics.CheckoutObservationRestartsTotal) - restarts; got != 0 {
		t.Fatalf("restarts_total moved by %d", got)
	}
	if got := observationCounter(viewmetrics.CheckoutObservationJobsTotal) - jobs; got != 1 {
		t.Fatalf("jobs_total moved by %d, want one entry", got)
	}
	if observationCounter(viewmetrics.CheckoutObservationResumesTotal) == resumes {
		t.Fatal("polling requests never resumed the running entry")
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("want exactly one new identity: %+v %v", rows, err)
	}
}

// Two sessions in different subdirectories of one worktree share one entry
// and one listing.
func TestObserveCheckoutPathSessionsInOneWorktreeShareOneEntry(t *testing.T) {
	shim := installCountingGit(t)
	lc, _, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	worktree := filepath.Join(filepath.Dir(primary), "shared")
	builderGit(t, primary, "worktree", "add", "-b", "shared", worktree)
	a, bc := filepath.Join(worktree, "a"), filepath.Join(worktree, "b", "c")
	for _, dir := range []string{a, bc} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	jobs := observationCounter(viewmetrics.CheckoutObservationJobsTotal)
	shim.reset(t)
	results := make(chan error, 2)
	ids := make(chan string, 2)
	for _, cwd := range []string{a, bc} {
		go func() {
			// Not observeCheckoutUntilSettled: it may stop the test, which only
			// the test goroutine may do.
			ctx, cancel := context.WithTimeout(t.Context(), checkoutObservationTestWait)
			defer cancel()
			checkout, found, err := lc.ObserveCheckoutPath(ctx, cwd)
			for errors.Is(err, ErrCheckoutMutationBusy) && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
				checkout, found, err = lc.ObserveCheckoutPath(ctx, cwd)
			}
			if err == nil && (!found || checkout.FamilyID != familyID) {
				err = fmt.Errorf("session in %s not identified: %+v found=%v", cwd, checkout, found)
			}
			ids <- checkout.CheckoutID
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if first, second := <-ids, <-ids; first != second {
		t.Fatalf("sessions got two identities: %s %s", first, second)
	}
	if got := observationCounter(viewmetrics.CheckoutObservationJobsTotal) - jobs; got != 1 {
		t.Fatalf("two sessions in one worktree started %d entries", got)
	}
	if lists := shim.spawns(t, "worktree"); len(lists) != 1 {
		t.Fatalf("two sessions caused %d worktree listings, want 1: %q", len(lists), lists)
	}
}

// A marker that exists but cannot be read once is retried; the entry keeps
// its stages, allocates, and nothing is invalidated.
func TestObserveCheckoutPathRetriesMarkerReadError(t *testing.T) {
	lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	lc.observation.backoffMin = 10 * time.Millisecond
	worktree := filepath.Join(filepath.Dir(primary), "unreadable-once")
	builderGit(t, primary, "worktree", "add", "-b", "unreadable-once", worktree)
	gitMarker := filepath.Join(pathkey.CanonicalExistingRoot(worktree), ".git")
	var failed, reads atomic.Int32
	lc.observation.readMarker = func(path string) (checkoutObservationMarker, error) {
		if pathkey.EqualPaths(path, gitMarker) {
			reads.Add(1)
			if failed.CompareAndSwap(0, 1) {
				return checkoutObservationMarker{}, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
			}
		}
		return readCheckoutObservationMarker(path)
	}
	restarts := observationCounter(viewmetrics.CheckoutObservationRestartsTotal)
	checkout, found, err := observeCheckoutUntilSettled(t, lc, worktree)
	if err != nil || !found || checkout.FamilyID != familyID {
		t.Fatalf("entry did not allocate after a retried marker read: %+v found=%v err=%v", checkout, found, err)
	}
	if reads.Load() < 2 {
		t.Fatalf("marker read %d times; the failed read was not retried", reads.Load())
	}
	if got := observationCounter(viewmetrics.CheckoutObservationRestartsTotal) - restarts; got != 0 {
		t.Fatalf("a retryable read error invalidated %d entries", got)
	}
	if rows, err := catalog.ListCheckouts(t.Context(), familyID); err != nil || len(rows) != 2 {
		t.Fatalf("want one new identity: %+v %v", rows, err)
	}
}

// A family remembered as unknown is discoverable on the next frame after it
// is tracked, without waiting out the remembered verdict.
func TestObserveCheckoutPathTrackForgetsCachedUnknownFamily(t *testing.T) {
	lc, _, primary, _, _, _ := newCheckoutObservationFixture(t)
	other := filepath.Join(filepath.Dir(primary), "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	builderGit(t, other, "init", "--initial-branch=main")
	builderWriteTree(t, other, builderTreeA())
	builderGit(t, other, "add", "-A")
	builderGit(t, other, "commit", "-m", "other")
	otherWorktree := filepath.Join(filepath.Dir(primary), "other-wt")
	builderGit(t, other, "worktree", "add", "-b", "other-wt", otherWorktree)
	for range 2 {
		if _, found, err := lc.ObserveCheckoutPath(t.Context(), otherWorktree); found || err != nil {
			t.Fatalf("unknown family observed: found=%v err=%v", found, err)
		}
	}
	target, ok := lc.observationTarget(pathkey.CanonicalExistingRoot(otherWorktree))
	if !ok {
		t.Fatal("no marker target")
	}
	if _, cached := lc.cachedObservationVerdict(target); !cached {
		t.Fatal("the unknown family verdict was not remembered")
	}
	tracked, err := lc.Register(t.Context(), config.RepoEntry{Path: other, Name: "other"}, TrackSourceCLI)
	if err != nil || tracked.CatalogErr != nil {
		t.Fatalf("track other: %v %v", err, tracked.CatalogErr)
	}
	started := time.Now()
	checkout, found, err := observeCheckoutUntilSettled(t, lc, otherWorktree)
	if err != nil || !found || checkout.FamilyID != tracked.FamilyID {
		t.Fatalf("tracked family's worktree not discovered: %+v found=%v err=%v", checkout, found, err)
	}
	if waited := time.Since(started); waited >= checkoutObservationVerdictTTL {
		t.Fatalf("discovery waited %s, the remembered verdict's lifetime", waited)
	}
}

// Completed entries are kept for later callers, but never more than the cap:
// admitting another one retires the least recently used.
func TestObserveCheckoutPathRetainedEntriesAreCapped(t *testing.T) {
	lc, _, primary, _, _, _ := newCheckoutObservationFixture(t)
	lc.observation.retainedCapacity = 2
	var roots []string
	for i := range 4 {
		worktree := filepath.Join(filepath.Dir(primary), fmt.Sprintf("retained-%d", i))
		builderGit(t, primary, "worktree", "add", "-b", fmt.Sprintf("retained-%d", i), worktree)
		if _, found, err := observeCheckoutUntilSettled(t, lc, worktree); err != nil || !found {
			t.Fatalf("observe %s: found=%v err=%v", worktree, found, err)
		}
		roots = append(roots, worktree)
	}
	ctx, cancel := context.WithTimeout(t.Context(), checkoutObservationTestWait)
	defer cancel()
	for {
		lc.observationMu.Lock()
		retained := 0
		for _, job := range lc.observationJobs {
			if channelClosed(job.done) && job.ctx.Err() == nil {
				retained++
			}
		}
		lc.observationMu.Unlock()
		oldestGone := checkoutObservationJobForTest(lc, roots[0]) == nil && checkoutObservationJobForTest(lc, roots[1]) == nil
		if retained <= 2 && oldestGone {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("retained %d completed entries (cap 2); oldest gone=%v", retained, oldestGone)
		}
		time.Sleep(time.Millisecond)
	}
	if checkoutObservationJobForTest(lc, roots[3]) == nil {
		t.Fatal("the newest completed entry was retired")
	}
}

// The discovery series are declared with bounded vocabularies.
func TestCheckoutObservationSeriesAreDeclared(t *testing.T) {
	declared := map[string]bool{}
	for _, name := range viewmetrics.SeriesNames() {
		declared[name] = true
	}
	for _, name := range []string{
		viewmetrics.CheckoutObservationSeconds, viewmetrics.CheckoutObservationRestartsTotal,
		viewmetrics.CheckoutObservationGitSpawnsTotal, viewmetrics.CheckoutObservationJobsTotal,
		viewmetrics.CheckoutObservationResumesTotal, viewmetrics.CheckoutFirstSightingSeconds,
	} {
		if !declared[name] {
			t.Errorf("%s is not declared", name)
		}
		for label := range viewmetrics.LabelVocabularies(name) {
			if label != viewmetrics.LabelOutcome {
				t.Errorf("%s carries label %q", name, label)
			}
		}
	}
}
