package indexer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/search"
)

const coordinatorAdminName = "worktree"

type coordinatorFixture struct {
	t testing.TB

	store   *store_sqlite.Store
	catalog *store_sqlite.Catalog
	leases  *graphview.LeaseManager
	// storePath is the file the fixture's store is open on, so a test can
	// instrument the database itself — see checkout_layer_reuse_test.go, which
	// counts the writes a reuse makes.
	storePath string
	// reopened marks the setup store closed by bubble.
	reopened bool

	// primary is the checkout whose working tree the corpus was indexed from.
	primary string
	// worktree is the automatic checkout the coordinator serves.
	worktree string

	familyID   string
	graphID    string
	primaryID  string
	checkoutID string
	// treeA is the committed tree both checkouts start at, and the tree the
	// corpus holds.
	treeA string
}

// newCoordinatorFixture builds the family, indexes the primary and writes the
// catalog identity a coordinator needs to exist.
func newCoordinatorFixture(t testing.TB) *coordinatorFixture {
	t.Helper()
	return newCoordinatorFixtureWithTree(t, builderTreeA())
}

// newCoordinatorFixtureWithTree is newCoordinatorFixture over a committed tree
// of the caller's choosing (tree A by default).
func newCoordinatorFixtureWithTree(t testing.TB, tree map[string]string) *coordinatorFixture {
	t.Helper()
	return newCoordinatorFixtureIndexedBy(t, tree, builderIndex)
}

// newCoordinatorFixtureIndexedBy is newCoordinatorFixtureWithTree with the
// base corpus indexed by index (a semantic-enabled index, say).
func newCoordinatorFixtureIndexedBy(t testing.TB, tree map[string]string, index func(testing.TB, *store_sqlite.Store, string)) *coordinatorFixture {
	t.Helper()
	return newCoordinatorFixtureWithSetup(t, tree, nil, index)
}

func newCoordinatorFixtureWithSetup(t testing.TB, tree map[string]string, setup func(testing.TB, string), index func(testing.TB, *store_sqlite.Store, string)) *coordinatorFixture {
	t.Helper()
	builderIsolateGit(t)

	family := builderTempDir(t, "family")
	primary := filepath.Join(family, "primary")
	if err := os.MkdirAll(primary, 0o755); err != nil {
		t.Fatalf("mkdir primary: %v", err)
	}
	builderGit(t, primary, "init", "--initial-branch=main")
	builderWriteTree(t, primary, tree)
	if setup != nil {
		setup(t, primary)
	}
	builderGit(t, primary, "add", "-A")
	builderGit(t, primary, "commit", "-m", "A")
	treeA := builderGit(t, primary, "rev-parse", "HEAD^{tree}")

	// The worktree is a real linked one: it shares the object store, which is
	// what lets a commit layer read a tree that was never checked out here.
	worktree := filepath.Join(family, coordinatorAdminName)
	builderGit(t, primary, "worktree", "add", "-b", "feature", worktree)

	storePath := filepath.Join(t.TempDir(), "base.sqlite")
	store := builderOpenStoreAt(t, storePath)
	index(t, store, primary)

	f := &coordinatorFixture{
		t:          t,
		store:      store,
		storePath:  storePath,
		catalog:    store.Catalog(),
		leases:     graphview.NewLeaseManager(),
		primary:    primary,
		worktree:   worktree,
		familyID:   "family-coordinator",
		graphID:    GraphIDFor(builderRepoPrefix),
		primaryID:  "checkout-primary",
		checkoutID: "checkout-worktree",
		treeA:      treeA,
	}
	t.Cleanup(func() {
		if !f.reopened {
			_ = store.Close()
		}
	})
	f.writeCatalogIdentity()
	f.registerRosterOwner(t)
	return f
}

// bubble runs body under testing/synctest over the same database file,
// reopened inside the bubble (see reopenStoreInBubble). Anything built over
// the setup store before the call must be closed first.
func (f *coordinatorFixture) bubble(t *testing.T, body func(t *testing.T)) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatalf("close the setup store: %v", err)
	}
	f.reopened = true
	synctest.Test(t, func(t *testing.T) {
		store := reopenStoreInBubble(t, f.storePath)
		f.store, f.catalog = store, store.Catalog()
		body(t)
	})
	// The bubble closed its store. Give the rest of the test a fresh handle.
	store := builderOpenStoreAt(t, f.storePath)
	t.Cleanup(func() { _ = store.Close() })
	f.store, f.catalog = store, store.Catalog()
}

