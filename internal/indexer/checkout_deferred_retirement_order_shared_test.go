package indexer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// seedRetirementPayload leaves one failed generation carrying nodes rows and
// the payload size its publication would have recorded.
func seedRetirementPayload(t testing.TB, store *store_sqlite.Store, template store_sqlite.PayloadGenerationRequest, layer string, nodes int, bytes int64) int64 {
	t.Helper()
	ctx := context.Background()
	request := template
	request.LayerID, request.ConfigHash = layer, layer
	request.CreatedAt = time.Now().Add(-time.Hour).Unix()
	id, handle, err := store.BeginPayloadGeneration(ctx, request)
	require.NoError(t, err)
	batch := make([]*graph.Node, 0, nodes)
	for i := 0; i < nodes; i++ {
		file := fmt.Sprintf("%s/%s.go", builderRepoPrefix, layer)
		batch = append(batch, &graph.Node{ID: fmt.Sprintf("%s::F%d", file, i), Kind: graph.KindFunction,
			Name: fmt.Sprintf("F%d", i), FilePath: file, RepoPrefix: builderRepoPrefix})
	}
	require.NoError(t, handle.AddBatchChecked(batch, nil))
	require.NoError(t, store.Catalog().UpdateViewGenerationRollup(ctx, id, 1, 1, bytes))
	require.NoError(t, store.Catalog().SetViewGenerationState(ctx, id, store_sqlite.ViewGenerationFailed, store_sqlite.ViewGenerationBuilding))
	return id
}
