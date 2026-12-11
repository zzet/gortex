package store_sqlite

import (
	"context"
	"errors"
	"testing"
)

// failedUnpublishedGeneration begins a generation on its own layer and fails
// it, as an abandoned build does, returning the id and the build's handle.
func failedUnpublishedGeneration(t *testing.T, store *Store, layer string) (int64, *Store) {
	t.Helper()
	ctx := context.Background()
	req := payloadRequest()
	req.LayerID = layer
	generationID, handle, err := store.BeginPayloadGeneration(ctx, req)
	if err != nil {
		t.Fatalf("BeginPayloadGeneration(%s): %v", layer, err)
	}
	if err := store.Catalog().FailViewGeneration(ctx, generationID, "build cancelled", ViewGenerationBuilding); err != nil {
		t.Fatalf("FailViewGeneration(%d): %v", generationID, err)
	}
	return generationID, handle
}

// A failed build that wrote nothing is one catalog row. It is deleted in one
// transaction, its id is never handed out again, and the build's own handle
// can no longer write into it.
func TestFailedEmptyGenerationDeletedInline(t *testing.T) {
	ctx := context.Background()
	store := openPayloadStore(t)
	seedPayloadBase(t, store)
	seedPayloadControlPlane(t, store)

	generationID, handle := failedUnpublishedGeneration(t, store, "layer-empty")
	if _, err := store.DeleteUnpublishedIfEmpty(ctx, generationID, nil); !errors.Is(err, ErrCatalogInvalidValue) {
		t.Fatalf("delete before the seal = %v, want %v", err, ErrCatalogInvalidValue)
	}
	if err := store.SealUnpublished(ctx, generationID); err != nil {
		t.Fatalf("SealUnpublished: %v", err)
	}
	deleted, err := store.DeleteUnpublishedIfEmpty(ctx, generationID, nil)
	if err != nil || !deleted {
		t.Fatalf("DeleteUnpublishedIfEmpty = %v, %v; want deleted", deleted, err)
	}
	if _, found, err := store.Catalog().GetViewGeneration(ctx, generationID); err != nil || found {
		t.Fatalf("generation %d after the inline delete: found=%v err=%v", generationID, found, err)
	}
	// The failed build's own handle shares the seal it was refused on.
	if err := handle.SetProducerState(ProducerCompleteness{
		Producer: "lsp", State: ProducerStateBuilding,
	}); !errors.Is(err, ErrPayloadGenerationSealed) {
		t.Fatalf("write through the failed build's handle = %v, want %v", err, ErrPayloadGenerationSealed)
	}
	if got := countAtGeneration(t, store, "generation_producer_completeness", generationID); got != 0 {
		t.Fatalf("producer rows at the deleted generation = %d, want 0", got)
	}
	next, _ := failedUnpublishedGeneration(t, store, "layer-empty")
	if next <= generationID {
		t.Fatalf("next generation id %d reuses or precedes the deleted %d", next, generationID)
	}
	// A second delete of a gone id is a refusal, not an error.
	if deleted, err := store.DeleteUnpublishedIfEmpty(ctx, generationID, nil); err != nil || deleted {
		t.Fatalf("second delete = %v, %v; want a quiet refusal", deleted, err)
	}
}