// registerRosterOwner puts the fixture's primary repository in the lease
// manager's registered roster.
//
// Production has no other shape: buildCoordinator takes a repository read lease
// on the primary graph before it constructs anything, so a coordinator only
// ever exists for a repository the lease manager already holds. The roster is
// what the generation identity's dependency cohort is enumerated from, so a
// fixture without it would run every coordinator under a cohort that cannot be
// described — see TestRefusedCheckoutCohortIsNotReusable, which drives that
// case deliberately.
func (f *coordinatorFixture) registerRosterOwner(t testing.TB) {
	t.Helper()
	err := f.leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID:     f.graphID,
		CheckoutID:  f.primaryID,
		Incarnation: "incarnation-primary",
		RepoPrefix:  builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("register the primary repository owner: %v", err)
	}
}

// writeCatalogIdentity records what the reconciler would have recorded: the
// family, the two checkouts, and the primary's dedicated graph binding.
func (f *coordinatorFixture) writeCatalogIdentity() {
	f.t.Helper()
	ctx := context.Background()
	now := time.Now().Unix()

	err := f.catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID:          f.familyID,
		CommonDirIdentity: filepath.Join(f.primary, ".git"),
		State:             reconcile.FamilyStateReady,
		CreatedAt:         now,
		LastSeen:          now,
	})
	if err != nil {
		f.t.Fatalf("upsert family: %v", err)
	}

	primary := store_sqlite.Checkout{
		CheckoutID:     f.primaryID,
		Incarnation:    "incarnation-primary",
		FamilyID:       f.familyID,
		RootPath:       f.primary,
		GitDir:         filepath.Join(f.primary, ".git"),
		AdminName:      "@main",
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeDedicated,
		EffectiveMode:  store_sqlite.CheckoutModeDedicated,
		HeadRef:        "refs/heads/main",
		HeadTree:       f.treeA,
		LastAccessible: now,
		LastSeen:       now,
	}
	if err := f.catalog.AllocateCheckout(ctx, primary); err != nil {
		f.t.Fatalf("allocate the primary checkout: %v", err)
	}

	automatic := primary
	automatic.CheckoutID = f.checkoutID
	automatic.Incarnation = "incarnation-worktree"
	automatic.RootPath = f.worktree
	automatic.GitDir = filepath.Join(f.primary, ".git", "worktrees", coordinatorAdminName)
	automatic.AdminName = coordinatorAdminName
	automatic.DesiredMode = store_sqlite.CheckoutModeAutomatic
	automatic.EffectiveMode = store_sqlite.CheckoutModeAutomatic
	automatic.HeadRef = "refs/heads/feature"
	if err := f.catalog.AllocateCheckout(ctx, automatic); err != nil {
		f.t.Fatalf("allocate the automatic checkout: %v", err)
	}

	err = f.catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID:         f.graphID,
		OwnerCheckoutID: f.primaryID,
		RepoPrefix:      builderRepoPrefix,
		FamilyID:        f.familyID,
		IsPrimaryBase:   true,
		State:           reconcile.GraphStateReady,
	})
	if err != nil {
		f.t.Fatalf("bind the primary dedicated graph: %v", err)
	}
}

// coordinator builds one over the fixture, with the self-signal off: the tests
// decide when a cycle runs, either by signalling inside a synctest bubble or by
// calling the cycle directly.
func (f *coordinatorFixture) coordinator(t testing.TB, cfg CheckoutCoordinatorConfig) *CheckoutCoordinator {
	return f.coordinatorWithLogger(t, cfg, zap.NewNop())
}

// coordinatorWithLogger injects a scoped fixture logger before construction;
// the ordinary helper retains its default Nop logger for every other test.
func (f *coordinatorFixture) coordinatorWithLogger(t testing.TB, cfg CheckoutCoordinatorConfig, logger *zap.Logger) *CheckoutCoordinator {
	t.Helper()
	cfg.CheckoutID = f.checkoutID
	cfg.CheckoutRoot = f.worktree
	cfg.FamilyID = f.familyID
	cfg.RepoPrefix = builderRepoPrefix
	cfg.WorkspaceID = builderRepoPrefix
	cfg.ProjectID = builderRepoPrefix
	cfg.Store = f.store
	if cfg.Builder == nil {
		cfg.Builder = builderNewBuilder(f.store)
	}
	cfg.Leases = f.leases
	cfg.Config = config.Default().Index
	if cfg.ConfigSections == nil {
		// What buildCoordinator supplies in production. Without it the
		// generation identity's dependency cohort is refused for want of the
		// configuration domains outside config.IndexConfig, and a refused
		// cohort is deliberately not reusable across coordinators.
		cfg.ConfigSections = dedicatedBaseConfigSections(config.Default())
	}
	cfg.Logger = logger
	if cfg.PollInterval == 0 {
		cfg.PollInterval = -1
	}
	coordinator, err := NewCheckoutCoordinator(cfg)
	if err != nil {
		t.Fatalf("NewCheckoutCoordinator: %v", err)
	}
	// The cleanup is registered on the test that created the coordinator, not
	// on the fixture's: inside a synctest bubble the loop's channels may only
	// be touched from within the bubble, and the bubble's own T is the only
	// one whose cleanup runs there.
	t.Cleanup(func() { _ = coordinator.Close() })
	return coordinator
}

