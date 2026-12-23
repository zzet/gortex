package indexer

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func newGenerationRetirementLifecycle(
	store *store_sqlite.Store,
	started time.Time,
) *CheckoutLifecycle {
	return &CheckoutLifecycle{
		catalog:                store.Catalog(),
		store:                  store,
		leases:                 graphview.NewLeaseManager(),
		logger:                 zap.NewNop(),
		now:                    func() time.Time { return started },
		buildingRecoveryCutoff: started.Unix(),
		owed:                   map[int64]struct{}{},
	}
}

func requireGenerationStateWithPayload(
	t testing.TB,
	store *store_sqlite.Store,
	generationID int64,
	want store_sqlite.ViewGenerationState,
) {
	t.Helper()
	row, found, err := store.Catalog().GetViewGeneration(context.Background(), generationID)
	if err != nil {
		t.Fatalf("get generation %d: %v", generationID, err)
	}
	if !found {
		t.Fatalf("generation %d is absent, want state %s", generationID, want)
	}
	if row.State != want {
		t.Fatalf("generation %d state = %s, want %s", generationID, row.State, want)
	}
	if got := contentIdentities(store.AtGeneration(generationID), builderRepoPrefix); len(got) == 0 {
		t.Fatalf("generation %d has no payload before retirement", generationID)
	}
}

func requireGenerationRetired(t testing.TB, store *store_sqlite.Store, generationID int64) {
	t.Helper()
	_, found, err := store.Catalog().GetViewGeneration(context.Background(), generationID)
	if err != nil {
		t.Fatalf("get retired generation %d: %v", generationID, err)
	}
	if found {
		t.Fatalf("generation %d catalog row survived retirement", generationID)
	}
	if got := contentIdentities(store.AtGeneration(generationID), builderRepoPrefix); len(got) != 0 {
		t.Fatalf("generation %d payload survived retirement: %v", generationID, got)
	}
}
