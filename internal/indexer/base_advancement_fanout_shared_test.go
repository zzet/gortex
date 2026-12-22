package indexer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// fanoutFixture is one family in the catalog plus the lifecycle that serves it.
type fanoutFixture struct {
	t         *testing.T
	store     *store_sqlite.Store
	catalog   *store_sqlite.Catalog
	lifecycle *CheckoutLifecycle
	familyID  string
	graphID   string
	ownerID   string
	authority store_sqlite.DedicatedBaseAuthority
	desire    store_sqlite.DedicatedBaseDesire
}

func newFanoutFixture(t *testing.T) *fanoutFixture {
	t.Helper()
	dir := t.TempDir()
	store := builderOpenStoreAt(t, filepath.Join(dir, "catalog.sqlite"))
	t.Cleanup(func() { _ = store.Close() })

	mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), nil, zap.NewNop())
	// The real constructor: it is what registers the lifecycle's adoption
	// observer, so nothing about this trace is arranged by the test.
	lifecycle, err := NewCheckoutLifecycle(CheckoutLifecycleConfig{
		MultiIndexer: mi,
		Graph:        store,
		Logger:       zap.NewNop(),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = lifecycle.Close()
		_ = mi.Close(context.Background())
	})

	f := &fanoutFixture{
		t: t, store: store, catalog: store.Catalog(), lifecycle: lifecycle,
		familyID: "family-fanout", graphID: "graph-fanout", ownerID: "checkout-owner",
	}
	ctx := context.Background()
	require.NoError(t, f.catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID: f.familyID, CommonDirIdentity: filepath.Join(dir, "git"), State: "family_ready",
	}))
	require.NoError(t, f.catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
		CheckoutID: f.ownerID, Incarnation: "incarnation-owner", FamilyID: f.familyID,
		RootPath: dir, GitDir: filepath.Join(dir, "git"), AdminName: "main",
		State:       store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
		HeadRef: "refs/heads/main", HeadCommit: "commit-before", HeadTree: "tree-before",
	}))
	require.NoError(t, f.catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID: f.graphID, OwnerCheckoutID: f.ownerID, RepoPrefix: "repo-fanout",
		FamilyID: f.familyID, IsPrimaryBase: true, State: store_sqlite.DedicatedGraphReady,
	}))

	f.authority, err = f.catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: f.graphID,
		Owner:   store_sqlite.DedicatedBaseOwner{CheckoutID: f.ownerID, Incarnation: "incarnation-owner"},
		Token:   "authority-1",
	})
	require.NoError(t, err)
	return f
}

// dependent writes one automatic checkout row in the family.
func (f *fanoutFixture) dependent(checkoutID, adminName string) store_sqlite.Checkout {
	f.t.Helper()
	checkout := store_sqlite.Checkout{
		CheckoutID: checkoutID, Incarnation: "incarnation-" + adminName, FamilyID: f.familyID,
		RootPath: "/tmp/" + adminName, GitDir: "/tmp/" + adminName + "/.git", AdminName: adminName,
		State:       store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
		HeadRef: "refs/heads/" + adminName,
	}
	require.NoError(f.t, f.catalog.UpsertCheckout(context.Background(), checkout))
	return checkout
}

// publish runs one whole committed-base publication for a tree: desire, claim,
// a ready payload row, adoption. It is the catalog protocol the publisher runs,
// with the physical build replaced by the state transition it ends in.
func (f *fanoutFixture) publish(t *testing.T, tree, commit string, clock, expectedActive int64) store_sqlite.DedicatedBaseAdoption {
	t.Helper()
	ctx := context.Background()
	desire, err := f.catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority:            f.authority,
		ExpectedDesiredEpoch: f.desire.Epoch,
		Identity: store_sqlite.DedicatedBaseIdentity{
			TreeOID: tree, ConfigHash: "config", ExtractorVersions: "extractors", ResolverVersion: "resolver",
		},
	})
	require.NoError(t, err)
	f.desire = desire

	claim, err := f.catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, AttemptToken: "attempt-" + tree, ProvenanceCommitOID: commit,
		CreatedAt: clock, ExpectedActiveGenerationID: expectedActive,
	})
	require.NoError(t, err)
	require.NoError(t, f.catalog.PublishViewGeneration(ctx, claim.GenerationID, clock))

	adoption, err := f.catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: claim})
	require.NoError(t, err)
	return adoption
}

func (f *fanoutFixture) owner(t *testing.T) store_sqlite.Checkout {
	t.Helper()
	row, found, err := f.catalog.GetCheckout(context.Background(), f.ownerID)
	require.NoError(t, err)
	require.True(t, found)
	return row
}

// fanoutCoordinator is a real coordinator loop over a checkout identity, with
// every cycle settled by the preflight. Nothing it does touches Git or the
// catalog, so a completed cycle can only have come from a signal.
type fanoutCoordinator struct {
	coordinator *CheckoutCoordinator
	cycles      chan struct{}
}

func newFanoutCoordinator(t *testing.T, checkoutID, familyID string) *fanoutCoordinator {
	t.Helper()
	gate := NewViewBuildGate()
	gate.Open()
	lifetime, cancel := context.WithCancel(context.Background())
	out := &fanoutCoordinator{cycles: make(chan struct{}, 8)}
	out.coordinator = &CheckoutCoordinator{
		checkoutID:     checkoutID,
		familyID:       familyID,
		gate:           gate,
		logger:         zap.NewNop(),
		quiet:          time.Millisecond,
		poll:           -1,
		signal:         make(chan struct{}, 1),
		stop:           make(chan struct{}),
		done:           make(chan struct{}),
		lifetime:       lifetime,
		cancelLifetime: cancel,
		backlog:        map[int64]struct{}{},
		cyclePreflight: func(context.Context) (CheckoutCycle, bool) { return CheckoutCycle{}, true },
		cycleDone:      func(CheckoutCycle) { out.cycles <- struct{}{} },
	}
	go out.coordinator.run()
	t.Cleanup(func() { require.NoError(t, out.coordinator.Close()) })
	return out
}

// requireQuiet fails when a cycle arrives inside the settle window.
func (c *fanoutCoordinator) requireQuiet(t *testing.T, what string) {
	t.Helper()
	select {
	case <-c.cycles:
		t.Fatalf("%s was woken by a base advance that is none of its business", what)
	case <-time.After(50 * time.Millisecond):
	}
}

// waitForNote waits until the coordinator has noted n base advances.
func (c *fanoutCoordinator) waitForNote(t *testing.T, what string, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for c.coordinator.PropagationStats().Noted < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s never noted the base advance: %+v", what, c.coordinator.PropagationStats())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