// inertCoordinator returns a coordinator whose loop has already been stopped,
// so the only cycles that run are the ones the test calls.
//
// Everything else about it is a running coordinator: the reuse cache, the
// retirement backlog and the self-signal a rescheduled cycle raises all live on
// the struct rather than in the loop. Stopping the loop is what lets a test
// assert on that self-signal — a running loop would consume it and arm a window
// of its own, which is a second cycle the test did not ask for.
func (f *coordinatorFixture) inertCoordinator(t testing.TB, cfg CheckoutCoordinatorConfig) *CheckoutCoordinator {
	t.Helper()
	coordinator := f.coordinator(t, cfg)
	if err := coordinator.Close(); err != nil {
		t.Fatalf("stop the coordinator loop: %v", err)
	}
	return coordinator
}

// commitTreeB commits the fixture's second tree in the worktree, leaving the
// primary — and therefore the corpus — where it was.
func (f *coordinatorFixture) commitTreeB() string {
	f.t.Helper()
	builderWriteTree(f.t, f.worktree, builderTreeB())
	builderGit(f.t, f.worktree, "add", "-A")
	builderGit(f.t, f.worktree, "commit", "-m", "B")
	return builderGit(f.t, f.worktree, "rev-parse", "HEAD^{tree}")
}

// siblingCheckout allocates a second automatic identity in the family and
// returns its checkout id. It has no coordinator and no working copy: what the
// tests need from it is a second row that can hold a route.
func (f *coordinatorFixture) siblingCheckout(adminName string) string {
	f.t.Helper()
	checkout := store_sqlite.Checkout{
		CheckoutID:     "checkout-" + adminName,
		Incarnation:    "incarnation-" + adminName,
		FamilyID:       f.familyID,
		RootPath:       filepath.Join(filepath.Dir(f.worktree), adminName),
		GitDir:         filepath.Join(f.primary, ".git", "worktrees", adminName),
		AdminName:      adminName,
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeAutomatic,
		EffectiveMode:  store_sqlite.CheckoutModeAutomatic,
		HeadRef:        "refs/heads/" + adminName,
		HeadTree:       f.treeA,
		LastAccessible: time.Now().Unix(),
		LastSeen:       time.Now().Unix(),
	}
	if err := f.catalog.AllocateCheckout(context.Background(), checkout); err != nil {
		f.t.Fatalf("allocate the sibling checkout: %v", err)
	}
	return checkout.CheckoutID
}

func (f *coordinatorFixture) route() store_sqlite.CheckoutRoute {
	f.t.Helper()
	route, found, err := f.catalog.GetCheckoutRoute(context.Background(), f.checkoutID)
	if err != nil || !found {
		f.t.Fatalf("read route: found=%v err=%v", found, err)
	}
	return route
}

func (f *coordinatorFixture) generation(id int64) (store_sqlite.ViewGeneration, bool) {
	f.t.Helper()
	row, found, err := f.catalog.GetViewGeneration(context.Background(), id)
	if err != nil {
		f.t.Fatalf("read generation %d: %v", id, err)
	}
	return row, found
}

// generations enumerates every generation the catalog holds. Generation ids
// are a dense autoincrement sequence and a retired one leaves a hole, so the
// walk covers a fixed range rather than stopping at the first gap. No test
// here builds anywhere near that many.
func (f *coordinatorFixture) generations() []store_sqlite.ViewGeneration {
	f.t.Helper()
	var out []store_sqlite.ViewGeneration
	for id := int64(1); id <= 64; id++ {
		if row, found := f.generation(id); found {
			out = append(out, row)
		}
	}
	return out
}

