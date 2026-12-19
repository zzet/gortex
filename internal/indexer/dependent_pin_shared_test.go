package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// committedBaseFixture is the coordinator fixture with the family's primary
// publishing real committed bases.
type committedBaseFixture struct {
	*coordinatorFixture
	publisher *dedicatedBasePublisher
	identity  store_sqlite.DedicatedBaseIdentity
	clock     int64

	// Optional per-fixture factory; each invocation owns a new registry.
	// Other tests retain the fully populated builder through the nil fallback.
	newBuilder func(*store_sqlite.Store) *SparseGenerationBuilder
}

// newCommittedBaseFixture publishes the family's first committed base from the
// primary's current tree and returns the fixture over it.
//
// Everything here is the production protocol. dedicatedBasePublisher is what
// the daemon's runtime drives (dedicated_base_advance.go ensureCurrent), the
// payload is built by BuildClaimedDedicatedBase over a real git tree source,
// and the adoption is the catalog's own transaction — which is also what moves
// the owner checkout's recorded head, so graphBase and the dependents' deltas
// cannot disagree about what the base is.
func newCommittedBaseFixture(t *testing.T) *committedBaseFixture {
	t.Helper()
	f := newUnpublishedCommittedBaseFixture(t)
	f.publishBase(t)
	return f
}

// newUnpublishedCommittedBaseFixture is newCommittedBaseFixture before its
// first publication: the authority is claimed and the publisher is wired, but
// the family's primary graph has published nothing, so every dependent is in
// the LEGACY regime graphBase's second arm serves.
//
// It is the state a family is now in for as long as nothing reads a committed
// base — the publication is deferred until a consumer exists — so the
// transition out of it (the first published base landing under a dependent
// that is already routed over generation 0) is a state the product reaches and
// has to be pinned. See
// TestADependentOnGenerationZeroRecomposesOntoTheFirstPublishedBase.
func newUnpublishedCommittedBaseFixture(t *testing.T) *committedBaseFixture {
	t.Helper()
	f := newCoordinatorFixture(t)
	ctx := context.Background()
	authority, err := f.catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: f.graphID,
		Owner: store_sqlite.DedicatedBaseOwner{
			CheckoutID: f.primaryID, Incarnation: "incarnation-primary",
		},
		Token: "authority-pin",
	})
	if err != nil {
		t.Fatalf("acquire the dedicated base authority: %v", err)
	}
	out := &committedBaseFixture{
		coordinatorFixture: f,
		publisher: &dedicatedBasePublisher{
			runtime:   &dedicatedBaseRuntime{store: f.store},
			authority: authority,
		},
		identity: store_sqlite.DedicatedBaseIdentity{
			ConfigHash: "pin-config", ExtractorVersions: "pin-extractors",
			ResolverVersion: "pin-resolver",
		},
		clock: 1,
	}
	return out
}

func (f *committedBaseFixture) generationBuilder() *SparseGenerationBuilder {
	if f.newBuilder != nil {
		return f.newBuilder(f.store)
	}
	return builderNewBuilder(f.store)
}

// publishBase publishes and adopts one committed base for the primary's
// current HEAD tree, and returns the generation it installed.
func (f *committedBaseFixture) publishBase(t *testing.T) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	f.clock++
	result, err := f.publisher.ensureCurrent(ctx, f.leases, func(ctx context.Context) (dedicatedBaseObservation, error) {
		row, found, err := f.catalog.GetDedicatedGraph(ctx, f.graphID)
		if err != nil || !found {
			return dedicatedBaseObservation{}, fmt.Errorf("read the dedicated graph: found=%v err=%w", found, err)
		}
		identity := f.identity
		identity.TreeOID = builderGit(t, f.primary, "rev-parse", "HEAD^{tree}")
		return dedicatedBaseObservation{
			Identity:                   identity,
			ExpectedActiveGenerationID: row.ActiveGenerationID,
			RootPath:                   f.primary,
			WorkspaceID:                builderRepoPrefix,
			ProjectID:                  builderRepoPrefix,
			ProvenanceCommitOID:        builderGit(t, f.primary, "rev-parse", "HEAD"),
			CreatedAt:                  f.clock,
			Builder:                    *f.generationBuilder(),
		}, nil
	})
	if err != nil {
		t.Fatalf("publish a committed base: %v", err)
	}
	if result.Adoption.GenerationID != result.Claim.GenerationID || result.Claim.GenerationID <= 0 {
		t.Fatalf("the publication did not adopt what it built: %+v", result)
	}
	return result.Adoption.GenerationID
}

// advanceCommittedBase commits one new file on the primary and publishes the
// committed base for the tree that commit produced.
//
// One file, deliberately: it is what makes a splice observable. The dependents
// are on their own branches and never see this path, so a dependent's view
// that carries it is a view composed over a base the dependent's delta was not
// built against.
func (f *committedBaseFixture) advanceCommittedBase(t *testing.T, file, symbol string) (generationID int64, path string) {
	t.Helper()
	contents := "package fixture\n\nfunc " + symbol + "() {\n\tHelper()\n}\n"
	if err := os.WriteFile(filepath.Join(f.primary, file), []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s in the primary: %v", file, err)
	}
	builderGit(t, f.primary, "add", "-A")
	builderGit(t, f.primary, "commit", "-m", "advance the committed base")
	return f.publishBase(t), file
}

