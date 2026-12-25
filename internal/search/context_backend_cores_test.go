package search_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

func openCoreStore(t *testing.T, name string) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// publishCoreLayer publishes an empty commit generation and returns the
// search backend a view binds for it.
func publishCoreLayer(t *testing.T, store *store_sqlite.Store) search.Backend {
	t.Helper()
	generationID, _, err := store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{
		OwnerKind:      "dedicated_graph",
		GraphID:        "graph-cores",
		LayerID:        "layer-cores",
		CheckoutID:     "wt-cores",
		GenerationKind: "commit",
		TreeOID:        "tree-cores",
		CreatedAt:      1000,
	})
	if err != nil {
		t.Fatalf("BeginPayloadGeneration: %v", err)
	}
	if err := store.PublishPayloadGeneration(context.Background(), generationID, 2000); err != nil {
		t.Fatalf("PublishPayloadGeneration: %v", err)
	}
	return search.NewSymbolSearcherBackend(store.AtGeneration(generationID))
}

// The indexed corpus reaches the engine as the indexer builds it: a swappable
// over a hybrid whose text side is the store's own search. The score merge of
// a composed view rests on this check seeing through both wrappers; if it did
// not, every view would quietly fall back to the rank-position merge.
func TestSymbolSearchCoresSharedSeesThroughTheProductionBase(t *testing.T) {
	store := openCoreStore(t, "base.sqlite")
	base := search.NewSwappable(search.NewHybrid(search.NewSymbolSearcherBackend(store), search.NewVector(8), nil))
	sameStore := publishCoreLayer(t, store)
	otherStore := publishCoreLayer(t, openCoreStore(t, "other.sqlite"))

	if !search.SymbolSearchCoresShared(base, sameStore) {
		t.Fatal("a layer of the same store was not recognised beside the production base")
	}
	if search.SymbolSearchCoresShared(base, otherStore) {
		t.Fatal("a layer of another store was taken as sharing the base's table")
	}
	if search.SymbolSearchCoresShared(base, sameStore, search.NewNull()) {
		t.Fatal("a backend with no store was taken as sharing the table")
	}
}
