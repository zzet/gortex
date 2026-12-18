package indexer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/search"
)

// lifecycleGrace is the pair of windows the lifecycle tests run against.
// They are wall-clock durations only in name: the fixture drives a manual
// clock, so nothing here ever waits.
var lifecycleGrace = reconcile.Config{
	AvailabilityGrace: 30 * time.Second,
	RemovalGrace:      30 * time.Second,
}

// manualClock is the lifecycle's and the reconciler's only source of time.
// Every deadline the catalog stores is measured from it, so a test can put a
// grace window in the past without sleeping through it.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock() *manualClock {
	return &manualClock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fakeWatcher records the attach / detach calls the lifecycle makes, which
// is what "the watcher followed the tracked set" means from outside.
type fakeWatcher struct {
	mu       sync.Mutex
	attached map[string]bool
	calls    []string
}

func newFakeWatcher() *fakeWatcher {
	return &fakeWatcher{attached: map[string]bool{}}
}

func (w *fakeWatcher) AddRepo(prefix string, _ config.WatchConfig) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.attached[prefix] = true
	w.calls = append(w.calls, "add:"+prefix)
	return nil
}

func (w *fakeWatcher) RemoveRepo(prefix string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.attached, prefix)
	w.calls = append(w.calls, "remove:"+prefix)
	return nil
}

func (w *fakeWatcher) isAttached(prefix string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.attached[prefix]
}

// countingNotifier stands in for the MCP server's session fan-out.
type countingNotifier struct {
	mu          sync.Mutex
	invalidated int
	analysed    int
}

func (n *countingNotifier) InvalidateSessionScopes() {
	n.mu.Lock()
	n.invalidated++
	n.mu.Unlock()
}

func (n *countingNotifier) RunAnalysis() {
	n.mu.Lock()
	n.analysed++
	n.mu.Unlock()
}

func (n *countingNotifier) counts() (int, int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.invalidated, n.analysed
}

// lifecycleFixture is one test's store, indexer, config and lifecycle. The
// store is a real sqlite one: the guarded allocations, the cascades and the
// partial-unique primary index are most of what these tests exercise.
type lifecycleFixture struct {
	t       *testing.T
	dir     string
	dbPath  string
	cfgPath string
	store   *store_sqlite.Store
	catalog *store_sqlite.Catalog
	cm      *config.ConfigManager
	mi      *MultiIndexer
	lc      *CheckoutLifecycle
	watcher *fakeWatcher
	notify  *countingNotifier
	clock   *manualClock
	logger  *zap.Logger
}

func newLifecycleFixture(t *testing.T, loggers ...*zap.Logger) *lifecycleFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}
	dir := t.TempDir()
	f := &lifecycleFixture{
		t:       t,
		dir:     dir,
		dbPath:  filepath.Join(dir, "store.sqlite"),
		cfgPath: filepath.Join(dir, "config.yaml"),
		watcher: newFakeWatcher(),
		notify:  &countingNotifier{},
		clock:   newManualClock(),
	}

	gc := &config.GlobalConfig{}
	gc.SetConfigPath(f.cfgPath)
	require.NoError(t, gc.Save())

	if len(loggers) > 0 {
		f.logger = loggers[0]
	}
	f.open()
	return f
}

// open builds the store, indexer and lifecycle over the fixture's paths. It
// is separate from construction so a test can simulate a daemon restart by
// dropping the whole stack and building a fresh one over the same files.
func (f *lifecycleFixture) open() {
	f.t.Helper()
	logger := f.logger
	if logger == nil {
		logger = zap.NewNop()
	}
	store, err := store_sqlite.Open(f.dbPath)
	require.NoError(f.t, err)
	f.store = store
	f.catalog = store.Catalog()

	cm, err := config.NewConfigManager(f.cfgPath)
	require.NoError(f.t, err)
	f.cm = cm

	f.mi = NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, logger)
	lc, err := NewCheckoutLifecycle(CheckoutLifecycleConfig{
		MultiIndexer:  f.mi,
		ConfigManager: cm,
		Graph:         store,
		Logger:        logger,
		Reconcile:     lifecycleGrace,
		Clock:         f.clock.Now,
	})
	require.NoError(f.t, err)
	lc.SetWatcherSource(func() RepoWatcher { return f.watcher })
	lc.SetNotifier(f.notify)
	f.lc = lc
}

// restart tears the stack down and builds a new one over the same store and
// config file — a daemon stop and start, with everything durable intact.
func (f *lifecycleFixture) restart() {
	f.t.Helper()
	require.NoError(f.t, f.lc.Close())
	require.NoError(f.t, f.mi.Close(context.Background()))
	require.NoError(f.t, f.store.Close())
	f.open()
}

// close tears the stack down in the order the daemon does. The coordinators go
// first: each one may be part way through a build against this store, and
// closing the store under a live build is the one teardown order that turns a
// background write into a failure.
func (f *lifecycleFixture) close() {
	_ = f.lc.Close()
	_ = f.mi.Close(context.Background())
	_ = f.store.Close()
}