// pinDependent adds one more real automatic checkout to the family, commits a
// file of its own on its own branch so its delta is non-empty, and returns an
// inert coordinator over it.
func (f *committedBaseFixture) pinDependent(t *testing.T, adminName string) (*CheckoutCoordinator, string) {
	t.Helper()
	root := filepath.Join(filepath.Dir(f.worktree), adminName)
	builderGit(t, f.primary, "worktree", "add", "-b", adminName, root)
	contents := "package fixture\n\nfunc " + adminName + "Only() {\n\tHelper()\n}\n"
	if err := os.WriteFile(filepath.Join(root, adminName+"_only.go"), []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s's own file: %v", adminName, err)
	}
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "the dependent's own commit")

	now := time.Now().Unix()
	checkout := store_sqlite.Checkout{
		CheckoutID:     "checkout-" + adminName,
		Incarnation:    "incarnation-" + adminName,
		FamilyID:       f.familyID,
		RootPath:       root,
		GitDir:         filepath.Join(f.primary, ".git", "worktrees", adminName),
		AdminName:      adminName,
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeAutomatic,
		EffectiveMode:  store_sqlite.CheckoutModeAutomatic,
		HeadRef:        "refs/heads/" + adminName,
		HeadTree:       builderGit(t, root, "rev-parse", "HEAD^{tree}"),
		LastAccessible: now,
		LastSeen:       now,
	}
	if err := f.catalog.AllocateCheckout(context.Background(), checkout); err != nil {
		t.Fatalf("allocate %s: %v", adminName, err)
	}
	coordinator, err := NewCheckoutCoordinator(CheckoutCoordinatorConfig{
		CheckoutID:     checkout.CheckoutID,
		CheckoutRoot:   root,
		FamilyID:       f.familyID,
		RepoPrefix:     builderRepoPrefix,
		WorkspaceID:    builderRepoPrefix,
		ProjectID:      builderRepoPrefix,
		Store:          f.store,
		Builder:        f.generationBuilder(),
		Leases:         f.leases,
		Config:         config.Default().Index,
		ConfigSections: dedicatedBaseConfigSections(config.Default()),
		Logger:         zap.NewNop(),
		PollInterval:   -1,
	})
	if err != nil {
		t.Fatalf("NewCheckoutCoordinator for %s: %v", adminName, err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	if err := coordinator.Close(); err != nil {
		t.Fatalf("stop the %s coordinator loop: %v", adminName, err)
	}
	return coordinator, root
}

// routeOf reads one checkout's route.
func (f *committedBaseFixture) routeOf(t *testing.T, checkoutID string) store_sqlite.CheckoutRoute {
	t.Helper()
	route, found, err := f.catalog.GetCheckoutRoute(context.Background(), checkoutID)
	if err != nil || !found {
		t.Fatalf("read the route of %s: found=%v err=%v", checkoutID, found, err)
	}
	return route
}

// assertViewIsItsOwnTree is the gate-1 oracle for one dependent: the composed
// checkout view must be indistinguishable from a fresh isolated index of that
// checkout's own working tree.
//
// It is the only assertion that can tell a pin from a splice. A dependent
// serving its delta over the base the family has MOVED ON to would carry the
// primary's new paths — which its own tree does not have — and a dependent
// serving a delta rebuilt against a base it was not built over would be
// missing or doubling whatever the two bases differ by. Node counts cannot see
// either; the differential can.
func assertViewIsItsOwnTree(t *testing.T, f *committedBaseFixture, checkoutID, root string) {
	t.Helper()
	materializer := &graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.leases}
	view, err := materializer.MaterializeCheckout(context.Background(), checkoutID)
	if err != nil {
		t.Fatalf("MaterializeCheckout(%s): %v", checkoutID, err)
	}
	defer view.Close()

	flatStore := builderOpenStore(t, "oracle-"+filepath.Base(root))
	builderIndex(t, flatStore, root)
	builderAssertReadersAgree(t, view.Reader, flatStore.AtGeneration(0))
}

