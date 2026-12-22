package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
)

// startupFamily is one repository family in the shared store.
type startupFamily struct {
	prefix      string
	familyID    string
	graphID     string
	primaryID   string
	checkoutID  string
	incarnation string
	primary     string
	worktree    string
	treeA       string
	commitA     string
}

type startupAdmissionFixture struct {
	t        testing.TB
	path     string
	store    *store_sqlite.Store
	catalog  *store_sqlite.Catalog
	leases   *graphview.LeaseManager
	a, b     startupFamily
	reopened bool
}

func newStartupAdmissionFixture(t testing.TB) *startupAdmissionFixture {
	t.Helper()
	builderIsolateGit(t)
	path := filepath.Join(t.TempDir(), "base.sqlite")
	store := builderOpenStoreAt(t, path)
	leases := graphview.NewLeaseManager()
	f := &startupAdmissionFixture{
		t: t, path: path, store: store, catalog: store.Catalog(), leases: leases,
		a: buildStartupFamily(t, store, leases, "a", builderRepoPrefix),
		b: buildStartupFamily(t, store, leases, "b", "repo-b"),
	}
	t.Cleanup(func() {
		if !f.reopened {
			_ = store.Close()
		}
	})
	return f
}

// bubble runs body under testing/synctest over a store opened inside the
// bubble. The setup store is closed first and the same file is reopened.
//
// A store opened outside the bubble mixes its real-clock pool and background
// goroutines with bubbled callers. A bubble goroutine waiting for a pooled
// connection that an outside goroutine holds is blocked on a bubbled channel,
// so synctest reports a deadlock; closing that pool from the outer cleanup
// then closes a bubbled channel, which is fatal for the whole test binary.
func (f *startupAdmissionFixture) bubble(t *testing.T, body func(t *testing.T)) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatalf("close the setup store: %v", err)
	}
	f.reopened = true
	synctest.Test(t, func(t *testing.T) {
		store := builderOpenStoreAt(t, f.path)
		// Registered before body's cleanups, so it runs after them (LIFO):
		// coordinators close before the store they write to.
		t.Cleanup(func() { _ = store.Close() })
		f.store, f.catalog = store, store.Catalog()
		body(t)
	})
}