func TestViewBuildGateWaitUntilOpenBlocksUntilOpen(t *testing.T) {
	gate := NewViewBuildGate()
	result := make(chan error, 1)
	go func() {
		result <- gate.WaitUntilOpen(context.Background())
	}()

	select {
	case err := <-result:
		t.Fatalf("WaitUntilOpen returned before Open: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	gate.Open()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("WaitUntilOpen after Open: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitUntilOpen did not return after Open")
	}
}

func TestViewBuildGateWaitUntilOpenReady(t *testing.T) {
	gate := NewViewBuildGate()
	gate.Open()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := gate.WaitUntilOpen(ctx); err != nil {
		t.Fatalf("WaitUntilOpen on an open gate: %v", err)
	}
}

func TestViewBuildGateWaitUntilOpenHonorsCancellation(t *testing.T) {
	gate := NewViewBuildGate()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := gate.WaitUntilOpen(ctx); err != context.Canceled {
		t.Fatalf("WaitUntilOpen cancellation = %v, want %v", err, context.Canceled)
	}
}

func TestViewBuildGateWaitUntilOpenDoesNotConsumeActiveSlot(t *testing.T) {
	gate := NewViewBuildGate()
	gate.Open()

	release, err := gate.Acquire(context.Background(), ViewBuildBackground)
	if err != nil {
		t.Fatalf("Acquire active slot: %v", err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := gate.WaitUntilOpen(ctx); err != nil {
		t.Fatalf("WaitUntilOpen while the active slot is occupied: %v", err)
	}
}

func BenchmarkViewBuildGateWaitUntilOpenReady(b *testing.B) {
	gate := NewViewBuildGate()
	gate.Open()
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := gate.WaitUntilOpen(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCheckoutLifecycleCloseToleratesUninitializedTransitionOwner(t *testing.T) {
	lifecycle := &CheckoutLifecycle{}
	require.NoError(t, lifecycle.Close())
	require.NoError(t, lifecycle.Close(), "Close remains idempotent")
}

func TestCheckoutLifecycleCloseWaitsForAdmittedFamilyRetry(t *testing.T) {
	fixture := newLifecycleFixture(t)
	t.Cleanup(fixture.close)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	fixture.lc.retryMu.Lock()
	fixture.lc.familyRetryBarrier = func() {
		close(entered)
		<-release
	}
	deadline := fixture.lc.now().Add(time.Hour).Unix()
	fixture.lc.familyRetries["admitted-family-retry"] = familyRetry{
		deadline: deadline,
		timer:    time.NewTimer(time.Hour),
	}
	fixture.lc.retryMu.Unlock()

	retryDone := make(chan struct{})
	go func() {
		defer close(retryDone)
		fixture.lc.runFamilyRetry("admitted-family-retry", deadline)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("family retry was not admitted")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- fixture.lc.Close() }()
	require.Eventually(t, func() bool {
		fixture.lc.retryMu.Lock()
		defer fixture.lc.retryMu.Unlock()
		return fixture.lc.retryClosing
	}, 2*time.Second, time.Millisecond, "Close did not close retry admission")

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before the admitted retry completed: %v", err)
	default:
	}
	fixture.lc.scheduleFamilyRetryAt("during-close", fixture.lc.now().Add(time.Hour).Unix())
	fixture.lc.retryMu.Lock()
	_, scheduledDuringClose := fixture.lc.familyRetries["during-close"]
	fixture.lc.retryMu.Unlock()
	require.False(t, scheduledDuringClose, "Close must reject new family retries")

	unblock()
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not finish after the admitted retry completed")
	}
	select {
	case <-retryDone:
	case <-time.After(2 * time.Second):
		t.Fatal("family retry did not finish")
	}

	// Close is terminal: draining the admitted retry does not reopen the gate.
	// A retry admitted after Close would reconcile against a Store its owner is
	// already releasing, which is why the gate stays shut for the life of the
	// object — see the Close doc comment in checkout_lifecycle.go, and the
	// coordinator/transition/observation/repository gates, none of which reopen
	// either. The barrier stays installed as a fired-work detector: from here on
	// nothing may run it again.
	var lateAdmissions atomic.Int64
	fixture.lc.retryMu.Lock()
	fixture.lc.familyRetryBarrier = func() { lateAdmissions.Add(1) }
	fixture.lc.retryMu.Unlock()

	// New admission after Close is refused — on the retry gate, and with the
	// typed closed error on the repository-admission surface.
	afterCloseDeadline := fixture.lc.now().Add(time.Hour).Unix()
	fixture.lc.scheduleFamilyRetryAt("after-close", afterCloseDeadline)
	fixture.lc.retryMu.Lock()
	_, scheduledAfterClose := fixture.lc.familyRetries["after-close"]
	gateStillClosed := fixture.lc.retryClosing
	fixture.lc.retryMu.Unlock()
	require.False(t, scheduledAfterClose, "Close must keep rejecting family retries after the drain")
	require.True(t, gateStillClosed, "Close must leave retry admission closed")
	_, readErr := fixture.lc.AcquireRepositoryRead()
	require.ErrorIs(t, readErr, graphview.ErrRepositoryAdmissionsStopped)
	require.ErrorIs(t,
		fixture.lc.RegisterRepositoryOwner(context.Background(), "graph-after-close"),
		graphview.ErrRepositoryAdmissionsStopped)
	require.True(t, fixture.lc.RepositoryAdmissionClosed("prefix-after-close"),
		"every prefix is closed to admission once the lifecycle is closed")

	// A timer callback delayed past Close cannot resurrect the retry it was
	// scheduled for, in either window: after Close removed the entry, and in the
	// race where the callback still sees an entry Close has not yet cleared.
	fixture.lc.runFamilyRetry("admitted-family-retry", deadline)
	lateTimer := time.NewTimer(time.Hour)
	defer lateTimer.Stop()
	fixture.lc.retryMu.Lock()
	fixture.lc.familyRetries["late-callback"] = familyRetry{deadline: afterCloseDeadline, timer: lateTimer}
	fixture.lc.retryMu.Unlock()
	fixture.lc.runFamilyRetry("late-callback", afterCloseDeadline)
	require.Zero(t, lateAdmissions.Load(), "a callback delayed past Close must not be admitted")

	// Close is idempotent: the second call returns promptly, joins nothing and
	// re-runs no drained work, and it still clears the entry the late callback
	// left behind.
	secondClose := make(chan error, 1)
	go func() { secondClose <- fixture.lc.Close() }()
	select {
	case err := <-secondClose:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("a second Close blocked instead of returning")
	}
	require.Zero(t, lateAdmissions.Load(), "a second Close must not re-drain admitted work")
	fixture.lc.retryMu.Lock()
	remainingRetries := len(fixture.lc.familyRetries)
	fixture.lc.retryMu.Unlock()
	require.Zero(t, remainingRetries, "Close must leave no family retry timers behind")
}

// volumeEvidenceUsable reports whether this platform's path evidence carries
// the volume identity that separates "this root was deleted" from "the volume
// it lived on is not mounted right now".
//
// It samples a directory that certainly exists and reads gitstate's
// per-platform path-identity seam, so the answer comes from that seam rather
// than from a hardcoded list of operating systems: a platform that grows an
// implementation flips this to true on its own. The two conditions mirror the
// classifier's own precondition for confirming a prunable worktree, and a
// divergence between them cannot pass quietly — it lands the caller on the
// wrong arm, where the evidence assertion fails.
//
// Where it is false, deleting a directory proves nothing and the janitor
// correctly refuses to act on it; git's administrative record is the only
// removal evidence such a platform has.
func volumeEvidenceUsable(t *testing.T, dir string) bool {
	t.Helper()
	sample := gitstate.SamplePathEvidence(dir)
	if !sample.RootExists {
		t.Fatalf("volume evidence probe of %q found no such directory: %+v", dir, sample)
	}
	return sample.VolumeToken != "" && sample.VolumeKind != gitstate.VolumeKindUnsupported
}

// gitRepo creates a git repository with one Go file and returns its root.
func (f *lifecycleFixture) gitRepo(name string) string {
	f.t.Helper()
	root := filepath.Join(f.dir, name)
	require.NoError(f.t, os.MkdirAll(root, 0o755))
	runGit(f.t, root, "init", "-q", "-b", "main")
	runGit(f.t, root, "config", "user.email", "test@example.com")
	runGit(f.t, root, "config", "user.name", "Test")
	runGit(f.t, root, "config", "commit.gpgsign", "false")
	writeFile(f.t, filepath.Join(root, name+".go"), "package a\n\nfunc A() {}\n")
	runGit(f.t, root, "add", ".")
	runGit(f.t, root, "commit", "-q", "-m", "init")
	return root
}

// TestADependentCoordinatorAsksTheDaemonForTheCommittedBase is the wiring
// proof for the on-demand half of the committed-base consumer gate.
//
// The primitive works in isolation (TestAnUnpublishedPrimaryAsksTheFamilyForItsCommittedBase
// drives primaryBase with a stub, TestTheFirstDependentGetsTheCommittedBaseThePublisherDeferred
// drives RequestBase directly). Neither would catch the state this item's
// change would otherwise be in: a gate that defers the publication and a
// coordinator whose RequestBase was never wired, which is a base that is never
// published at all.
//
// So this drives the whole production chain, with nothing stubbed:
//
//	InitialBasePublisher.publish declines the owner-only family
//	  -> a worktree appears on the running daemon
//	  -> CheckoutLifecycle.Sweep -> applyCoordinators -> ensureCoordinator
//	  -> buildCoordinator wires RequestBase
//	  -> the coordinator's cycle -> primaryBase -> demandCommittedBase
//	  -> CheckoutLifecycle.requestDedicatedBase -> the advance registry
//	  -> InitialBasePublisher.RequestBase -> publish -> adoption
//
// It asserts on the outcome rather than on a count, because the coordinator
// runs on its own loop: what has to be true is that the base the daemon
// deferred gets published, that the publication says a CONSUMER asked for it,
// and that it is adopted.
func TestADependentCoordinatorAsksTheDaemonForTheCommittedBase(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	installStartupPublisherRuntime(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	root := f.gitRepo("coordinator-demand")
	registered, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, TrackSourceCLI)
	require.NoError(t, err)
	require.NotEmpty(t, registered.Prefix)

	publisher := startupPublisher(t, f)
	publisher.Schedule(registered.Prefix)
	publisher.BeginDraining()
	require.NoError(t, publisher.Wait(ctx))
	outcomes := publisher.Outcomes()
	require.Len(t, outcomes, 1)
	require.Equal(t, "no dependent checkout", outcomes[0].Skipped,
		"the premise: the daemon start deferred this family's committed base")
	require.Zero(t, f.familyOf(registered.Prefix).ActiveGenerationID)

	// The first sweep marks the startup inventory, so the worktree added after
	// it is a runtime discovery and is served eagerly rather than left dormant.
	_, err = f.lc.Sweep(ctx)
	require.NoError(t, err)
	f.worktreeOf(root, "coordinator-demand-dependent")
	report, err := f.lc.Sweep(ctx)
	require.NoError(t, err)
	require.Positive(t, report.Coordinators,
		"the runtime-added worktree got no coordinator, so nothing could ask")

	deadline := time.Now().Add(90 * time.Second)
	var demanded InitialBasePublication
	for {
		for _, outcome := range publisher.Outcomes() {
			if outcome.Demanded {
				demanded = outcome
			}
		}
		if demanded.RepoPrefix != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no dependent ever asked for the deferred committed base; outcomes=%+v",
				publisher.Outcomes())
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.NoError(t, demanded.Err)
	require.Empty(t, demanded.Skipped, "the demanded publication was declined")
	require.Positive(t, demanded.GenerationID)
	require.Equal(t, registered.Prefix, demanded.RepoPrefix)
	require.Equal(t, demanded.GenerationID, f.familyOf(registered.Prefix).ActiveGenerationID,
		"the on-demand publication was not adopted")
}

// gitRepoWithDependent is gitRepo plus one linked worktree, so the family the
// registration creates has a CONSUMER for its committed base.
//
// It exists because publication is gated on a reader. A committed base is only
// ever read by a dependent checkout or a ref view — the owner's own route stays
// on generation 0 — so InitialBasePublisher.publish declines an owner-only
// family with "no dependent checkout" (see dedicatedBaseConsumers). A fixture
// that wants a published base therefore has to be a family that has somewhere
// to publish one TO, and the cheapest such family is the one the product sees
// most: a primary plus a linked worktree.
//
// The worktree is added BEFORE the caller registers the repository, because the
// checkout rows are allocated by the family reconciliation Register runs
// (reconcileFamilyNow), and a worktree created afterwards is not in that
// family's census until the next sweep.
func (f *lifecycleFixture) gitRepoWithDependent(name string) string {
	f.t.Helper()
	root := f.gitRepo(name)
	f.worktreeOf(root, name+"-dependent")
	return root
}

// worktreeOf adds a linked worktree of an existing repository.
func (f *lifecycleFixture) worktreeOf(main, name string) string {
	f.t.Helper()
	root := filepath.Join(f.dir, name)
	runGit(f.t, main, "worktree", "add", "-q", "-b", name, root)
	writeFile(f.t, filepath.Join(root, name+".go"), "package a\n\nfunc B() {}\n")
	return root
}

// familyOf reads the family a tracked prefix belongs to, through the same
// dedicated-graph binding the sweep uses.
func (f *lifecycleFixture) familyOf(prefix string) store_sqlite.DedicatedGraph {
	f.t.Helper()
	row, ok, err := f.catalog.GetDedicatedGraph(context.Background(), GraphIDFor(prefix))
	require.NoError(f.t, err)
	require.Truef(f.t, ok, "prefix %s has no dedicated-graph binding", prefix)
	return row
}

func (f *lifecycleFixture) checkoutOf(prefix string) store_sqlite.Checkout {
	f.t.Helper()
	binding := f.familyOf(prefix)
	row, ok, err := f.catalog.GetCheckout(context.Background(), binding.OwnerCheckoutID)
	require.NoError(f.t, err)
	require.Truef(f.t, ok, "prefix %s has no checkout row", prefix)
	return row
}

// configPaths reads the tracked-repository list back off disk, which is the
// only thing that survives a restart.
func (f *lifecycleFixture) configPaths() []string {
	f.t.Helper()
	saved, err := config.LoadGlobal(f.cfgPath)
	require.NoError(f.t, err)
	out := make([]string, 0, len(saved.Repos))
	for _, entry := range saved.Repos {
		out = append(out, entry.Path)
	}
	return out
}

// assertRegistered states everything one explicit registration must leave
// behind, whichever surface asked for it.
func (f *lifecycleFixture) assertRegistered(prefix, root string, source store_sqlite.IntentSourceKind) {
	f.t.Helper()
	ctx := context.Background()

	binding := f.familyOf(prefix)
	assert.Equal(f.t, prefix, binding.RepoPrefix, "the graph row binds the repo prefix")
	assert.Equal(f.t, reconcile.GraphStateReady, binding.State)

	family, ok, err := f.catalog.GetRepositoryFamily(ctx, binding.FamilyID)
	require.NoError(f.t, err)
	require.True(f.t, ok, "the family row exists")
	assert.Equal(f.t, FamilyIDFor(family.CommonDirIdentity), family.FamilyID,
		"the family id is derived from the common dir, so it is reproducible")

	checkout := f.checkoutOf(prefix)
	assert.Equal(f.t, store_sqlite.CheckoutStateReady, checkout.State)
	assert.Equal(f.t, store_sqlite.CheckoutModeDedicated, checkout.DesiredMode)
	assert.Equal(f.t, store_sqlite.CheckoutModeDedicated, checkout.EffectiveMode)
	assert.NotEmpty(f.t, checkout.Incarnation)
	assert.NotEmpty(f.t, checkout.AdminName)

	intents, err := f.catalog.ListTrackingIntents(ctx, checkout.CheckoutID)
	require.NoError(f.t, err)
	require.Len(f.t, intents, 1, "one intent, from the surface that asked")
	assert.Equal(f.t, source, intents[0].SourceKind)
	assert.True(f.t, intents[0].Active)

	_, present, err := f.catalog.GetCheckoutPathEvidence(ctx, checkout.CheckoutID)
	require.NoError(f.t, err)
	assert.True(f.t, present, "the removal test needs a stored sample of the root")

	assert.True(f.t, f.watcher.isAttached(prefix), "the watcher follows a tracked repo")
	assert.Contains(f.t, f.configPaths(), root, "the tracked set is persisted")
	assert.NotNil(f.t, f.mi.GetMetadata(prefix), "the repo is in the corpus")
}

// TestCheckoutLifecycleTrackSurfaceParity drives both explicit track surfaces
// and asserts they leave identical state behind. The surfaces differ in one
// thing only — who is recorded as having asked.
func TestCheckoutLifecycleTrackSurfaceParity(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	cliRoot := f.gitRepo("via-cli")
	mcpRoot := f.gitRepo("via-mcp")

	cli, err := f.lc.Register(ctx, config.RepoEntry{Path: cliRoot}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, cli.CatalogErr)
	require.False(t, cli.AlreadyTracked)

	mcp, err := f.lc.Register(ctx, config.RepoEntry{Path: mcpRoot}, TrackSourceMCP)
	require.NoError(t, err)
	require.NoError(t, mcp.CatalogErr)
	require.False(t, mcp.AlreadyTracked)

	f.assertRegistered(cli.Prefix, cliRoot, TrackSourceCLI)
	f.assertRegistered(mcp.Prefix, mcpRoot, TrackSourceMCP)

	// Separate repositories are separate families with their own primaries.
	assert.NotEqual(t, cli.FamilyID, mcp.FamilyID)
	assert.True(t, f.familyOf(cli.Prefix).IsPrimaryBase)
	assert.True(t, f.familyOf(mcp.Prefix).IsPrimaryBase)

	// The analysis runs on the lifecycle's maintenance lane, coalesced: the
	// two tracks rerun it at least once, after both, never on the caller.
	require.True(t, f.lc.waitAnalysisIdle(30*time.Second), "the analysis lane did not settle")
	invalidated, analysed := f.notify.counts()
	assert.Equal(t, 2, invalidated, "each track invalidates the session scopes")
	assert.GreaterOrEqual(t, analysed, 1, "the tracks rerun the analysis")

	// Re-registering is idempotent: the identity is reused, not minted again.
	again, err := f.lc.Register(ctx, config.RepoEntry{Path: cliRoot}, TrackSourceCLI)
	require.NoError(t, err)
	assert.True(t, again.AlreadyTracked)
	assert.Equal(t, cli.CheckoutID, again.CheckoutID)
	assert.Equal(t, cli.Incarnation, again.Incarnation)
}

// TestCheckoutLifecycleUntrackSurfaceParity untracks through both surfaces
// and asserts the same teardown ran: no checkout rows, no watcher, no config
// entry — and a later track mints a genuinely new identity rather than
// resurrecting the old one.
func TestCheckoutLifecycleUntrackSurfaceParity(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		source store_sqlite.IntentSourceKind
	}{
		{name: "cli", source: TrackSourceCLI},
		{name: "mcp", source: TrackSourceMCP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := f.gitRepo("untrack-" + tc.name)
			tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, tc.source)
			require.NoError(t, err)
			require.NoError(t, tracked.CatalogErr)
			familyID := tracked.FamilyID
			require.NotEmpty(t, familyID)

			result, err := f.lc.Untrack(ctx, root)
			require.NoError(t, err)
			assert.Equal(t, tracked.Prefix, result.Prefix)
			assert.Equal(t, []string{string(tc.source)}, result.Revoked)
			if result.Pending {
				finishRepositoryCleanup(t, f.lc, tracked.Prefix)
			}

			checkouts, err := f.catalog.ListCheckouts(ctx, familyID)
			require.NoError(t, err)
			assert.Empty(t, checkouts, "the forget saga removes the checkout row")
			_, ok, err := f.catalog.GetDedicatedGraph(ctx, GraphIDFor(tracked.Prefix))
			require.NoError(t, err)
			assert.False(t, ok, "the graph binding goes with it")

			assert.False(t, f.watcher.isAttached(tracked.Prefix), "the watcher is detached")
			assert.Nil(t, f.mi.GetMetadata(tracked.Prefix), "the repo leaves the corpus")
			assert.NotContains(t, f.configPaths(), root, "the config no longer lists it")

			// Tracking the same path again is a new checkout, not the old one.
			retracked, err := f.lc.Register(ctx, config.RepoEntry{Path: root}, tc.source)
			require.NoError(t, err)
			require.NoError(t, retracked.CatalogErr)
			assert.Equal(t, familyID, retracked.FamilyID, "the family survives its checkouts")
			assert.NotEqual(t, tracked.CheckoutID, retracked.CheckoutID)
			assert.NotEqual(t, tracked.Incarnation, retracked.Incarnation)
			assert.True(t, f.watcher.isAttached(retracked.Prefix))
		})
	}
}