// pinnedDependent is the shared setup for the refusal tests: one committed-base
// family, one dependent worktree with its own commit and its own built stack,
// and then one base advance under it.
//
// It returns the dependent's coordinator and working tree, the generation its
// routed delta was built against (the pin candidate), the family's CURRENT base
// after the advance, and the dependent's route. The two generations are always
// different — the fixture asserts it — so a test that cannot tell them apart is
// failing for the reason it names rather than for a fixture that never moved.
func pinnedDependent(t *testing.T, f *committedBaseFixture) (
	c *CheckoutCoordinator, root string, builtAgainst int64,
	current primaryBase, route store_sqlite.CheckoutRoute,
) {
	t.Helper()
	ctx := context.Background()
	c, root = f.pinDependent(t, "alpha")
	if first := c.reconcile(ctx); first.Err != nil || !first.CommitBuilt {
		t.Fatalf("the first cycle did not build the stack: %+v", first)
	}
	route = f.routeOf(t, c.checkoutID)
	routed, found := f.generation(route.CommitGenerationID)
	if !found {
		t.Fatal("the routed commit generation is not in the catalog")
	}
	if routed.BaseGenerationID <= 0 {
		t.Fatalf("the routed delta names ancestor %d; this is the committed regime",
			routed.BaseGenerationID)
	}
	builtAgainst = routed.BaseGenerationID

	f.advanceCommittedBase(t, "advanced.go", "Advanced")
	current, err := c.primaryBase(ctx)
	if err != nil {
		t.Fatalf("primaryBase after the advance: %v", err)
	}
	if current.generationID == builtAgainst {
		t.Fatalf("the advance left the family on generation %d; there is nothing to pin AGAINST",
			current.generationID)
	}
	return c, root, builtAgainst, current, route
}

// assertPinsTheBaseItWasBuiltAgainst is the control every refusal arm is read
// against. A refusal proves nothing unless the same predicate, on the same
// state with the doctoring undone, takes the pin.
func assertPinsTheBaseItWasBuiltAgainst(
	t *testing.T, c *CheckoutCoordinator, current primaryBase,
	route store_sqlite.CheckoutRoute, builtAgainst int64, when string,
) {
	t.Helper()
	got, pinned := c.pinRoutedBase(context.Background(), current, route)
	if !pinned {
		t.Fatalf("%s: the pin was refused on an unchanged identity", when)
	}
	if got.generationID != builtAgainst {
		t.Fatalf("%s: the pin took generation %d, want the base the delta was built against %d",
			when, got.generationID, builtAgainst)
	}
}

// assertRefusesThePin is the arm itself.
func assertRefusesThePin(
	t *testing.T, c *CheckoutCoordinator, current primaryBase,
	route store_sqlite.CheckoutRoute, because string,
) {
	t.Helper()
	got, pinned := c.pinRoutedBase(context.Background(), current, route)
	if pinned {
		t.Fatalf("%s: the pin was taken anyway, on generation %d", because, got.generationID)
	}
	if got.generationID != current.generationID || got.treeOID != current.treeOID || got.pinned {
		t.Fatalf("%s: the refusal did not return the family's current base unchanged: %+v want %+v",
			because, got, current)
	}
	if reported := c.PinnedBaseGeneration(); reported != 0 {
		t.Fatalf("%s: the coordinator still reports pin %d after refusing", because, reported)
	}
}

// doctoredGenerationColumns are the only columns the refusal tests below
// overwrite. The list is closed so the column name can be interpolated into the
// statement without a second thought about what it could be.
var doctoredGenerationColumns = map[string]struct{}{
	"state":                  {},
	"generation_kind":        {},
	"graph_id":               {},
	"tree_oid":               {},
	"lower_view_fingerprint": {},
}

// doctorGenerationColumn overwrites one column of one view_generations row on
// the fixture's own store file and returns the undo.
//
// It writes the store directly for the reason installCheckoutLayerWriteAudit
// does — instrumenting a test-owned database beats exporting a production-only
// hook — and for a second reason of its own: the states it has to produce are
// states the catalog's own API refuses to put a LIVE base into, because the
// routed delta references it. That refusal is the production guard (and its own
// test); what is under test here is the coordinator's behaviour when it reads a
// base row that is not the one its delta was diffed from, whatever put it
// there — a torn retirement, a graph reset, a restore over a moved store.
func doctorGenerationColumn(
	t *testing.T, storePath string, generationID int64, column, value string,
) func() {
	t.Helper()
	if _, ok := doctoredGenerationColumns[column]; !ok {
		t.Fatalf("doctorGenerationColumn: %q is not one of the columns these tests doctor", column)
	}
	read := fmt.Sprintf("SELECT %s FROM view_generations WHERE generation_id = ?", column)
	write := fmt.Sprintf("UPDATE view_generations SET %s = ? WHERE generation_id = ?", column)
	exec := func(t *testing.T, statement, argument string) {
		t.Helper()
		db, err := sql.Open("sqlite", storePath+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatalf("open the store to doctor %s: %v", column, err)
		}
		defer db.Close()
		if _, err := db.Exec(statement, argument, generationID); err != nil {
			t.Fatalf("doctor %s of generation %d: %v", column, generationID, err)
		}
	}

	db, err := sql.Open("sqlite", storePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open the store to read %s: %v", column, err)
	}
	var previous string
	err = db.QueryRow(read, generationID).Scan(&previous)
	_ = db.Close()
	if err != nil {
		t.Fatalf("read %s of generation %d: %v", column, generationID, err)
	}
	exec(t, write, value)
	return func() { exec(t, write, previous) }
}
