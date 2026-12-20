package indexer

import (
	"errors"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func indexCtxRawStorageError(t testing.TB) (*store_sqlite.Store, *store_sqlite.StorageError) {
	t.Helper()
	store := builderOpenStore(t, "index-ctx-raw-storage-error")
	err := store.AddBatchChecked([]*graph.Node{{
		ID:   "invalid-meta",
		Kind: graph.KindFunction,
		Meta: map[string]any{"unsupported": make(chan int)},
	}}, nil)
	if err == nil {
		t.Fatal("unsupported metadata unexpectedly produced no storage error")
	}
	var storageErr *store_sqlite.StorageError
	if !errors.As(err, &storageErr) {
		t.Fatalf("storage error = %T %v, want *StorageError", err, err)
	}
	return store, storageErr
}