// reconcileOnce runs one cycle directly. The loop is not involved: what these
// tests assert about is the decision the cycle makes, and driving it by hand
// keeps every assertion free of a clock.
func coordinatorReconcile(t *testing.T, c *CheckoutCoordinator) CheckoutCycle {
	t.Helper()
	out := c.reconcile(context.Background())
	if out.Err != nil {
		t.Fatalf("reconcile: %v", out.Err)
	}
	return out
}

// retirementBacklog reads, without draining, the generations this coordinator
// owes a retirement for — the set offerRetire files when the catalog refuses a
// retire.
//
// It is the only place a refused offer is observable. A retire the route
// refuses leaves the generation row untouched, so a coordinator that offered a
// layer it had no business offering looks identical in the catalog to one that
// never offered it; the difference is here, and it matters because the backlog
// is exactly what SweepRetirements retries the moment the refusal lifts.
// DrainRetirements would answer the same question but empties the set, which a
// test that wants to assert an absence must not do.
func (c *CheckoutCoordinator) retirementBacklog() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]int64, 0, len(c.backlog))
	for generationID := range c.backlog {
		out = append(out, generationID)
	}
	slices.Sort(out)
	return out
}

// coordinatorComposedReader stacks a checkout's two routed generations exactly
// as the materializer does, without taking a lease.
func coordinatorComposedReader(
	t *testing.T, f *coordinatorFixture, commitGeneration, dirtyGeneration int64,
) graph.Reader {
	t.Helper()
	commit, err := graphview.NewGenerationLayer(f.store.AtGeneration(commitGeneration))
	if err != nil {
		t.Fatalf("open commit generation %d: %v", commitGeneration, err)
	}
	base := graph.NewOverlaidViewWithLayer(f.store.AtGeneration(0), commit)
	if dirtyGeneration == 0 {
		return base
	}
	dirty, err := graphview.NewGenerationLayer(f.store.AtGeneration(dirtyGeneration))
	if err != nil {
		t.Fatalf("open dirty generation %d: %v", dirtyGeneration, err)
	}
	return graph.NewOverlaidViewWithLayer(base, dirty)
}

// lifecycleCoordinator reaches into the registry for one checkout's running
// coordinator, so a test can drive its cycles instead of waiting on its timer.
func lifecycleCoordinator(t *testing.T, l *CheckoutLifecycle, checkoutID string) *CheckoutCoordinator {
	t.Helper()
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	coordinator := l.coordinators[checkoutID]
	if coordinator == nil {
		t.Fatalf("checkout %s has no coordinator", checkoutID)
	}
	return coordinator
}

// newSweepLifecycle builds a lifecycle over an existing store with nothing in
// memory: no coordinator registry, no owed generations, and no family to
// reconcile.
//
// It is what a process that died starts back up as. Whatever a sweep collects
// through it, it had to find in the catalog — the in-memory ledgers every other
// retirement path reads from went with the crash.
func newSweepLifecycle(t *testing.T, store *store_sqlite.Store) *CheckoutLifecycle {
	t.Helper()
	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), nil, zap.NewNop())
	lc, err := NewCheckoutLifecycle(CheckoutLifecycleConfig{
		MultiIndexer: mi,
		Graph:        store,
		Logger:       zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("NewCheckoutLifecycle: %v", err)
	}
	t.Cleanup(func() {
		_ = lc.Close()
		_ = mi.Close(context.Background())
	})
	return lc
}

// movePrimaryHead advances the primary checkout's recorded committed tree,
// which is what a committed-base advance looks like to every dependent in the
// family: graphBase reads the owner checkout's head when the primary graph has
// no published generation, and AdoptDedicatedBaseGeneration writes that same
// column when it has.
func (f *coordinatorFixture) movePrimaryHead(t *testing.T, tree string) {
	t.Helper()
	row, found, err := f.catalog.GetCheckout(context.Background(), f.primaryID)
	if err != nil || !found {
		t.Fatalf("read the primary checkout: found=%v err=%v", found, err)
	}
	err = f.catalog.UpdateCheckoutObservation(context.Background(), store_sqlite.UpdateCheckoutObservationRequest{
		CheckoutID: row.CheckoutID, Incarnation: row.Incarnation, State: row.State,
		RootPath: row.RootPath, GitDir: row.GitDir,
		HeadRef: row.HeadRef, HeadCommit: row.HeadCommit, HeadTree: tree,
		LastAccessible: row.LastAccessible, LastSeen: row.LastSeen + 60,
	})
	if err != nil {
		t.Fatalf("move the primary's committed tree: %v", err)
	}
}