// buildStartupFamily builds one real family: a primary committed at tree A, a
// linked worktree at the same tree, the corpus indexed at the family's own
// prefix, and the catalog identity a coordinator needs to exist.
func buildStartupFamily(t testing.TB, store *store_sqlite.Store, leases *graphview.LeaseManager, suffix, prefix string) startupFamily {
	t.Helper()
	family := builderTempDir(t, "family-"+suffix)
	primary := filepath.Join(family, "primary")
	if err := os.MkdirAll(primary, 0o755); err != nil {
		t.Fatalf("mkdir primary: %v", err)
	}
	builderGit(t, primary, "init", "--initial-branch=main")
	builderWriteTree(t, primary, builderTreeA())
	builderGit(t, primary, "add", "-A")
	builderGit(t, primary, "commit", "-m", "A")
	treeA := builderGit(t, primary, "rev-parse", "HEAD^{tree}")
	commitA := builderGit(t, primary, "rev-parse", "HEAD")
	worktree := filepath.Join(family, "worktree")
	builderGit(t, primary, "worktree", "add", "-b", "feature", worktree)

	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix(prefix)
	idx.SetWorkspaceID(prefix)
	idx.SetProjectID(prefix)
	if _, err := idx.Index(primary); err != nil {
		t.Fatalf("index %s: %v", primary, err)
	}
	idx.Close()

	fam := startupFamily{
		prefix: prefix, familyID: "family-" + suffix, graphID: GraphIDFor(prefix),
		primaryID: "checkout-primary-" + suffix, checkoutID: "checkout-worktree-" + suffix,
		incarnation: "incarnation-primary-" + suffix,
		primary:     primary, worktree: worktree, treeA: treeA, commitA: commitA,
	}
	ctx := context.Background()
	now := time.Now().Unix()
	if err := store.Catalog().UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID: fam.familyID, CommonDirIdentity: filepath.Join(primary, ".git"),
		State: reconcile.FamilyStateReady, CreatedAt: now, LastSeen: now,
	}); err != nil {
		t.Fatalf("upsert family %s: %v", suffix, err)
	}
	primaryRow := store_sqlite.Checkout{
		CheckoutID: fam.primaryID, Incarnation: fam.incarnation, FamilyID: fam.familyID,
		RootPath: primary, GitDir: filepath.Join(primary, ".git"), AdminName: "@main",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated,
		EffectiveMode: store_sqlite.CheckoutModeDedicated, HeadRef: "refs/heads/main",
		HeadTree: treeA, HeadCommit: commitA, LastAccessible: now, LastSeen: now,
	}
	if err := store.Catalog().AllocateCheckout(ctx, primaryRow); err != nil {
		t.Fatalf("allocate primary %s: %v", suffix, err)
	}
	worktreeRow := primaryRow
	worktreeRow.CheckoutID = fam.checkoutID
	worktreeRow.Incarnation = "incarnation-worktree-" + suffix
	worktreeRow.RootPath = worktree
	worktreeRow.GitDir = filepath.Join(primary, ".git", "worktrees", "worktree")
	worktreeRow.AdminName = "worktree"
	worktreeRow.DesiredMode = store_sqlite.CheckoutModeAutomatic
	worktreeRow.EffectiveMode = store_sqlite.CheckoutModeAutomatic
	worktreeRow.HeadRef = "refs/heads/feature"
	if err := store.Catalog().AllocateCheckout(ctx, worktreeRow); err != nil {
		t.Fatalf("allocate worktree %s: %v", suffix, err)
	}
	if err := store.Catalog().UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID: fam.graphID, OwnerCheckoutID: fam.primaryID, RepoPrefix: prefix,
		FamilyID: fam.familyID, IsPrimaryBase: true, State: reconcile.GraphStateReady,
	}); err != nil {
		t.Fatalf("bind graph %s: %v", suffix, err)
	}
	if err := leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID: fam.graphID, CheckoutID: fam.primaryID, Incarnation: fam.incarnation, RepoPrefix: prefix,
	}); err != nil {
		t.Fatalf("register owner %s: %v", suffix, err)
	}
	return fam
}

// stageRealBaseClaim runs the committed-base protocol up to a FULL physical
// claimed-base build (authority, desire, claim, build) and returns the claim,
// leaving adoption to the caller. The build runs subprocesses, so a synctest
// bubble stages the claim BEFORE entering and only adopts inside.
func (f *startupAdmissionFixture) stageRealBaseClaim(t testing.TB, fam startupFamily) store_sqlite.DedicatedBaseBuildClaim {
	t.Helper()
	ctx := context.Background()
	authority, err := f.catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: fam.graphID,
		Owner:   store_sqlite.DedicatedBaseOwner{CheckoutID: fam.primaryID, Incarnation: fam.incarnation},
		Token:   "authority-" + fam.prefix,
	})
	if err != nil {
		t.Fatalf("acquire authority %s: %v", fam.prefix, err)
	}
	desire, err := f.catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: authority, ExpectedDesiredEpoch: 0,
		Identity: store_sqlite.DedicatedBaseIdentity{
			TreeOID: fam.treeA, ConfigHash: "config-" + fam.prefix,
			ExtractorVersions: extractorVersionsFingerprint(), ResolverVersion: "resolver-" + fam.prefix,
		},
	})
	if err != nil {
		t.Fatalf("record desire %s: %v", fam.prefix, err)
	}
	claim, err := f.catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, AttemptToken: "attempt-" + fam.prefix, ProvenanceCommitOID: fam.commitA,
		CreatedAt: 1, ExpectedActiveGenerationID: 0,
	})
	if err != nil {
		t.Fatalf("claim base %s: %v", fam.prefix, err)
	}
	builder := builderNewBuilder(f.store)
	if _, _, err := builder.BuildClaimedDedicatedBase(ctx, ClaimedDedicatedBaseRequest{
		Claim: claim, RootPath: fam.primary, WorkspaceID: fam.prefix, ProjectID: fam.prefix,
	}); err != nil {
		t.Fatalf("build base %s: %v", fam.prefix, err)
	}
	return claim
}

