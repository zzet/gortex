//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/reconcile"
)

func TestObserveCheckoutPathDiscoversNewWorktreeWithoutTracking(t *testing.T) {
	lc, catalog, primary, familyID, configPath, _ := newCheckoutObservationFixture(t)
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(filepath.Dir(primary), "late")
	builderGit(t, primary, "worktree", "add", "-b", "late", worktree)
	if err := os.Mkdir(filepath.Join(worktree, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	lc.observationInventory = func(ctx context.Context, path string) (*gitstate.FamilyInventory, error) {
		if got := gitcmd.ClassFromContext(ctx); got != gitcmd.Interactive {
			t.Errorf("first-request discovery uses %q Git admission", got)
		}
		return gitstate.Inventory(ctx, path)
	}
	checkout, found, err := observeCheckoutUntilSettled(t, lc, filepath.Join(worktree, "nested"))
	if err != nil || !found || checkout.FamilyID != familyID || !pathkey.EqualPaths(checkout.RootPath, pathkey.CanonicalExistingRoot(worktree)) || checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic || checkout.DesiredMode != store_sqlite.CheckoutModeAutomatic {
		t.Fatalf("new CWD observation: %+v found=%v error=%v", checkout, found, err)
	}
	graphs, err := catalog.ListDedicatedGraphs(t.Context(), familyID)
	if err != nil || len(graphs) != 1 {
		t.Fatalf("implicit worktree got a dedicated graph: %+v %v", graphs, err)
	}
	intents, err := catalog.ListTrackingIntents(t.Context(), checkout.CheckoutID)
	if err != nil || len(intents) != 0 {
		t.Fatalf("implicit worktree got explicit intent: %+v %v", intents, err)
	}
	after, err := os.ReadFile(configPath)
	if err != nil || string(after) != string(before) {
		t.Fatalf("implicit observation changed config: %v", err)
	}
	again, found, err := observeCheckoutUntilSettled(t, lc, worktree)
	if err != nil || !found || again.CheckoutID != checkout.CheckoutID || again.Incarnation != checkout.Incarnation {
		t.Fatalf("identity changed on repeated observation: %+v %v", again, err)
	}
	lc.coordMu.Lock()
	_, activating := lc.coordinatorActivating[checkout.CheckoutID]
	live := lc.coordinators[checkout.CheckoutID] != nil
	lc.coordMu.Unlock()
	if !activating && !live {
		t.Fatal("selected worktree was not activated")
	}
}

func TestObserveCheckoutPathStaleProofDuringHEADSamplingDoesNotAllocate(t *testing.T) {
	lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	worktree := filepath.Join(filepath.Dir(primary), "stale-proof")
	builderGit(t, primary, "worktree", "add", "-b", "stale-proof", worktree)
	proof, err := lc.prepareCheckoutObservation(t.Context(), worktree)
	if err != nil || proof == nil {
		t.Fatalf("prepare proof: %+v %v", proof, err)
	}
	sampled := false
	reconcile.WithHEADSampler(func(context.Context, string) (gitstate.HEADState, error) {
		sampled = true
		marker := filepath.Join(worktree, ".git")
		data, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return gitstate.HEADState{}, nil
	})(lc.rec)
	_, found, err := lc.applyCheckoutObservation(t.Context(), proof)
	if found || !errors.Is(err, ErrCheckoutMutationStale) || !sampled {
		t.Fatalf("stale observation: found=%v err=%v sampled=%v", found, err, sampled)
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 1 || !pathkey.EqualPaths(rows[0].RootPath, pathkey.CanonicalExistingRoot(primary)) {
		t.Fatalf("stale proof left a catalog identity: %+v %v", rows, err)
	}
	// The changed marker still names a valid Git family. A new proof may
	// legitimately admit it; rejecting the old proof must not ban this root.
	reconcile.WithHEADSampler(gitstate.SampleHEAD)(lc.rec)
	fresh, err := lc.prepareCheckoutObservation(t.Context(), worktree)
	if err != nil || fresh == nil {
		t.Fatalf("prepare fresh proof: %+v %v", fresh, err)
	}
	checkout, found, err := lc.applyCheckoutObservation(t.Context(), fresh)
	if err != nil || !found || checkout.State != store_sqlite.CheckoutStateReady || !pathkey.EqualPaths(checkout.RootPath, pathkey.CanonicalExistingRoot(worktree)) {
		t.Fatalf("valid re-observation: %+v found=%v err=%v", checkout, found, err)
	}
}

func TestObserveCheckoutPathRetainsStaleObservationAcrossRetries(t *testing.T) {
	lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	worktree := filepath.Join(filepath.Dir(primary), "stale-retry")
	builderGit(t, primary, "worktree", "add", "-b", "stale-retry", worktree)
	var sampled atomic.Bool
	reconcile.WithHEADSampler(func(context.Context, string) (gitstate.HEADState, error) {
		if sampled.CompareAndSwap(false, true) {
			marker := filepath.Join(worktree, ".git")
			data, err := os.ReadFile(marker)
			if err != nil {
				return gitstate.HEADState{}, err
			}
			if err := os.WriteFile(marker, append(data, '\n'), 0o644); err != nil {
				return gitstate.HEADState{}, err
			}
		}
		return gitstate.HEADState{}, nil
	})(lc.rec)
	if _, found, err := observeCheckoutUntilSettled(t, lc, worktree); found || !errors.Is(err, ErrCheckoutMutationStale) || !sampled.Load() {
		t.Fatalf("first stale observation: found=%v err=%v sampled=%v", found, err, sampled.Load())
	}
	// The newline leaves a valid Git target, but an immediate retry must reuse
	// the stale refusal instead of admitting a fresh proof of that target.
	if _, found, err := lc.ObserveCheckoutPath(t.Context(), worktree); found || !errors.Is(err, ErrCheckoutMutationStale) {
		t.Fatalf("retry lost stale refusal: found=%v err=%v", found, err)
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 1 || !pathkey.EqualPaths(rows[0].RootPath, pathkey.CanonicalExistingRoot(primary)) {
		t.Fatalf("stale retry left a catalog identity: %+v %v", rows, err)
	}
	job := checkoutObservationJobForTest(lc, worktree)
	if job == nil || job.ctx.Err() != nil {
		t.Fatal("stale refusal did not retain a live discovery job")
	}
	// The retained job holds a worker until expiry or shutdown.
	lc.closeCheckoutObservations()
	if !errors.Is(job.ctx.Err(), context.Canceled) {
		t.Fatalf("Close did not cancel retained stale discovery: %v", job.ctx.Err())
	}
	lc.observationMu.Lock()
	active := len(lc.observationJobs)
	lc.observationMu.Unlock()
	if active != 0 {
		t.Fatalf("Close retained %d discovery jobs", active)
	}
}

func TestObserveCheckoutPathUnknownFamilyAndDeniedScopeHaveNoSideEffects(t *testing.T) {
	lc, catalog, primary, familyID, configPath, _ := newCheckoutObservationFixture(t)
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(filepath.Dir(primary), "unknown")
	if err := os.Mkdir(unknown, 0o755); err != nil {
		t.Fatal(err)
	}
	builderGit(t, unknown, "init", "--initial-branch=main")
	if _, found, err := observeCheckoutUntilSettled(t, lc, unknown); err != nil || found {
		t.Fatalf("unknown family was adopted: %v %v", found, err)
	}
	inv, err := gitstate.Inventory(t.Context(), unknown)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := catalog.GetRepositoryFamily(t.Context(), FamilyIDFor(inv.CommonDir)); err != nil || found {
		t.Fatalf("unknown family was recorded: %v %v", found, err)
	}
	worktree := filepath.Join(filepath.Dir(primary), "denied")
	builderGit(t, primary, "worktree", "add", "-b", "denied", worktree)
	denied := errors.New("outside authorized workspace")
	called := false
	if _, found, err := observeCheckoutUntilSettled(t, lc, worktree, func(prefix string) error {
		called = true
		if prefix != "primary" {
			t.Fatalf("authorizer got wrong primary %q", prefix)
		}
		return denied
	}); !errors.Is(err, denied) || found || !called {
		t.Fatalf("unauthorized observation: found=%v error=%v called=%v", found, err, called)
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("authorization happened after allocation: %+v %v", rows, err)
	}
	lc.coordMu.Lock()
	active := len(lc.coordinators) + len(lc.coordinatorActivating)
	lc.coordMu.Unlock()
	if active != 0 {
		t.Fatal("denied observation started a coordinator")
	}
	after, err := os.ReadFile(configPath)
	if err != nil || string(before) != string(after) {
		t.Fatalf("refused observation changed config: %v", err)
	}
}

// One family's stuck discovery bounds only that family. Its own new paths are
// refused, another known family's new worktree still gets its identity, and a
// path outside every known family never takes a discovery slot.
func TestObserveCheckoutPathStuckFamilyLeavesOtherRequestsAlone(t *testing.T) {
	lc, _, primary, familyID, _, closeFixture := newCheckoutObservationFixture(t)
	// Eight sequential admissions each resolve the family through Git before
	// they block, and the other family's discovery must finish within its own
	// budget; neither may expire mid-test. The test cancels the stuck jobs itself.
	lc.observationWorkTimeout = checkoutObservationTestWorkBudget
	const requestCount = 40
	base := filepath.Dir(primary)
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	builderGit(t, other, "init", "--initial-branch=main")
	builderWriteTree(t, other, builderTreeA())
	builderGit(t, other, "add", "-A")
	builderGit(t, other, "commit", "-m", "other")
	tracked, err := lc.Register(t.Context(), config.RepoEntry{Path: other, Name: "other"}, TrackSourceCLI)
	if err != nil || tracked.CatalogErr != nil {
		t.Fatalf("register other family: %v %v", err, tracked.CatalogErr)
	}
	// Discovery is one entry per checkout root, so each request is its own
	// worktree of the stuck family.
	stuckWorktree := func(name string) string {
		root := filepath.Join(base, "stuck-"+name)
		builderGit(t, primary, "worktree", "add", "-q", "--detach", root)
		return root
	}
	late := filepath.Join(base, "late")
	builderGit(t, other, "worktree", "add", "-b", "late", late)
	outside := []string{filepath.Join(base, "plain")}
	for i := range 40 {
		outside = append(outside, filepath.Join(base, fmt.Sprintf("unknown-%d", i)))
	}
	for i, dir := range outside {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			builderGit(t, dir, "init", "--initial-branch=main")
		}
	}
	type inventoryEntry struct {
		path string
		job  *checkoutObservationJob
	}
	enteredJobs := make(chan inventoryEntry, requestCount)
	admitted := make([]*checkoutObservationJob, 0, checkoutObservationFamilyCapacity)
	release := make(chan struct{})
	defer func() {
		close(release)
		closeFixture() // Join the real lifecycle-owned workers after releasing Git.
		for _, job := range admitted {
			if !channelClosed(job.done) {
				t.Errorf("witnessed discovery was not joined during cleanup")
			}
		}
	}()
	var entered atomic.Int32
	lc.observationInventory = func(ctx context.Context, path string) (*gitstate.FamilyInventory, error) {
		if strings.HasPrefix(filepath.Base(path), "stuck-") {
			lc.observationMu.Lock()
			job := lc.observationJobs[path]
			lc.observationMu.Unlock()
			entered.Add(1)
			select {
			case enteredJobs <- inventoryEntry{path: path, job: job}:
			default:
				return nil, fmt.Errorf("too many actual inventory-entry witnesses")
			}
			<-release // Git or a mount that ignores cancellation.
			return nil, context.Canceled
		}
		return gitstate.Inventory(ctx, path)
	}
	activeJobs := func() int {
		lc.observationMu.Lock()
		defer lc.observationMu.Unlock()
		return len(lc.observationJobs)
	}
	observeOutside := func(phase string, wantJobs int) {
		t.Helper()
		for _, dir := range outside {
			_, found, err := lc.ObserveCheckoutPath(t.Context(), dir)
			if jobs := activeJobs(); found || err != nil || jobs != wantJobs {
				t.Errorf("%s: %s is in no known family: found=%v err=%v jobs=%d, want %d", phase, dir, found, err, jobs, wantJobs)
				return
			}
		}
	}
	observeOutside("idle", 0)

	requests := make([]string, requestCount)
	errs := make([]error, len(requests))
	for i := range requests {
		requests[i] = stuckWorktree(fmt.Sprintf("request-%d", i))
	}
	// Busy callers alone do not prove occupied slots: their 250ms budget
	// also includes marker/catalog work before admission. Establish eight
	// real blocked workers before the remaining burst, without retrying calls.
	setupDeadline := time.Now().Add(checkoutObservationTestWait)
	setupCtx, cancelSetup := context.WithDeadline(t.Context(), setupDeadline)
	defer cancelSetup()
	for i := range checkoutObservationFamilyCapacity {
		_, _, errs[i] = lc.ObserveCheckoutPath(setupCtx, requests[i])
		if !errors.Is(errs[i], ErrCheckoutMutationBusy) {
			t.Fatalf("setup request %d: %v", i, errs[i])
		}
		var witness inventoryEntry
		select {
		case witness = <-enteredJobs:
		case <-setupCtx.Done():
			t.Fatalf("setup admitted %d of eight blocking workers: %v", len(admitted), setupCtx.Err())
		}
		lc.observationMu.Lock()
		valid := witness.job != nil && lc.observationJobs[witness.path] == witness.job &&
			witness.job.familyID == familyID && witness.job.holdsSlot() &&
			!channelClosed(witness.job.proofReady) && !channelClosed(witness.job.done) && witness.job.ctx.Err() == nil
		lc.observationMu.Unlock()
		if !valid || !pathkey.EqualPaths(witness.path, requests[i]) || setupCtx.Err() != nil || !time.Now().Before(setupDeadline) {
			t.Fatalf("setup request %d has no live matching blocking-entry witness: path=%q valid=%v setup=%v", i, witness.path, valid, setupCtx.Err())
		}
		admitted = append(admitted, witness.job)
	}
	cancelSetup()

	var wg sync.WaitGroup
	for i := checkoutObservationFamilyCapacity; i < len(requests); i++ {
		wg.Go(func() { _, _, errs[i] = lc.ObserveCheckoutPath(t.Context(), requests[i]) })
	}
	wg.Wait()
	for i, err := range errs {
		if !errors.Is(err, ErrCheckoutMutationBusy) {
			t.Fatalf("stuck family request %d: %v", i, err)
		}
	}
	lc.observationMu.Lock()
	jobs := make([]*checkoutObservationJob, 0, len(lc.observationJobs))
	draining := ""
	for path, job := range lc.observationJobs {
		jobs = append(jobs, job)
		draining = path
	}
	lc.observationMu.Unlock()
	if len(jobs) != checkoutObservationFamilyCapacity {
		t.Errorf("one family holds %d discovery jobs, want its own bound of %d", len(jobs), checkoutObservationFamilyCapacity)
	}
	if int(entered.Load()) != checkoutObservationFamilyCapacity {
		t.Errorf("actual blocking entries = %d, want exactly eight", entered.Load())
	}
	for _, job := range jobs {
		job.cancel() // Past the work deadline; the workers keep running.
	}

	observeOutside("stuck", len(jobs))
	// Another family's new worktree may wait for its own discovery only.
	lateRoot := pathkey.CanonicalExistingRoot(late)
	for deadline := time.Now().Add(checkoutObservationTestWait); ; {
		checkout, found, err := lc.ObserveCheckoutPath(t.Context(), late)
		var pending *CheckoutDiscoveryPendingError
		if !errors.As(err, &pending) {
			if err != nil || !found || checkout.FamilyID != tracked.FamilyID || !pathkey.EqualPaths(checkout.RootPath, lateRoot) {
				t.Errorf("another family's new worktree was not admitted: %+v found=%v err=%v", checkout, found, err)
			}
			break
		}
		if pending.Reason != checkoutDiscoveryInProgress || pending.Family != tracked.FamilyID || !pathkey.EqualPaths(pending.Root, lateRoot) {
			t.Fatalf("another family's new worktree was refused: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("another family's new worktree discovery did not finish: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	extra := stuckWorktree("extra")
	_, _, err = lc.ObserveCheckoutPath(t.Context(), extra)
	var pending *CheckoutDiscoveryPendingError
	if !errors.Is(err, ErrCheckoutMutationBusy) || !errors.As(err, &pending) || !pathkey.EqualPaths(pending.Root, pathkey.CanonicalExistingRoot(extra)) || pending.Family != familyID || pending.Reason != checkoutDiscoveryFamilyCapacity {
		t.Errorf("stuck family's new path: %v", err)
	}
	if _, _, err := lc.ObserveCheckoutPath(t.Context(), draining); !errors.Is(err, ErrCheckoutMutationBusy) || checkoutDiscoveryReason(err) != checkoutDiscoveryDraining {
		t.Errorf("stuck path did not keep its draining refusal: %v", err)
	}
}

// A request that joins a running discovery is refused for that discovery's
// checkout, whatever its own .git marker read finds now. Here the marker of a
// worktree nested in the primary checkout is removed, so a fresh read names
// the primary checkout instead.
func TestObserveCheckoutPathJoinedRefusalNamesItsOwnCheckout(t *testing.T) {
	lc, _, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	nested := filepath.Join(primary, "nested")
	builderGit(t, primary, "worktree", "add", "-b", "nested", nested)
	nestedRoot := pathkey.CanonicalExistingRoot(nested)
	release := make(chan struct{})
	defer close(release)
	entered := make(chan struct{})
	var once sync.Once
	lc.observationInventory = func(context.Context, string) (*gitstate.FamilyInventory, error) {
		once.Do(func() { close(entered) })
		<-release // Ignores cancellation, so the job outlives its deadline.
		return nil, context.Canceled
	}
	refused := func(phase, reason string) {
		t.Helper()
		_, found, err := lc.ObserveCheckoutPath(t.Context(), nested)
		var pending *CheckoutDiscoveryPendingError
		if found || !errors.As(err, &pending) || pending.Reason != reason || pending.Family != familyID || !pathkey.EqualPaths(pending.Root, nestedRoot) {
			t.Fatalf("%s: want a %s refusal for %s in family %s, got found=%v err=%v", phase, reason, nestedRoot, familyID, found, err)
		}
	}
	refused("first request", checkoutDiscoveryInProgress)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("discovery did not reach the stalled inventory")
	}
	if err := os.Remove(filepath.Join(nested, ".git")); err != nil {
		t.Fatal(err)
	}
	refused("joined request", checkoutDiscoveryInProgress)
	job := checkoutObservationJobForTest(lc, nested)
	if job == nil {
		t.Fatal("the stalled discovery is not registered")
	}
	job.cancel() // Past its work deadline; the worker keeps running.
	refused("draining request", checkoutDiscoveryDraining)
}

// A proven discovery that no caller was authorized to use runs no Git work;
// it only waits for an authorized caller until its deadline. Requests denied
// in a family therefore never hold that family's discovery slots.
func TestObserveCheckoutPathDeniedDiscoveriesLeaveFamilyCapacity(t *testing.T) {
	lc, _, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	// The count below needs every denied job still live. Their proofs run one
	// after another, and on a loaded machine eight of them can outlast a single
	// job's work budget, so the earliest would expire before they are counted.
	lc.observationWorkTimeout = checkoutObservationTestWorkBudget
	worktree := filepath.Join(filepath.Dir(primary), "own")
	builderGit(t, primary, "worktree", "add", "-b", "own", worktree)
	denied := errors.New("outside authorized workspace")
	for i := range checkoutObservationFamilyCapacity {
		// One entry per checkout root: each denied discovery is its own worktree.
		dir := filepath.Join(filepath.Dir(primary), fmt.Sprintf("denied-%d", i))
		builderGit(t, primary, "worktree", "add", "-q", "--detach", dir)
		if _, found, err := observeCheckoutUntilSettled(t, lc, dir, func(string) error { return denied }); found || !errors.Is(err, denied) {
			t.Fatalf("denied observation %d: found=%v err=%v", i, found, err)
		}
	}
	lc.observationMu.Lock()
	waiting := 0
	for _, job := range lc.observationJobs {
		if job.familyID == familyID && job.ctx.Err() == nil && !channelClosed(job.authorized) {
			waiting++
		}
	}
	lc.observationMu.Unlock()
	if waiting != checkoutObservationFamilyCapacity {
		t.Fatalf("%d denied discoveries still wait for authorization, want %d", waiting, checkoutObservationFamilyCapacity)
	}
	if _, _, err := lc.ObserveCheckoutPath(t.Context(), worktree); checkoutDiscoveryReason(err) == checkoutDiscoveryFamilyCapacity {
		t.Fatalf("denied discoveries held the family's slots: %v", err)
	}
	checkout, found, err := observeCheckoutUntilSettled(t, lc, worktree)
	if err != nil || !found || checkout.FamilyID != familyID || !pathkey.EqualPaths(checkout.RootPath, pathkey.CanonicalExistingRoot(worktree)) {
		t.Fatalf("the family's own new worktree was not admitted: %+v found=%v err=%v", checkout, found, err)
	}
}

// A proven discovery waits for its approval without a slot, so more of them can
// wait than the family may run. Approval takes a slot: it stops at the bound,
// also when two callers want the last one, and a refused discovery keeps its
// proof and goes on once a slot is free.
func TestObserveCheckoutPathApprovalKeepsFamilyBound(t *testing.T) {
	lc, _, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	lc.observationWorkTimeout = checkoutObservationTestWorkBudget
	base := filepath.Dir(primary)
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	builderGit(t, other, "init", "--initial-branch=main")
	builderWriteTree(t, other, builderTreeA())
	builderGit(t, other, "add", "-A")
	builderGit(t, other, "commit", "-m", "other")
	tracked, err := lc.Register(t.Context(), config.RepoEntry{Path: other, Name: "other"}, TrackSourceCLI)
	if err != nil || tracked.CatalogErr != nil {
		t.Fatalf("register other family: %v %v", err, tracked.CatalogErr)
	}
	late := filepath.Join(base, "late")
	builderGit(t, other, "worktree", "add", "-q", "--detach", late)

	// Each worktree's allocation hangs in Git, ignoring cancellation, until
	// its own release.
	type heldWorktree struct {
		root    string
		job     *checkoutObservationJob
		entered chan struct{}
		enter   sync.Once
		release func()
		gate    chan struct{}
	}
	held := make([]*heldWorktree, checkoutObservationFamilyCapacity+1)
	for i := range held {
		root := filepath.Join(base, fmt.Sprintf("held-%d", i))
		builderGit(t, primary, "worktree", "add", "-q", "--detach", root)
		gate := make(chan struct{})
		held[i] = &heldWorktree{root: pathkey.CanonicalExistingRoot(root), entered: make(chan struct{}), gate: gate,
			release: sync.OnceFunc(func() { close(gate) })}
	}
	defer func() { // Before the fixture's cleanup joins the workers.
		for _, h := range held {
			h.release()
		}
	}()
	reconcile.WithHEADSampler(func(ctx context.Context, root string) (gitstate.HEADState, error) {
		for _, h := range held {
			if pathkey.EqualPaths(pathkey.CanonicalExistingRoot(root), h.root) {
				h.enter.Do(func() { close(h.entered) })
				<-h.gate
			}
		}
		return gitstate.SampleHEAD(ctx, root)
	})(lc.rec)

	await := func(what string, ready <-chan struct{}) {
		t.Helper()
		select {
		case <-ready:
		case <-time.After(checkoutObservationTestWait):
			t.Fatalf("%s did not happen", what)
		}
	}
	// Prove one more worktree than the bound, as callers that left before
	// their proof was ready do.
	for _, h := range held {
		target, ok := lc.observationTarget(h.root)
		if !ok || target.familyID != familyID {
			t.Fatalf("%s: target %+v ok=%v", h.root, target, ok)
		}
		if h.job, err = lc.checkoutObservation(target.root, target, true); err != nil {
			t.Fatalf("a waiting discovery held a slot: %v", err)
		}
		await("proof of "+h.root, h.job.proofReady)
		if h.job.proofErr != nil || h.job.proof == nil {
			t.Fatalf("proof of %s failed: %v", h.root, h.job.proofErr)
		}
	}
	// request asks for h until the discovery is approved or the family's bound
	// refuses it. Any other refusal may precede the approval and is retried.
	request := func(h *heldWorktree) (refused bool, err error) {
		for deadline := time.Now().Add(checkoutObservationTestWait); time.Now().Before(deadline); {
			_, _, err = lc.ObserveCheckoutPath(t.Context(), h.root)
			switch {
			case checkoutDiscoveryReason(err) == checkoutDiscoveryFamilyCapacity:
				return true, nil
			case channelClosed(h.job.authorized):
				return false, nil
			case !errors.Is(err, ErrCheckoutMutationBusy):
				return false, fmt.Errorf("%s: unexpected answer: %w", h.root, err)
			}
		}
		return false, fmt.Errorf("%s was neither approved nor refused: %w", h.root, err)
	}
	last := checkoutObservationFamilyCapacity - 1
	for _, h := range held[:last] {
		if refused, err := request(h); refused || err != nil {
			t.Fatalf("%s was not approved below the bound: refused=%v err=%v", h.root, refused, err)
		}
		await("allocation of "+h.root, h.entered)
	}
	// Two callers want the last slot at once.
	var wg sync.WaitGroup
	var refused [2]bool
	var errs [2]error
	for i, h := range held[last:] {
		wg.Go(func() { refused[i], errs[i] = request(h) })
	}
	wg.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		t.Fatal(err)
	}
	if refused[0] == refused[1] {
		t.Fatalf("one slot was free for two waiting discoveries: refused=%v", refused)
	}
	winner, waiting := held[last], held[last+1]
	if refused[0] {
		winner, waiting = waiting, winner
	}
	await("allocation of "+winner.root, winner.entered)

	// Refused requests keep the waiting discovery from idling out.
	waiting.job.lastTouch.Store(time.Now().Add(-lc.observationIdleTTL() / 2).UnixNano())
	if refused, err := request(waiting); !refused || err != nil {
		t.Fatalf("the full family's waiting discovery was not refused: %v", err)
	}
	if idle := waiting.job.idleFor(); idle >= lc.observationIdleTTL()/4 {
		t.Fatalf("a refused request left its discovery idle for %s", idle)
	}
	if channelClosed(waiting.job.authorized) || channelClosed(waiting.job.done) || channelClosed(waiting.entered) {
		t.Fatalf("a refused discovery went on: %s", checkoutObservationJobStateForTest(waiting.job))
	}
	// The full family refuses only its own paths.
	if checkout, found, err := observeCheckoutUntilSettled(t, lc, late); err != nil || !found || checkout.FamilyID != tracked.FamilyID {
		t.Fatalf("another family's worktree was not admitted: %+v found=%v err=%v", checkout, found, err)
	}

	// One finished allocation frees its slot for the waiting discovery, which
	// continues from its proof.
	held[0].release()
	await("end of the released allocation", held[0].job.done)
	waiting.release()
	checkout, found, err := observeCheckoutUntilSettled(t, lc, waiting.root)
	if err != nil || !found || checkout.FamilyID != familyID || !pathkey.EqualPaths(checkout.RootPath, waiting.root) {
		t.Fatalf("the waiting worktree was not admitted into the free slot: %+v found=%v err=%v", checkout, found, err)
	}
	if job := checkoutObservationJobForTest(lc, waiting.root); job != waiting.job {
		t.Fatal("the refused discovery was started over")
	}
}

func TestObserveCheckoutPathCancellationAndClosingDoNotAllocate(t *testing.T) {
	lc, catalog, primary, familyID, _, closeFixture := newCheckoutObservationFixture(t)
	worktree := filepath.Join(filepath.Dir(primary), "canceled")
	builderGit(t, primary, "worktree", "add", "-b", "canceled", worktree)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, found, err := lc.ObserveCheckoutPath(ctx, worktree); !errors.Is(err, context.Canceled) || found {
		t.Fatalf("canceled observation: %v %v", found, err)
	}
	closeFixture()
	if _, found, err := lc.ObserveCheckoutPath(t.Context(), worktree); !errors.Is(err, ErrCheckoutRefreshStopped) || found {
		t.Fatalf("closed observation: %v %v", found, err)
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("canceled observation allocated: %+v %v", rows, err)
	}
}

func TestObserveCheckoutPathSlowMetadataReturnsRetryableBusy(t *testing.T) {
	lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	worktree := filepath.Join(filepath.Dir(primary), "slow")
	builderGit(t, primary, "worktree", "add", "-b", "slow", worktree)
	reconcile.WithHEADSampler(func(ctx context.Context, _ string) (gitstate.HEADState, error) {
		<-ctx.Done()
		return gitstate.HEADState{}, errors.New("injected Git subprocess killed")
	})(lc.rec)
	started := time.Now()
	_, found, observeErr := lc.ObserveCheckoutPath(t.Context(), worktree)
	if found || !errors.Is(observeErr, ErrCheckoutMutationBusy) || !errors.Is(observeErr, context.DeadlineExceeded) {
		t.Fatalf("slow discovery lost bounded retry state: found=%v err=%v", found, observeErr)
	}
	if time.Since(started) > testTimingSlack(2*time.Second) {
		t.Fatal("metadata admission escaped its deadline")
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expired metadata admission allocated a checkout: %+v %v", rows, err)
	}
}

func TestObserveCheckoutPathSlowInventoryMakesProgressAcrossRetries(t *testing.T) {
	lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	// The first job must stay live, parked in the inventory, until it is released.
	lc.observationWorkTimeout = checkoutObservationTestWorkBudget
	worktree := filepath.Join(filepath.Dir(primary), "slow-inventory")
	builderGit(t, primary, "worktree", "add", "-b", "slow-inventory", worktree)
	release := make(chan struct{})
	var once sync.Once
	unpark := func() { once.Do(func() { close(release) }) }
	defer unpark()
	var calls atomic.Int32
	entered := make(chan struct{})
	var enterOnce sync.Once
	lc.observationInventory = func(ctx context.Context, path string) (*gitstate.FamilyInventory, error) {
		calls.Add(1)
		enterOnce.Do(func() { close(entered) })
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return gitstate.Inventory(ctx, path)
		}
	}
	_, found, err := lc.ObserveCheckoutPath(t.Context(), worktree)
	if found || !errors.Is(err, ErrCheckoutMutationBusy) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow inventory did not return bounded pending: found=%v err=%v", found, err)
	}
	firstJob := checkoutObservationJobForTest(lc, worktree)
	if firstJob == nil || firstJob.ctx.Err() != nil {
		t.Fatal("the caller's deadline stopped the shared inventory job")
	}
	// Git resolves the family before the inventory; retry only once the job is
	// parked inside it, so the retry below joins a job blocked in the inventory.
	select {
	case <-entered:
	case <-time.After(checkoutObservationTestWait):
		t.Fatal("the shared job never reached the inventory")
	}
	_, found, err = lc.ObserveCheckoutPath(t.Context(), worktree)
	if found || !errors.Is(err, ErrCheckoutMutationBusy) {
		t.Fatalf("blocked inventory retry did not remain pending: found=%v err=%v", found, err)
	}
	if checkoutObservationJobForTest(lc, worktree) != firstJob || calls.Load() != 1 {
		t.Fatal("retry replaced the in-flight inventory job")
	}
	unpark()
	checkout, found, err := observeCheckoutUntilSettled(t, lc, worktree)
	if err != nil || !found || checkout.FamilyID != familyID {
		t.Fatalf("retry did not finish continuing discovery: %+v found=%v err=%v", checkout, found, err)
	}
	if got := calls.Load(); got != 1 {
		currentJob := checkoutObservationJobForTest(lc, worktree)
		t.Fatalf("retry restarted slow inventory %d times; first_job=%p {%s}; current_job=%p {%s}",
			got, firstJob, checkoutObservationJobStateForTest(firstJob), currentJob, checkoutObservationJobStateForTest(currentJob))
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("continuing job did not allocate exactly one checkout: %+v %v", rows, err)
	}

	// A successfully shared result still requires each caller's authorization.
	denied := errors.New("another session cannot access this checkout")
	_, found, err = lc.ObserveCheckoutPath(t.Context(), worktree, func(string) error { return denied })
	if found || !errors.Is(err, denied) {
		t.Fatalf("cached result escaped caller authorization: found=%v err=%v", found, err)
	}
}

func TestObserveCheckoutPathSlowObservationRunsOnceAcrossRetries(t *testing.T) {
	lc, _, primary, _, _, _ := newCheckoutObservationFixture(t)
	// The injected 350ms HEAD sample plus slow Git must fit one job's budget.
	lc.observationWorkTimeout = checkoutObservationTestWorkBudget
	worktree := filepath.Join(filepath.Dir(primary), "slow-observe")
	builderGit(t, primary, "worktree", "add", "-b", "slow-observe", worktree)
	var calls atomic.Int32
	reconcile.WithHEADSampler(func(ctx context.Context, root string) (gitstate.HEADState, error) {
		calls.Add(1)
		timer := time.NewTimer(350 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return gitstate.HEADState{}, ctx.Err()
		case <-timer.C:
			return gitstate.SampleHEAD(ctx, root)
		}
	})(lc.rec)
	_, found, err := lc.ObserveCheckoutPath(t.Context(), worktree)
	if found || !errors.Is(err, ErrCheckoutMutationBusy) {
		t.Fatalf("slow observation did not return pending: found=%v err=%v", found, err)
	}
	checkout, found, err := observeCheckoutUntilSettled(t, lc, worktree)
	if err != nil || !found || checkout.CheckoutID == "" {
		t.Fatalf("slow observation never progressed: %+v found=%v err=%v", checkout, found, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("retry restarted HEAD metadata %d times", got)
	}
}

// checkoutDiscoveryReason is the reason of a pending discovery refusal, ""
// for any other outcome.
func checkoutDiscoveryReason(err error) string {
	var pending *CheckoutDiscoveryPendingError
	if errors.As(err, &pending) {
		return pending.Reason
	}
	return ""
}

func TestObserveCheckoutPathStuckJobsStayBoundedWithoutRefusingOtherFamilies(t *testing.T) {
	lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	release := make(chan struct{})
	defer close(release)
	var entered atomic.Int32
	lc.observationInventory = func(context.Context, string) (*gitstate.FamilyInventory, error) {
		entered.Add(1)
		<-release // Deliberately model a dependency that ignores cancellation.
		return nil, context.Canceled
	}
	// Capacity is accounted to the family the pre-check names. Every worker
	// proves the fixture's real family through Git, then stalls in Inventory.
	observe := func(family string, i int) (*checkoutObservationJob, error) {
		path := filepath.Join(primary, fmt.Sprintf("%s-%d", family, i))
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return lc.checkoutObservation(path, checkoutObservationTarget{root: primary, familyID: family}, true)
	}
	var jobs []*checkoutObservationJob
	for f := 0; f < checkoutObservationStuckCapacity/checkoutObservationFamilyCapacity; f++ {
		family := fmt.Sprintf("full-%d", f)
		for i := 0; i < checkoutObservationFamilyCapacity; i++ {
			job, err := observe(family, i)
			if err != nil {
				t.Fatal(err)
			}
			jobs = append(jobs, job)
		}
		if _, err := observe(family, checkoutObservationFamilyCapacity); checkoutDiscoveryReason(err) != checkoutDiscoveryFamilyCapacity {
			t.Fatalf("full family admitted another discovery: %v", err)
		}
	}
	partial, err := observe("partial", 0)
	if err != nil {
		t.Fatal(err)
	}
	jobs = append(jobs, partial)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for int(entered.Load()) < len(jobs) {
		if ctx.Err() != nil {
			t.Fatalf("workers did not enter inventory: %d of %d", entered.Load(), len(jobs))
		}
		time.Sleep(time.Millisecond)
	}
	for _, job := range jobs {
		job.cancel() // Expiry must not release capacity before the worker exits.
	}
	// Past the daemon-wide stuck bound, a family that owns stuck work is
	// refused below its own bound, and a stuck path keeps draining.
	for i := 1; i < 2*checkoutObservationStuckCapacity; i++ {
		if _, err := observe("partial", i); checkoutDiscoveryReason(err) != checkoutDiscoveryStuckCapacity {
			t.Fatalf("family with stuck work escaped the stuck bound: %v", err)
		}
	}
	if _, err := observe("partial", 0); checkoutDiscoveryReason(err) != checkoutDiscoveryDraining {
		t.Fatalf("stuck path was not draining: %v", err)
	}
	// A family without stuck work is never refused for another family's.
	if job, err := observe("fresh", 0); err != nil || job == nil {
		t.Fatalf("family without stuck work was refused: %v", err)
	}
	lc.observationMu.Lock()
	active := len(lc.observationJobs)
	lc.observationMu.Unlock()
	if want := len(jobs) + 1; active != want || int(entered.Load()) > want {
		t.Fatalf("discovery bound escaped: jobs=%d workers=%d, want %d", active, entered.Load(), want)
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("read-only jobs allocated checkout state: %+v %v", rows, err)
	}
}

func TestObserveCheckoutPathCloseCancelsAndJoinsMetadata(t *testing.T) {
	lc, _, primary, _, _, _ := newCheckoutObservationFixture(t)
	entered := make(chan struct{})
	exited := make(chan struct{})
	lc.observationInventory = func(ctx context.Context, _ string) (*gitstate.FamilyInventory, error) {
		close(entered)
		<-ctx.Done()
		close(exited)
		return nil, ctx.Err()
	}
	if _, err := lc.checkoutObservation(primary, checkoutObservationTarget{}, true); err != nil {
		t.Fatal(err)
	}
	<-entered
	if err := lc.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	default:
		t.Fatal("Close returned before metadata work stopped")
	}
	lc.observationMu.Lock()
	active := len(lc.observationJobs)
	lc.observationMu.Unlock()
	if active != 0 {
		t.Fatalf("Close retained %d discovery jobs", active)
	}
	if _, err := lc.checkoutObservation(primary, checkoutObservationTarget{}, true); !errors.Is(err, ErrCheckoutRefreshStopped) {
		t.Fatalf("closed lifecycle admitted new work: %v", err)
	}
}

func TestObserveCheckoutPathRejectsInventoryWithReboundGitMarker(t *testing.T) {
	lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
	worktree := filepath.Join(filepath.Dir(primary), "rebound")
	sibling := filepath.Join(filepath.Dir(primary), "sibling")
	builderGit(t, primary, "worktree", "add", "-b", "rebound", worktree)
	builderGit(t, primary, "worktree", "add", "-b", "sibling", sibling)
	otherMarker, err := os.ReadFile(filepath.Join(sibling, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	var inventories atomic.Int32
	lc.observationInventory = func(ctx context.Context, path string) (*gitstate.FamilyInventory, error) {
		inventories.Add(1)
		inv, err := gitstate.Inventory(ctx, path)
		if err != nil {
			return nil, err
		}
		// Force the exact gap between Inventory and the later proof snapshots.
		if err := os.WriteFile(filepath.Join(worktree, ".git"), otherMarker, 0o644); err != nil {
			return nil, err
		}
		return inv, nil
	}
	// Judge the job that received the pre-rebind inventory, not a request retry
	// loop. Slow Git can outlast the request wait, the refused job is then
	// forgotten, and a retry's fresh inventory legitimately sees the new binding.
	job, err := lc.checkoutObservation(pathkey.CanonicalExistingRoot(worktree), checkoutObservationTarget{}, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.done:
	case <-time.After(10 * time.Second):
		t.Fatal("checkout observation did not finish")
	}
	if job.proof != nil || job.found || !errors.Is(job.proofErr, ErrCheckoutMutationStale) {
		t.Fatalf("old inventory acquired new binding authority: proof=%v found=%v err=%v", job.proof != nil, job.found, job.proofErr)
	}
	if n := inventories.Load(); n != 1 {
		t.Fatalf("observation took %d inventories, want only the pre-rebind one", n)
	}
	rows, err := catalog.ListCheckouts(t.Context(), familyID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("inconsistent proof allocated checkout: %+v %v", rows, err)
	}
}

func TestObserveCheckoutPathRejectsBindingChangesWhileProofIsPending(t *testing.T) {
	for _, change := range []string{"root", "git_marker", "commondir_marker", "common_directory"} {
		t.Run(change, func(t *testing.T) {
			lc, catalog, primary, familyID, _, _ := newCheckoutObservationFixture(t)
			// The proof and the later admission share one job; slow Git must not expire it.
			lc.observationWorkTimeout = checkoutObservationTestWorkBudget
			worktree := filepath.Join(filepath.Dir(primary), "pending-proof")
			builderGit(t, primary, "worktree", "add", "-b", "pending-proof", worktree)
			job, err := lc.checkoutObservation(pathkey.CanonicalExistingRoot(worktree), checkoutObservationTarget{}, true)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-job.proofReady:
			case <-time.After(checkoutObservationTestWait):
				t.Fatal("read-only proof did not finish")
			}
			if job.proofErr != nil || job.proof == nil {
				t.Fatalf("proof failed: %v", job.proofErr)
			}
			switch change {
			case "root":
				if err := os.Rename(worktree, worktree+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(worktree, 0o755); err != nil {
					t.Fatal(err)
				}
				marker, err := os.ReadFile(filepath.Join(worktree+"-old", ".git"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(worktree, ".git"), marker, 0o644); err != nil {
					t.Fatal(err)
				}
			case "git_marker":
				marker := filepath.Join(worktree, ".git")
				content, err := os.ReadFile(marker)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(marker, append(content, '\n'), 0o644); err != nil {
					t.Fatal(err)
				}
			case "commondir_marker":
				if err := os.Remove(filepath.Join(job.proof.inventory.GitDir, "commondir")); err != nil {
					t.Fatal(err)
				}
			case "common_directory":
				common := job.proof.inventory.CommonDir
				if err := os.Rename(common, common+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(common, 0o755); err != nil {
					t.Fatal(err)
				}
				// Preserve the worktree GitDir identity while replacing its family.
				if err := os.Rename(filepath.Join(common+"-old", "worktrees"), filepath.Join(common, "worktrees")); err != nil {
					t.Fatal(err)
				}
			}
			_, found, err := observeCheckoutUntilSettled(t, lc, worktree)
			if found || !errors.Is(err, ErrCheckoutMutationStale) {
				t.Fatalf("pending proof survived %s replacement: found=%v err=%v", change, found, err)
			}
			rows, err := catalog.ListCheckouts(t.Context(), familyID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("invalid proof allocated checkout: %+v %v", rows, err)
			}
		})
	}
}

func checkoutObservationJobStateForTest(job *checkoutObservationJob) string {
	if job == nil {
		return "not registered"
	}
	proof, result := "pending", "pending"
	select {
	case <-job.proofReady:
		proof = fmt.Sprintf("error=%v", job.proofErr)
	default:
	}
	select {
	case <-job.done:
		result = fmt.Sprintf("found=%v error=%v", job.found, job.err)
	default:
	}
	return fmt.Sprintf("context=%v proof={%s} result={%s}", job.ctx.Err(), proof, result)
}

func completedCheckoutObservationForTest(t *testing.T) (*CheckoutLifecycle, *checkoutObservationJob, string, *atomic.Int32) {
	t.Helper()
	lc, _, primary, _, _, _ := newCheckoutObservationFixture(t)
	// Callers reuse the completed job after setup; it must not expire first.
	lc.observationWorkTimeout = checkoutObservationTestWorkBudget
	worktree := filepath.Join(filepath.Dir(primary), "completed")
	builderGit(t, primary, "worktree", "add", "-b", "completed", worktree)
	calls := &atomic.Int32{}
	lc.observationInventory = func(ctx context.Context, path string) (*gitstate.FamilyInventory, error) {
		calls.Add(1)
		return gitstate.Inventory(ctx, path)
	}
	job, err := lc.checkoutObservation(pathkey.CanonicalExistingRoot(worktree), checkoutObservationTarget{}, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.proofReady:
	case <-time.After(checkoutObservationTestWait):
		t.Fatal("observation proof did not finish")
	}
	if job.proofErr != nil || job.proof == nil {
		t.Fatalf("observation proof failed: %v", job.proofErr)
	}
	// This fixture is an authorized own-CWD observation, without a foreground
	// timeout race during setup. The retry below exercises the public method.
	if err := lc.approveCheckoutObservation(job); err != nil {
		t.Fatal(err)
	}
	select {
	case <-job.done:
	case <-time.After(checkoutObservationTestWait):
		t.Fatal("authorized observation did not finish")
	}
	if job.err != nil || !job.found {
		t.Fatalf("authorized observation failed: found=%v err=%v", job.found, job.err)
	}
	return lc, job, worktree, calls
}

func TestObserveCheckoutPathValidationFailuresPreserveCompletedJob(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"caller_deadline", context.DeadlineExceeded},
		{"caller_canceled", context.Canceled},
		{"catalog_busy", fmt.Errorf("catalog read: %w", ErrCheckoutMutationBusy)},
		{"catalog_failure", errors.New("catalog read failed")},
		{"primary_unavailable", fmt.Errorf("known family has no primary: %w", ErrCheckoutNotTracked)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lc, job, worktree, calls := completedCheckoutObservationForTest(t)
			// The production foreground validation branch returns this error:
			// retaining reusable work must never turn a refusal into success.
			if got := job.invalidateStaleProof(tc.err); got != tc.err {
				t.Fatalf("validation error was not preserved: got=%v want=%v", got, tc.err)
			}
			if err := job.ctx.Err(); err != nil {
				t.Fatalf("reader failure canceled valid shared discovery: %v", err)
			}
			if current := checkoutObservationJobForTest(lc, worktree); current != job {
				t.Fatal("reader failure discarded the completed shared job")
			}
			checkout, found, err := observeCheckoutUntilSettled(t, lc, worktree)
			if err != nil || !found || checkout.CheckoutID != job.checkout.CheckoutID {
				t.Fatalf("later reader did not reuse validated completion: %+v found=%v err=%v", checkout, found, err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("later reader restarted Inventory %d times", got)
			}
		})
	}
}

func TestObserveCheckoutPathStaleValidationStillInvalidatesCompletedJob(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"stale", ErrCheckoutMutationStale},
		{"wrapped_stale", fmt.Errorf("cached physical proof: %w", ErrCheckoutMutationStale)},
		{"stale_and_deadline", errors.Join(context.DeadlineExceeded, ErrCheckoutMutationStale)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lc, job, worktree, _ := completedCheckoutObservationForTest(t)
			if got := job.invalidateStaleProof(tc.err); got != tc.err {
				t.Fatalf("stale validation error was not preserved: %v", got)
			}
			if !errors.Is(job.ctx.Err(), context.Canceled) {
				t.Fatal("positively stale proof remained live")
			}
			deadline := time.Now().Add(time.Second)
			for checkoutObservationJobForTest(lc, worktree) == job && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if checkoutObservationJobForTest(lc, worktree) == job {
				t.Fatal("invalidated proof did not drain from discovery registry")
			}
		})
	}
}

func BenchmarkObserveCheckoutPath(b *testing.B) {
	lc, _, primary, _, _, _ := newCheckoutObservationFixture(b)
	var busy, successful int
	var successTime time.Duration
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		worktree := filepath.Join(filepath.Dir(primary), fmt.Sprintf("observed-%d", i))
		builderGit(b, primary, "worktree", "add", "-b", fmt.Sprintf("observed-%d", i), worktree)
		b.StartTimer()
		started := time.Now()
		checkout, found, err := lc.ObserveCheckoutPath(context.Background(), worktree)
		elapsed := time.Since(started)
		b.StopTimer()
		if errors.Is(err, ErrCheckoutMutationBusy) {
			busy++
			continue
		}
		if err != nil || !found || checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
			b.Fatalf("observe: %+v found=%v err=%v", checkout, found, err)
		}
		successful++
		successTime += elapsed
	}
	b.ReportMetric(float64(busy), "busy-admissions")
	b.ReportMetric(float64(successful), "successful-admissions")
	if successful != 0 {
		b.ReportMetric(float64(successTime.Nanoseconds())/float64(successful), "success-ns/admission")
	}
}

func BenchmarkObserveCheckoutPathCachedProof(b *testing.B) {
	lc, _, primary, _, _, _ := newCheckoutObservationFixture(b)
	worktree := filepath.Join(filepath.Dir(primary), "cached")
	builderGit(b, primary, "worktree", "add", "-b", "cached", worktree)
	var inventories atomic.Int32
	lc.observationInventory = func(ctx context.Context, path string) (*gitstate.FamilyInventory, error) {
		inventories.Add(1)
		return gitstate.Inventory(ctx, path)
	}
	checkout, found, err := observeCheckoutUntilSettled(b, lc, worktree)
	if err != nil || !found {
		b.Fatalf("initial observation: found=%v err=%v", found, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		again, found, err := lc.ObserveCheckoutPath(context.Background(), worktree)
		if err != nil || !found || again.CheckoutID != checkout.CheckoutID {
			b.Fatalf("cached observation: %+v found=%v err=%v", again, found, err)
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(inventories.Load()), "inventory-calls")
}
