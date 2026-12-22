package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func repositoryAdmissionFixture(t *testing.T) (*CheckoutLifecycle, store_sqlite.RepositoryCleanupIdentity) {
	t.Helper()
	root := t.TempDir()
	store := builderOpenStoreAt(t, filepath.Join(root, "admissions.sqlite"))
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	catalog := store.Catalog()
	if err := catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{FamilyID: "family", CommonDirIdentity: filepath.Join(root, ".git"), State: "active"}); err != nil {
		t.Fatal(err)
	}
	checkout := store_sqlite.Checkout{CheckoutID: "owner", Incarnation: "incarnation", FamilyID: "family", RootPath: root, GitDir: filepath.Join(root, ".git"), AdminName: "main", State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated}
	if err := catalog.UpsertCheckout(ctx, checkout); err != nil {
		t.Fatal(err)
	}
	if err := catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{GraphID: "graph", OwnerCheckoutID: checkout.CheckoutID, RepoPrefix: "repo", FamilyID: checkout.FamilyID, State: store_sqlite.DedicatedGraphReady}); err != nil {
		t.Fatal(err)
	}
	lifecycle := &CheckoutLifecycle{catalog: catalog, leases: graphview.NewLeaseManager()}
	identity := store_sqlite.RepositoryCleanupIdentity{GraphID: "graph", CheckoutID: checkout.CheckoutID, Incarnation: checkout.Incarnation, RepoPrefix: "repo", FamilyID: checkout.FamilyID, RootPath: root}
	return lifecycle, identity
}

type repositoryAdmissionPublisher struct {
	registered []store_sqlite.DedicatedBaseOwner
	closed     []store_sqlite.DedicatedBaseOwner
	stopped    bool
}

func (p *repositoryAdmissionPublisher) RegisterDedicatedBaseOwner(_ string, owner store_sqlite.DedicatedBaseOwner) error {
	p.registered = append(p.registered, owner)
	return nil
}
func (p *repositoryAdmissionPublisher) CloseDedicatedBaseOwner(_ string, owner store_sqlite.DedicatedBaseOwner) (<-chan struct{}, error) {
	p.closed = append(p.closed, owner)
	return repositoryAlreadyDrained, nil
}
func (p *repositoryAdmissionPublisher) CloseDedicatedBaseAdmission() <-chan struct{} {
	p.stopped = true
	return repositoryAlreadyDrained
}
func (p *repositoryAdmissionPublisher) FinalizeDedicatedBaseOwner(_ string, _ store_sqlite.DedicatedBaseOwner, _ <-chan struct{}) error {
	return nil
}