// adoptStagedClaim adopts an already-built claimed base, ending in a servable
// positive generation. It is a catalog write with no subprocess, so it is safe
// inside a synctest bubble and fires the synchronous adoption observer.
func (f *startupAdmissionFixture) adoptStagedClaim(t testing.TB, claim store_sqlite.DedicatedBaseBuildClaim) {
	t.Helper()
	if _, err := f.catalog.AdoptDedicatedBaseGeneration(context.Background(), store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err != nil {
		t.Fatalf("adopt base: %v", err)
	}
}

// publishRealBase runs one whole committed-base publication for the family with
// a real payload: authority, desire, claim, a full claimed-base build, adoption.
// It is the catalog protocol the initial publisher runs, ending in a servable
// positive generation the materializer can compose over.
func (f *startupAdmissionFixture) publishRealBase(t testing.TB, fam startupFamily) {
	t.Helper()
	f.adoptStagedClaim(t, f.stageRealBaseClaim(t, fam))
}

// publishBasePointer publishes the family's base pointer through the catalog
// protocol with the physical build replaced by the ready state transition it
// ends in. It is synctest-safe (no subprocess), and leaves a servable positive
// generation — enough to mark the family ready for admission.
func (f *startupAdmissionFixture) publishBasePointer(t testing.TB, fam startupFamily) {
	t.Helper()
	ctx := context.Background()
	authority, err := f.catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: fam.graphID,
		Owner:   store_sqlite.DedicatedBaseOwner{CheckoutID: fam.primaryID, Incarnation: fam.incarnation},
		Token:   "authority-" + fam.prefix,
	})
	if err != nil {
		t.Fatalf("acquire authority %s: %v", fam.prefix, err)
	}
	desire, err := f.catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: authority, ExpectedDesiredEpoch: 0,
		Identity: store_sqlite.DedicatedBaseIdentity{
			TreeOID: fam.treeA, ConfigHash: "config-" + fam.prefix,
			ExtractorVersions: extractorVersionsFingerprint(), ResolverVersion: "resolver-" + fam.prefix,
		},
	})
	if err != nil {
		t.Fatalf("record desire %s: %v", fam.prefix, err)
	}
	claim, err := f.catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, AttemptToken: "attempt-" + fam.prefix, ProvenanceCommitOID: fam.commitA,
		CreatedAt: 1, ExpectedActiveGenerationID: 0,
	})
	if err != nil {
		t.Fatalf("claim base %s: %v", fam.prefix, err)
	}
	if err := f.catalog.PublishViewGeneration(ctx, claim.GenerationID, 1); err != nil {
		t.Fatalf("publish base row %s: %v", fam.prefix, err)
	}
	if _, err := f.catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim}); err != nil {
		t.Fatalf("adopt base %s: %v", fam.prefix, err)
	}
}

// coordinator builds the production loop over a family's worktree, self-signal
// off, on the shared gate.
func (f *startupAdmissionFixture) coordinator(t testing.TB, fam startupFamily, gate *ViewBuildGate) *CheckoutCoordinator {
	t.Helper()
	builder := builderNewBuilder(f.store)
	// The edit-delta pre-warm is a background cache warm on its own 20-minute
	// context, unrelated to admission; defer it so it spawns no worker that
	// outlives the bubble. The test asserts routing, not the warm.
	builder.PrewarmDeferred = func([]int64) bool { return true }
	c, err := NewCheckoutCoordinator(CheckoutCoordinatorConfig{
		CheckoutID: fam.checkoutID, CheckoutRoot: fam.worktree, FamilyID: fam.familyID,
		RepoPrefix: fam.prefix, WorkspaceID: fam.prefix, ProjectID: fam.prefix,
		Store: f.store, Builder: builder, Leases: f.leases,
		Config: config.Default().Index, ConfigSections: dedicatedBaseConfigSections(config.Default()),
		Gate: gate, PollInterval: -1, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("NewCheckoutCoordinator %s: %v", fam.prefix, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (f *startupAdmissionFixture) materializer() *graphview.Materializer {
	return &graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.leases}
}