// TestCheckoutLifecycleReloadDiff covers both halves of a configuration
// reload: an added entry is registered exactly as an explicit track would
// be, a removed entry that something else can serve is retired, and a
// removed entry that nothing else can serve records a pending transition
// instead of deleting a corpus nobody asked to lose.
func TestCheckoutLifecycleReloadDiff(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	main := f.gitRepo("reload-main")
	worktree := f.worktreeOf(main, "reload-wt")
	held := f.worktreeOf(main, "reload-held")

	gc := f.cm.Global()
	require.NoError(t, gc.AddRepo(config.RepoEntry{Path: main, Name: "reload-main"}))
	require.NoError(t, gc.AddRepo(config.RepoEntry{Path: worktree, Name: "reload-wt"}))
	require.NoError(t, gc.AddRepo(config.RepoEntry{Path: held, Name: "reload-held"}))
	require.NoError(t, gc.Save())

	added, err := f.lc.ApplyReload(ctx)
	require.NoError(t, err)
	assert.Equal(t, 3, added.Added)
	assert.Equal(t, 0, added.Removed)
	f.assertRegistered("reload-main", main, TrackSourceConfig)
	f.assertRegistered("reload-wt", worktree, TrackSourceConfig)
	f.assertRegistered("reload-held", held, TrackSourceConfig)
	require.True(t, f.familyOf("reload-main").IsPrimaryBase,
		"the first checkout registered holds the family's primary base")
	require.False(t, f.familyOf("reload-wt").IsPrimaryBase)
	require.False(t, f.familyOf("reload-held").IsPrimaryBase)

	// Both worktrees are live non-primary checkouts of a family that has a
	// ready primary, so dropping them from the config retires them — even one
	// whose payload a reader still holds. That one's purge waits for the
	// reader, so it is reported pending rather than removed. The
	// registration's own producers can hold a payload the same way on a
	// loaded machine, so either worktree may have its purge deferred; the pin
	// makes that certain for one of them.
	pin := f.lc.ViewLeases().AcquireBaseCorpus("reload-held")
	defer pin.Release() // An early failure must not leave Close waiting on the reader.
	require.True(t, pin.OwnerPinned(), "the serving pin carries no repository owner")
	require.NoError(t, gc.RemoveRepo(worktree))
	require.NoError(t, gc.RemoveRepo(held))
	require.NoError(t, gc.Save())
	removed, err := f.lc.ApplyReload(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, removed.Removed+removed.Pending)
	assert.GreaterOrEqual(t, removed.Pending, 1,
		"a retirement whose purge still waits for a reader was reported as finished")
	assert.Empty(t, removed.Errors)
	require.NotNil(t, f.mi.GetMetadata("reload-held"),
		"the purge did not wait for the pinned reader, so this step proves nothing about a deferred cleanup")
	// A deferred worktree stays listed until its purge lands, but its removal
	// is already the cleanup's: a reload in between has nothing left to retire.
	between, err := f.lc.ApplyReload(ctx)
	require.NoError(t, err)
	assert.Zero(t, between.Removed+between.Pending,
		"a reload during a deferred purge retired a worktree a second time")
	// Nothing but the lifecycle's own cleanup runtime finishes the purge.
	pin.Release()
	require.Eventually(t, func() bool {
		for _, prefix := range []string{"reload-wt", "reload-held"} {
			if f.mi.GetMetadata(prefix) != nil || f.lc.RepositoryAdmissionClosed(prefix) {
				return false
			}
		}
		return true
	}, 30*time.Second, 10*time.Millisecond, "a removal the reload counted was never purged")
	assert.False(t, f.watcher.isAttached("reload-wt"))
	assert.False(t, f.watcher.isAttached("reload-held"))

	// The main checkout owns the family's primary base: nothing is left to
	// serve it from, so its removal is recorded and NOT applied.
	mainCheckout := f.checkoutOf("reload-main")
	require.NoError(t, gc.RemoveRepo(main))
	require.NoError(t, gc.Save())
	pending, err := f.lc.ApplyReload(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, pending.Removed)
	assert.Equal(t, 1, pending.Pending)
	assert.NotNil(t, f.mi.GetMetadata("reload-main"),
		"a config edit must not silently delete the only servable checkout")

	transition, ok, err := f.catalog.GetIntentTransition(ctx, mainCheckout.CheckoutID)
	require.NoError(t, err)
	require.True(t, ok, "the removal is recorded as a pending transition")
	assert.Equal(t, store_sqlite.IntentTransitionPending, transition.State)
	assert.Equal(t, store_sqlite.CheckoutModeAutomatic, transition.RequestedMode)

	// A second reload over the same state does not stack a second
	// transition, and still does not delete.
	repeat, err := f.lc.ApplyReload(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, repeat.Pending)
	assert.NotNil(t, f.mi.GetMetadata("reload-main"))
}