// Only a failed generation that holds nothing and that nothing holds goes
// inline. Every other one keeps its row and payload for the retirement sweep,
// whose handshake respects the holder.
func TestReferencedFailedRowNeverDeletedInline(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		hold  func(t *testing.T, store *Store, generationID int64, handle *Store)
		inUse func(generationID int64) func(int64) bool
	}{{
		name: "routed",
		hold: func(t *testing.T, store *Store, generationID int64, _ *Store) {
			if err := store.Catalog().UpsertCheckoutRoute(ctx, CheckoutRoute{
				CheckoutID: payloadCheckoutID, GraphID: payloadGraphID,
				DirtyGenerationID: generationID, State: RoutePending,
			}); err != nil {
				t.Fatalf("route the failed generation: %v", err)
			}
		},
	}, {
		name: "based",
		hold: func(t *testing.T, store *Store, generationID int64, _ *Store) {
			req := payloadRequest()
			req.LayerID = "layer-above"
			req.BaseGenerationID = generationID
			if _, _, err := store.BeginPayloadGeneration(ctx, req); err != nil {
				t.Fatalf("begin a generation over the failed one: %v", err)
			}
		},
	}, {
		name: "leased",
		inUse: func(generationID int64) func(int64) bool {
			return func(candidate int64) bool { return candidate == generationID }
		},
	}, {
		name: "fold-held",
		hold: func(t *testing.T, store *Store, generationID int64, _ *Store) {
			store.chainFold.mu.Lock()
			store.chainFold.members = map[int64]struct{}{generationID: {}}
			store.chainFold.mu.Unlock()
			store.chainFold.active.Store(true)
			t.Cleanup(func() {
				store.chainFold.active.Store(false)
				store.chainFold.mu.Lock()
				store.chainFold.members = nil
				store.chainFold.mu.Unlock()
			})
		},
	}, {
		name: "producer-holding",
		hold: func(t *testing.T, _ *Store, _ int64, handle *Store) {
			if err := handle.SetProducerState(ProducerCompleteness{Producer: "lsp", State: ProducerStateBuilding}); err != nil {
				t.Fatalf("SetProducerState: %v", err)
			}
		},
	}, {
		name: "payload",
		hold: func(t *testing.T, _ *Store, _ int64, handle *Store) {
			writePayloadOverlay(t, handle)
		},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openPayloadStore(t)
			seedPayloadBase(t, store)
			seedPayloadControlPlane(t, store)
			req := payloadRequest()
			generationID, handle, err := store.BeginPayloadGeneration(ctx, req)
			if err != nil {
				t.Fatalf("BeginPayloadGeneration: %v", err)
			}
			if tc.hold != nil {
				tc.hold(t, store, generationID, handle)
			}
			if err := store.Catalog().FailViewGeneration(ctx, generationID, "build cancelled", ViewGenerationBuilding); err != nil {
				t.Fatalf("FailViewGeneration: %v", err)
			}
			var inUse func(int64) bool
			if tc.inUse != nil {
				inUse = tc.inUse(generationID)
			}
			if err := store.SealUnpublished(ctx, generationID); err != nil {
				t.Fatalf("SealUnpublished: %v", err)
			}
			deleted, err := store.DeleteUnpublishedIfEmpty(ctx, generationID, inUse)
			if err != nil || deleted {
				t.Fatalf("DeleteUnpublishedIfEmpty = %v, %v; want a refusal", deleted, err)
			}
			row, found, err := store.Catalog().GetViewGeneration(ctx, generationID)
			if err != nil || !found || row.State != ViewGenerationFailed {
				t.Fatalf("held generation %d: found=%v state=%q err=%v; want it failed", generationID, found, row.State, err)
			}
		})
	}

	// A generation that is not failed is never this path's to delete.
	t.Run("not-failed", func(t *testing.T) {
		store := openPayloadStore(t)
		seedPayloadBase(t, store)
		seedPayloadControlPlane(t, store)
		generationID, _, err := store.BeginPayloadGeneration(ctx, payloadRequest())
		if err != nil {
			t.Fatalf("BeginPayloadGeneration: %v", err)
		}
		if err := store.Catalog().SetViewGenerationState(ctx, generationID, ViewGenerationSuperseded, ViewGenerationBuilding); err != nil {
			t.Fatalf("SetViewGenerationState: %v", err)
		}
		if err := store.SealUnpublished(ctx, generationID); err != nil {
			t.Fatalf("SealUnpublished: %v", err)
		}
		if deleted, err := store.DeleteUnpublishedIfEmpty(ctx, generationID, nil); err != nil || deleted {
			t.Fatalf("delete of a superseded generation = %v, %v; want a refusal", deleted, err)
		}
	})
}
