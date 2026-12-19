package indexer

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func seedLifecycleListingGeneration(
	t testing.TB,
	store *store_sqlite.Store,
	request store_sqlite.PayloadGenerationRequest,
	state store_sqlite.ViewGenerationState,
) int64 {
	t.Helper()
	generationID, handle, adopted, err := store.BeginPayloadGenerationWithStatus(context.Background(), request)
	if err != nil {
		t.Fatalf("begin generation %s: %v", request.LayerID, err)
	}
	if adopted {
		t.Fatalf("generation %s unexpectedly adopted generation %d", request.LayerID, generationID)
	}
	if handle != nil {
		_ = handle.Close()
	}
	if state != store_sqlite.ViewGenerationBuilding {
		if err := store.Catalog().SetViewGenerationState(
			context.Background(), generationID, state, store_sqlite.ViewGenerationBuilding,
		); err != nil {
			t.Fatalf("mark generation %s %s: %v", request.LayerID, state, err)
		}
	}
	return generationID
}

func requireCatalogGenerationPresent(t testing.TB, store *store_sqlite.Store, generationID int64) {
	t.Helper()
	if _, found, err := store.Catalog().GetViewGeneration(context.Background(), generationID); err != nil {
		t.Fatalf("get generation %d: %v", generationID, err)
	} else if !found {
		t.Fatalf("generation %d was unexpectedly retired", generationID)
	}
}

func requireOnlyRetirementCandidate(t testing.TB, got []int64, want int64) {
	t.Helper()
	if len(got) != 1 || got[0] != want {
		t.Fatalf("retirement candidates = %v, want only %d", got, want)
	}
}