// TestCheckoutLifecycleSweepRemovesVanishedWorktree and
// TestCheckoutLifecycleSweepRecoversDeletedGraphRetirement were removed with
// the model-free rebuild. Their setup required lc.Register(worktree,
// TrackSourceCLI) to synchronously build and route a dedicated worktree corpus
// (populated durable generations, a materializable route) — the removed
// promotion-shell / dedicated-base model (buildDedicatedCorpusSnapshot,
// ensurePromotedRepoShell). On the model-free tree tracking binds the dedicated
// checkout lazily, so the checkout is not routed and owns no gen-0 payload at
// Register time, and the tests fail before reaching any retirement assertion.
// The kept generation-retirement machinery is covered by
// generation_retirement_test.go and generation_retirement_pagination_test.go.

// TestCheckoutLifecycleSweepReachesAConfiguredButUnindexedRepo covers the
// family the corpus cannot name: a configured repository whose root could not
// be reached at boot has catalog rows and no corpus metadata, so a sweep that
// enumerated only what is indexed would never reconcile it — and availability
// handling would never engage for the one checkout it exists for.
func TestCheckoutLifecycleSweepReachesAConfiguredButUnindexedRepo(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	root := f.gitRepo("unindexed-repo")
	gc := f.cm.Global()
	require.NoError(t, gc.AddRepo(config.RepoEntry{Path: root, Name: "unindexed-repo"}))
	require.NoError(t, gc.Save())

	// Seeding records the identity without indexing — the state a boot that
	// skipped an unreachable root leaves behind.
	require.NoError(t, f.lc.Seed(ctx))
	tracked := f.checkoutOf("unindexed-repo")
	require.Nil(t, f.mi.GetMetadata("unindexed-repo"), "nothing of it is in the corpus")

	require.NoError(t, os.RemoveAll(root))

	graced, err := f.lc.Sweep(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, graced.Families, "the configured family is reconciled")
	assert.Equal(t, 0, graced.Removed)
	assert.False(t, graced.Reports[0].InventoryUsable, "git could not be read")

	held := f.checkoutOf("unindexed-repo")
	assert.Equal(t, tracked.CheckoutID, held.CheckoutID, "the identity survives")
	evidence, _, err := f.catalog.GetCheckoutPathEvidence(ctx, held.CheckoutID)
	require.NoError(t, err)
	if evidence.CommonDirVolumeToken != "" {
		assert.Equal(t, store_sqlite.CheckoutStateRemovalGrace, held.State, "mounted-volume common-dir deletion enters removal grace")
		assert.NotZero(t, held.RemovalDetectedAt)
	} else {
		assert.Equal(t, store_sqlite.CheckoutStateReady, held.State, "unknown inventory freezes state without mounted-volume deletion proof")
		assert.Zero(t, held.RemovalDetectedAt)
	}
}

