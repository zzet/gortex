package indexer

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func inventoryProjectionFor(core graph.Reader, handles ...*store_sqlite.Store) *contractInventoryProjection {
	return newContractInventoryProjection(map[string]graph.Reader{"r": core}, map[string][]*store_sqlite.Store{"r": handles})
}

type inventoryOpaqueReader struct {
	graph.Reader
	hash    string
	failure error
	calls   int
}

func (r *inventoryOpaqueReader) ReadConstantValueProjectionContext(ctx context.Context, ids []string, files []graph.ConstantFileKey) (graph.ConstantValueProjection, error) {
	r.calls++
	value, err := r.Reader.(graph.ConstantValueProjectionReader).ReadConstantValueProjectionContext(ctx, ids, files)
	if err != nil {
		return value, err
	}
	for key, row := range value.Files {
		row.ContentHash = r.hash
		value.Files[key] = row
	}
	return value, r.failure
}
