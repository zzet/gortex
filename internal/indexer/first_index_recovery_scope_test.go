//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// This adapter deliberately exposes the durable restart ledger but not metadata.
// Unlike a provenance-only in-memory store, it must not evade recovery validation.
type coldLedgerOnlyStore struct {
	graph.Store
	graph.FileMtimeReader
	graph.FileMtimeWriter
}

func TestFirstIndexColdProgressStoreOwnership(t *testing.T) {
	store, _ := newFirstIndexStore(t)
	require.True(t, coldProgressStore(store), "durable primary progress owes completion")
	require.False(t, coldProgressStore(store.AtGeneration(42)), "a payload generation belongs to its builder, not primary recovery")
	require.False(t, coldProgressStore(&indexStateStore{Store: graph.New()}), "provenance alone is not a durable restart ledger")
	require.False(t, coldProgressStore(graph.New()))

	ledgerOnly := &coldLedgerOnlyStore{Store: graph.New(), FileMtimeReader: store, FileMtimeWriter: store}
	require.True(t, coldProgressStore(ledgerOnly), "missing evidence must refuse, not silently bypass durable recovery")
	idx := newFirstIndexBulkIndexer(t, ledgerOnly, "repo")
	var refused *ColdRecoveryInputError
	err := idx.validateColdProgress(t.Context(), map[string]int64{"app.py": 1}, nil)
	require.ErrorAs(t, err, &refused)
	require.Equal(t, "metadata reader unavailable", refused.Reason)
}