// TestCheckoutLifecycleSeedIsIdempotent runs the startup path twice and
// asserts the second pass mints nothing the first already minted.
//
// Seeding is a migration followed by the boot reconciliation. The migration
// half must leave an existing identity exactly as it found it — a re-keyed
// checkout or a second intent per restart is the bug this guards — while the
// reconciliation half is an observation and moves the clocks and the path
// sample it takes, exactly as the janitor's pass does an hour later.
func TestCheckoutLifecycleSeedIsIdempotent(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	root := f.gitRepo("seed-repo")
	gc := f.cm.Global()
	require.NoError(t, gc.AddRepo(config.RepoEntry{Path: root, Name: "seed-repo"}))
	require.NoError(t, gc.Save())

	require.NoError(t, f.lc.Seed(ctx))
	first := f.checkoutOf("seed-repo")
	firstEvidence, present, err := f.catalog.GetCheckoutPathEvidence(ctx, first.CheckoutID)
	require.NoError(t, err)
	require.True(t, present)
	assert.Nil(t, f.mi.GetMetadata("seed-repo"), "seeding records identity, it does not index")

	f.clock.advance(time.Hour)
	require.NoError(t, f.lc.Seed(ctx))
	second := f.checkoutOf("seed-repo")
	secondEvidence, _, err := f.catalog.GetCheckoutPathEvidence(ctx, second.CheckoutID)
	require.NoError(t, err)

	assert.Equal(t, first.CheckoutID, second.CheckoutID, "the identity is reused, not minted again")
	assert.Equal(t, first.Incarnation, second.Incarnation, "the row is not re-keyed")
	assert.Equal(t, first.AdminName, second.AdminName)
	assert.Equal(t, first.RootPath, second.RootPath)
	assert.Equal(t, first.State, second.State)
	assert.Equal(t, first.DesiredMode, second.DesiredMode)
	assert.Equal(t, first.EffectiveMode, second.EffectiveMode)
	assert.Zero(t, second.UnavailableSince, "a reachable root starts no availability clock")
	assert.Zero(t, second.RemovalDetectedAt, "a reachable root starts no removal clock")

	assert.Equal(t, firstEvidence.CheckoutID, secondEvidence.CheckoutID)
	assert.Equal(t, firstEvidence.RootPathIdentity, secondEvidence.RootPathIdentity,
		"the sample still describes the same root")

	intents, err := f.catalog.ListTrackingIntents(ctx, first.CheckoutID)
	require.NoError(t, err)
	assert.Len(t, intents, 1, "the intent is upserted on its source key, not duplicated")
}

