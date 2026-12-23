package indexer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// dedicatedChainFixture seeds one dedicated graph and the base generations
// under it, so a test can describe a chain the way adoption leaves one: a live
// head the graph's active pointer names, the ancestry under it, and whatever
// earlier chains were replaced.
type dedicatedChainFixture struct {
	t       testing.TB
	store   *store_sqlite.Store
	catalog *store_sqlite.Catalog
	request store_sqlite.PayloadGenerationRequest
	seq     int
}

const (
	dedicatedChainFamilyID   = "family-dedicated-chain"
	dedicatedChainCheckoutID = "checkout-dedicated-chain"
	dedicatedChainGraphID    = "graph-dedicated-chain"
	dedicatedChainRepoPrefix = "repo-dedicated-chain"
)

func newDedicatedChainFixture(t *testing.T) *dedicatedChainFixture {
	t.Helper()
	inner := newSparseBuildFlightFixture(t)
	ctx := context.Background()
	catalog := inner.store.Catalog()
	now := time.Now().Unix()
	if err := catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID:          dedicatedChainFamilyID,
		CommonDirIdentity: "common-dedicated-chain",
		State:             "ready",
		CreatedAt:         now,
		LastSeen:          now,
	}); err != nil {
		t.Fatalf("upsert family: %v", err)
	}
	if err := catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
		CheckoutID:    dedicatedChainCheckoutID,
		Incarnation:   "incarnation-dedicated-chain",
		FamilyID:      dedicatedChainFamilyID,
		State:         store_sqlite.CheckoutStateReady,
		DesiredMode:   store_sqlite.CheckoutModeDedicated,
		EffectiveMode: store_sqlite.CheckoutModeDedicated,
		LastSeen:      now,
	}); err != nil {
		t.Fatalf("upsert owner checkout: %v", err)
	}
	f := &dedicatedChainFixture{t: t, store: inner.store, catalog: catalog}
	f.upsertGraph(0)
	f.request = payloadRequestForBuild(inner.request)
	f.request.GraphID = dedicatedChainGraphID
	f.request.CheckoutID = dedicatedChainCheckoutID
	f.request.OwnerKind = checkoutLayerOwnerKind
	f.request.GenerationKind = DedicatedBaseGenerationKind
	return f
}

func (f *dedicatedChainFixture) upsertGraph(active int64) {
	f.t.Helper()
	if err := f.catalog.UpsertDedicatedGraph(context.Background(), store_sqlite.DedicatedGraph{
		GraphID:            dedicatedChainGraphID,
		OwnerCheckoutID:    dedicatedChainCheckoutID,
		RepoPrefix:         dedicatedChainRepoPrefix,
		FamilyID:           dedicatedChainFamilyID,
		IsPrimaryBase:      true,
		ActiveGenerationID: active,
		State:              "ready",
	}); err != nil {
		f.t.Fatalf("upsert dedicated graph (active %d): %v", active, err)
	}
}

// base seeds one dedicated base generation over parent.
func (f *dedicatedChainFixture) base(state store_sqlite.ViewGenerationState, parent int64) int64 {
	f.t.Helper()
	f.seq++
	request := f.request
	request.LayerID = fmt.Sprintf("dedicated-base-%02d", f.seq)
	request.BaseGenerationID = parent
	return seedLifecycleListingGeneration(f.t, f.store, request, state)
}

// dependentLayer seeds a checkout's commit layer over a base, which is the
// reference that keeps a replaced base alive until the dependent recomposes.
func (f *dedicatedChainFixture) dependentLayer(checkoutID string, parent int64) int64 {
	f.t.Helper()
	if err := f.catalog.UpsertCheckout(context.Background(), store_sqlite.Checkout{
		CheckoutID:    checkoutID,
		Incarnation:   "incarnation-" + checkoutID,
		FamilyID:      dedicatedChainFamilyID,
		State:         store_sqlite.CheckoutStateReady,
		DesiredMode:   store_sqlite.CheckoutModeAutomatic,
		EffectiveMode: store_sqlite.CheckoutModeAutomatic,
		LastSeen:      time.Now().Unix(),
	}); err != nil {
		f.t.Fatalf("upsert dependent checkout %s: %v", checkoutID, err)
	}
	f.seq++
	request := f.request
	request.GenerationKind = CommitLayerGenerationKind
	request.CheckoutID = checkoutID
	request.LayerID = fmt.Sprintf("dependent-layer-%02d", f.seq)
	request.BaseGenerationID = parent
	return seedLifecycleListingGeneration(f.t, f.store, request, store_sqlite.ViewGenerationReady)
}

// activate points the graph at its live head, the way adoption does.
func (f *dedicatedChainFixture) activate(generationID int64) {
	f.t.Helper()
	f.upsertGraph(generationID)
}

// lifecycle builds the sweep with an explicit retention window. A negative
// window retains no replaced chain at all, which is what makes a one-sweep
// assertion about collection possible.
func (f *dedicatedChainFixture) lifecycle(window int) *CheckoutLifecycle {
	f.t.Helper()
	lifecycle := newGenerationRetirementLifecycle(f.store, time.Now())
	lifecycle.supersededChainRetention = window
	return lifecycle
}
