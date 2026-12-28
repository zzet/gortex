package indexer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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

// onlyFamilyOverview reads one family's overview entry.
func (f *lifecycleFixture) onlyFamilyOverview(familyID string) FamilyOverview {
	f.t.Helper()
	overview, err := f.lc.FamiliesOverview(context.Background(), familyID)
	require.NoError(f.t, err)
	require.Len(f.t, overview.Families, 1)
	return overview.Families[0]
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
	f.assertIndexedRegistration(prefix, root, source)
	assert.True(f.t, f.watcher.isAttached(prefix), "the watcher follows a tracked repo")
}

// The indexer and catalog publication do not own daemon watcher attachment.
func (f *lifecycleFixture) assertIndexedRegistration(prefix, root string, source store_sqlite.IntentSourceKind) {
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

	assert.Contains(f.t, f.configPaths(), root, "the tracked set is persisted")
	assert.NotNil(f.t, f.mi.GetMetadata(prefix), "the repo is in the corpus")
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
