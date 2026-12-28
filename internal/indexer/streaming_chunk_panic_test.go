//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type panicAddBatchStore struct {
	*store_sqlite.Store
	window string
}

func (s *panicAddBatchStore) AddBatch([]*graph.Node, []*graph.Edge) {
	s.window = s.BulkLoadWindow()
	panic("injected write panic")
}

// A panic while a streaming chunk drains closes the chunk's bulk window, so the
// store is durable again and its log is checkpointed.
func TestStreamingChunkPanicClosesTheBulkWindow(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "1")
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() {}\n")
	store := &panicAddBatchStore{Store: builderOpenStore(t, "streaming-chunk-panic")}
	idx := newTestIndexer(store)
	require.PanicsWithValue(t, "injected write panic", func() { _, _ = idx.Index(repo) })
	require.Equal(t, "cold", store.window, "the panic must hit an open window")
	require.Equal(t, "none", store.BulkLoadWindow())
	require.NoError(t, store.CheckpointWAL())
}