// TestCheckoutLifecycleSeedReusesDedicatedGraphOwnedUnderPreviousPrefix covers
// a restart whose config still names the same checkout but derives a different
// repo prefix. The durable owner binding wins over the newly derived graph ID.
func TestCheckoutLifecycleSeedReusesDedicatedGraphOwnedUnderPreviousPrefix(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	root := f.gitRepo("seed-owner-replay")
	gc := f.cm.Global()
	require.NoError(t, gc.AddRepo(config.RepoEntry{Path: root, Name: "seed-original"}))
	require.NoError(t, gc.Save())
	require.NoError(t, f.lc.Seed(ctx))

	beforeCheckout := f.checkoutOf("seed-original")
	beforeGraph := f.familyOf("seed-original")

	require.NoError(t, gc.RemoveRepo(root))
	require.NoError(t, gc.AddRepo(config.RepoEntry{Path: root, Name: "seed-renamed"}))
	require.NoError(t, gc.Save())
	f.restart()
	require.NoError(t, f.lc.Seed(ctx))

	reused, found, err := f.catalog.GetDedicatedGraphByOwner(ctx, beforeCheckout.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, beforeGraph.GraphID, reused.GraphID)
	assert.Equal(t, beforeGraph.RepoPrefix, reused.RepoPrefix)
	assert.Equal(t, beforeGraph.FamilyID, reused.FamilyID)

	_, found, err = f.catalog.GetDedicatedGraph(ctx, GraphIDFor("seed-renamed"))
	require.NoError(t, err)
	assert.False(t, found, "restart must not mint a graph for the newly derived prefix")
	graphs, err := f.catalog.ListDedicatedGraphs(ctx, beforeGraph.FamilyID)
	require.NoError(t, err)
	assert.Len(t, graphs, 1, "the stable checkout owner keeps exactly one dedicated graph")

	afterCheckout := f.checkoutOf("seed-original")
	assert.Equal(t, beforeCheckout.CheckoutID, afterCheckout.CheckoutID)
	assert.Equal(t, beforeCheckout.Incarnation, afterCheckout.Incarnation)
}

func TestCheckoutLifecycleBindDedicatedGraphRejectsOwnerFamilyMismatch(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	root := f.gitRepo("seed-owner-family-guard")
	gc := f.cm.Global()
	require.NoError(t, gc.AddRepo(config.RepoEntry{Path: root, Name: "family-owner"}))
	require.NoError(t, gc.Save())
	require.NoError(t, f.lc.Seed(ctx))

	checkout := f.checkoutOf("family-owner")
	owned := f.familyOf("family-owner")
	graphID, err := f.lc.bindDedicatedGraph(ctx, "different-family", checkout.CheckoutID, "different-prefix")
	require.ErrorIs(t, err, store_sqlite.ErrCatalogStaleGuard)
	assert.Empty(t, graphID)

	standing, found, lookupErr := f.catalog.GetDedicatedGraphByOwner(ctx, checkout.CheckoutID)
	require.NoError(t, lookupErr)
	require.True(t, found)
	assert.Equal(t, owned.GraphID, standing.GraphID)
	_, found, lookupErr = f.catalog.GetDedicatedGraph(ctx, GraphIDFor("different-prefix"))
	require.NoError(t, lookupErr)
	assert.False(t, found, "a family mismatch must not insert a second graph")
	graphs, lookupErr := f.catalog.ListDedicatedGraphs(ctx, owned.FamilyID)
	require.NoError(t, lookupErr)
	assert.Len(t, graphs, 1)
}

// A deleted intended root keeps its identity/config across grace and restart.
// An unavailable volume cannot be proved deleted and stays Unknown instead.
func TestCheckoutLifecycleDeletedPrimaryRemainsTrackedAfterGrace(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()
	root := f.gitRepo("offline-repo")
	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: root, Name: "offline-repo"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)
	evidence, _, err := f.catalog.GetCheckoutPathEvidence(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	proven := evidence.CommonDirVolumeToken != ""
	require.NoError(t, os.RemoveAll(root))
	graced, err := f.lc.Sweep(ctx)
	require.NoError(t, err)
	require.Zero(t, graced.Removed)
	require.Len(t, graced.Reports, 1)
	require.False(t, graced.Reports[0].InventoryUsable)
	pin := f.lc.ViewLeases().AcquireBaseCorpus("offline-repo")
	defer pin.Release()
	require.True(t, pin.OwnerPinned())
	f.clock.advance(lifecycleGrace.AvailabilityGrace + time.Second)
	expired, err := f.lc.Sweep(ctx)
	require.NoError(t, err)
	require.Zero(t, expired.Removed)
	row, found, err := f.catalog.GetCheckout(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	if proven {
		require.Equal(t, store_sqlite.CheckoutStateUnavailable, row.State)
		require.False(t, f.watcher.isAttached("offline-repo"))
	} else {
		require.Zero(t, row.UnavailableSince)
		require.Zero(t, row.RemovalDetectedAt)
	}
	require.NotNil(t, f.mi.GetMetadata("offline-repo"))
	require.False(t, f.lc.RepositoryAdmissionClosed("offline-repo"), "an automatic pass closed intended repository admission")
	require.Contains(t, f.configPaths(), root)
	pin.Release()
	f.restart()
	require.NoError(t, f.lc.Seed(ctx))
	_, found, err = f.catalog.GetCheckout(ctx, tracked.CheckoutID)
	require.NoError(t, err)
	require.True(t, found, "restart lost intended checkout identity")
	require.Contains(t, f.configPaths(), root)
}

func TestCheckoutLifecycleImplicitRegistrationWritesNoIntent(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	root := f.gitRepo("implicit-repo")
	_, err := f.mi.TrackRepoCtx(ctx, config.RepoEntry{Path: root, Name: "implicit-repo"})
	require.NoError(t, err)
	require.NoError(t, f.lc.RecordImplicit(ctx, root))

	checkout := f.checkoutOf("implicit-repo")
	intents, err := f.catalog.ListTrackingIntents(ctx, checkout.CheckoutID)
	require.NoError(t, err)
	assert.Empty(t, intents, "an implicit observation is not an intent")
	assert.True(t, f.watcher.isAttached("implicit-repo"), "it is still watched")
	assert.NotContains(t, f.configPaths(), root,
		"persisting it would make the next boot seed a manual_config intent for it")

	// With no intent to revoke, forgetting it is unobstructed. The build the
	// registration started can still hold the corpus when Untrack returns, so
	// the purge may be the cleanup runtime's to finish.
	result, err := f.lc.Untrack(ctx, root)
	require.NoError(t, err)
	assert.Empty(t, result.Revoked)
	require.Eventually(t, func() bool { return f.mi.GetMetadata("implicit-repo") == nil },
		30*time.Second, 10*time.Millisecond, "its corpus is never evicted")
}

// TestCheckoutLifecycleImplicitRegistrationSurvivesRestartWithoutIntent is the
// consequence the previous test's config assertion protects: a restart re-reads
// the tracked-repository list from disk and seeds an intent for every entry it
// finds, so an implicit observation that had been persisted would come back one
// boot later as explicit configuration.
func TestCheckoutLifecycleImplicitRegistrationSurvivesRestartWithoutIntent(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	root := f.gitRepo("implicit-restart")
	_, err := f.mi.TrackRepoCtx(ctx, config.RepoEntry{Path: root, Name: "implicit-restart"})
	require.NoError(t, err)
	require.NoError(t, f.lc.RecordImplicit(ctx, root))
	checkout := f.checkoutOf("implicit-restart")

	f.restart()
	require.NoError(t, f.lc.Seed(ctx))

	intents, err := f.catalog.ListTrackingIntents(ctx, checkout.CheckoutID)
	require.NoError(t, err)
	assert.Empty(t, intents, "a boot does not turn an observation into intent")
}

// TestCheckoutLifecycleRegistrationBringsUpCoordinators pins the timing the
// janitor's tick is far too coarse for.
//
// Tracking a repository whose worktrees already exist has to give those
// worktrees a routed view within the registration, not within the hour the
// default reconcile interval puts between janitor passes. Registering one of
// them explicitly afterwards is the opposite transition: the working copy gets
// a corpus of its own and stops being served through a composed view.
func TestCheckoutLifecycleRegistrationLeavesAutomaticWorktreesDormant(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	main := f.gitRepo("register-main")
	worktree := f.worktreeOf(main, "register-wt")

	tracked, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "register-main"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, tracked.CatalogErr)

	checkouts, err := f.catalog.ListCheckouts(ctx, tracked.FamilyID)
	require.NoError(t, err)
	var automatic *store_sqlite.Checkout
	for i := range checkouts {
		if checkouts[i].CheckoutID != tracked.CheckoutID {
			automatic = &checkouts[i]
		}
	}
	require.NotNil(t, automatic, "the worktree that already existed got no identity")
	assert.Equal(t, store_sqlite.CheckoutModeAutomatic, automatic.EffectiveMode)
	assert.False(t, f.lc.SignalCheckout(automatic.CheckoutID, "test"),
		"an automatic worktree seen at registration is dormant until it is selected")

	// Selecting it wakes its coordinator.
	f.activateAndWait(automatic.CheckoutID)
	assert.True(t, f.lc.SignalCheckout(automatic.CheckoutID, "test"),
		"selecting the worktree wakes a coordinator")

	retracked, err := f.lc.Register(ctx, config.RepoEntry{Path: worktree, Name: "register-wt"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, retracked.CatalogErr)
	assert.Equal(t, automatic.CheckoutID, retracked.CheckoutID,
		"an explicit track adopts the observed identity rather than minting a second one")
	assert.Equal(t, store_sqlite.CheckoutModeDedicated, f.checkoutOf(retracked.Prefix).EffectiveMode,
		"tracking a worktree explicitly gives it a corpus of its own")
	assert.False(t, f.lc.SignalCheckout(automatic.CheckoutID, "test"),
		"a dedicated checkout is read from its own corpus, so it keeps no coordinator")
}

// coordinatorReported reads one checkout's coordinator flag off the
// administrative census — the answer 'gortex repos families' renders.
func (f *lifecycleFixture) coordinatorReported(checkoutID string) bool {
	f.t.Helper()
	overview, err := f.lc.FamiliesOverview(context.Background(), "")
	require.NoError(f.t, err)
	for _, family := range overview.Families {
		for _, checkout := range family.Checkouts {
			if checkout.CheckoutID == checkoutID {
				return checkout.CoordinatorLive
			}
		}
	}
	f.t.Fatalf("checkout %s is not in the census", checkoutID)
	return false
}

// TestCoordinatorLivenessFollowsTheLoopNotTheRegistry states what the
// administrative surfaces mean by a live coordinator: this process is running
// the checkout's build loop.
//
// The registry is not that. Every transition builds its replacement, drives a
// whole rebuild with it and registers it only once that rebuild has landed, so
// a census taken across a restart-sized build reads a daemon whose loops are
// running as one running none — the opposite of what the operator asking is
// looking for, and exactly when they are asking.
func TestCoordinatorLivenessFollowsTheLoopNotTheRegistry(t *testing.T) {
	f := newFamilyFixture(t, "liveness")
	defer f.close()
	ctx := context.Background()

	// Route the automatic checkout before the restart.
	f.runCoordinator(f.automatic.CheckoutID)

	// The daemon's restart path: a fresh stack over the same store, the tracked
	// set re-registered the way warmup re-tracks it, and the seeding that
	// reconciles every family it touched. A routed worktree stays dormant —
	// its route is a durable overlay — until a selection brings its
	// coordinator back up.
	f.restart()
	_, err := f.mi.TrackRepoCtx(ctx, config.RepoEntry{Path: f.main, Name: f.mainPrefix})
	require.NoError(t, err)
	require.NoError(t, f.lc.Seed(ctx))
	require.False(t, f.coordinatorReported(f.automatic.CheckoutID),
		"the restart's own reconciliation started a coordinator for an unselected worktree")
	require.Zero(t, f.lc.liveCoordinators(""))
	f.activateAndWait(f.automatic.CheckoutID)
	require.True(t, f.coordinatorReported(f.automatic.CheckoutID),
		"the selection brought no coordinator back")
	require.Equal(t, 1, f.lc.liveCoordinators(""))

	// The window every transition opens: the registered coordinator is dropped
	// first, and nothing is running for the checkout until the replacement is
	// built.
	f.lc.dropCoordinator(f.automatic.CheckoutID)
	require.False(t, f.coordinatorReported(f.automatic.CheckoutID),
		"a dropped coordinator is still reported live")
	require.Zero(t, f.lc.liveCoordinators(""))

	checkout, found, err := f.catalog.GetCheckout(ctx, f.automatic.CheckoutID)
	require.NoError(t, err)
	require.True(t, found)
	coordinator, err := f.lc.buildCoordinator(ctx, f.primaryGraph, checkout)
	require.NoError(t, err)
	require.NotNil(t, coordinator)

	assert.True(t, f.coordinatorReported(f.automatic.CheckoutID),
		"a running build loop is reported as no coordinator at all")
	assert.Equal(t, 1, f.lc.liveCoordinators(""),
		"the reconcile verb counts a running build loop as none")
	assert.Equal(t, 1, f.lc.liveCoordinators(f.familyID))
	assert.Zero(t, f.lc.liveCoordinators("another-family"),
		"a family that runs nothing is counted a coordinator")

	require.NoError(t, coordinator.Close())
	assert.False(t, f.coordinatorReported(f.automatic.CheckoutID),
		"a stopped coordinator is reported live")
	assert.Zero(t, f.lc.liveCoordinators(""))
}

// TestCheckoutLifecycleAdminNameIdentity states the identity rule the whole
// lifecycle rests on: a checkout is keyed by (family, administrative name),
// so the main worktree and a linked one of the same repository are two
// identities in one family.
func TestCheckoutLifecycleAdminNameIdentity(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	main := f.gitRepo("ident-main")
	worktree := f.worktreeOf(main, "ident-wt")

	mainTracked, err := f.lc.Register(ctx, config.RepoEntry{Path: main, Name: "ident-main"}, TrackSourceCLI)
	require.NoError(t, err)
	wtTracked, err := f.lc.Register(ctx, config.RepoEntry{Path: worktree, Name: "ident-wt"}, TrackSourceMCP)
	require.NoError(t, err)

	assert.Equal(t, mainTracked.FamilyID, wtTracked.FamilyID, "one repository, one family")
	assert.NotEqual(t, mainTracked.CheckoutID, wtTracked.CheckoutID)
	assert.Equal(t, gitstate.MainAdminName, f.checkoutOf("ident-main").AdminName)
	assert.NotEqual(t, gitstate.MainAdminName, f.checkoutOf("ident-wt").AdminName)

	checkouts, err := f.catalog.ListCheckouts(ctx, mainTracked.FamilyID)
	require.NoError(t, err)
	names := make([]string, 0, len(checkouts))
	for _, checkout := range checkouts {
		names = append(names, checkout.AdminName)
	}
	slices.Sort(names)
	assert.Len(t, names, 2, "two working copies, two identities")
}

func TestCheckoutLifecycleReloadKeepsImplicitLiveRepo(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	root, skipped := f.gitRepo("owner"), f.gitRepo("skipped")
	_, err := f.mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: root, Name: "src"})
	require.NoError(t, err)
	require.NoError(t, f.lc.RecordImplicit(t.Context(), root))
	checkout := f.checkoutOf("src")
	f.cm.Global().ReplaceRepos([]config.RepoEntry{{Path: skipped, Name: "src"}})
	require.NoError(t, f.cm.Global().Save())
	// The CLI fallback removes only the unloaded configured entry, then reloads.
	require.NoError(t, f.cm.Global().RemoveRepo(skipped))
	require.NoError(t, f.cm.Global().Save())
	require.NoError(t, f.cm.Reload())
	out, err := f.lc.ApplyReload(t.Context())
	require.NoError(t, err)
	assert.Zero(t, out.Pending, "config-only removal must not start retiring an implicit live owner")
	assert.Zero(t, out.Removed)
	require.NotNil(t, f.mi.GetMetadata("src"))
	_, pending, err := f.catalog.GetIntentTransition(t.Context(), checkout.CheckoutID)
	require.NoError(t, err)
	assert.False(t, pending)
}

func TestCheckoutLifecycleReloadKeepsNonGitImplicitLiveRepo(t *testing.T) {
	f := newLifecycleFixture(t)
	t.Cleanup(f.close)
	root := filepath.Join(t.TempDir(), "implicit")
	require.NoError(t, os.MkdirAll(root, 0o755))
	writeFile(t, filepath.Join(root, "lib.go"), "package lib\nfunc Kept() {}\n")
	_, err := f.mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: root, Name: "implicit"})
	require.NoError(t, err)
	require.NoError(t, f.lc.RecordImplicit(t.Context(), root))
	before := f.store.GetFileNodes("implicit/lib.go")
	require.NotEmpty(t, before)
	f.cm.Global().ReplaceRepos(nil)
	require.NoError(t, f.cm.Global().Save())
	require.NoError(t, f.cm.Reload())
	out, err := f.lc.ApplyReload(t.Context())
	require.NoError(t, err)
	require.Zero(t, out.Removed, "an implicit non-Git root is still live")
	require.Zero(t, out.Pending)
	require.NotNil(t, f.mi.GetMetadata("implicit"))
	require.Equal(t, before, f.store.GetFileNodes("implicit/lib.go"))
	// Explicit tracking supersedes the observation. A later config removal must
	// still take the normal non-catalog teardown path.
	require.NoError(t, f.cm.Global().AddRepo(config.RepoEntry{Path: root, Name: "implicit"}))
	_, err = f.lc.Register(t.Context(), config.RepoEntry{Path: root, Name: "implicit"}, TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, f.cm.Global().RemoveRepo(root))
	require.NoError(t, f.cm.Global().Save())
	require.NoError(t, f.cm.Reload())
	removed, err := f.lc.ApplyReload(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, removed.Removed)
	require.Nil(t, f.mi.GetMetadata("implicit"))
	require.Empty(t, f.store.GetFileNodes("implicit/lib.go"))
}

// TestSeedReadsConfiguredReposUnderConfigLock covers Seed reading the tracked
// repository list while another goroutine edits it. Seed's Resume can hand a
// committed untrack to the cleanup runtime, whose configuration finalizer
// removes the entry while Seed goes on to read the list; the read has to take
// the same lock the writers hold, or the race detector rejects the pair.
func TestSeedReadsConfiguredReposUnderConfigLock(t *testing.T) {
	f := newLifecycleFixture(t)
	defer f.close()
	ctx := context.Background()

	gc := f.cm.Global()
	churn := filepath.Join(f.dir, "churn-repo")
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = gc.AddRepo(config.RepoEntry{Path: churn, Name: "churn-repo"})
			_, _ = gc.RemoveRepoIfPresent(churn)
		}
	}()

	// Seed's outcome depends on which list snapshot it saw; only the reads
	// themselves are under test here.
	for range 3 {
		_ = f.lc.Seed(ctx)
	}
	close(stop)
	<-done
}
