package indexer

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Malformed ancestry and negative counters cannot be written through the
// catalog. Exclude the store's writer while changing one fixture row.
// priceGenerationAt sets a generation's maintained counts so its estimate is
// exactly the given size: whole nodes, and edges for the rest.
func priceGenerationAt(t testing.TB, store *store_sqlite.Store, id, bytes int64) {
	t.Helper()
	nodes := bytes / store_sqlite.IndexedNodeCostBytes
	edges := bytes % store_sqlite.IndexedNodeCostBytes / store_sqlite.IndexedEdgeCostBytes
	require.Equal(t, bytes, store_sqlite.EstimateIndexedPayloadBytes(nodes, edges))
	execRetainedTestSQL(t, store, "UPDATE generation_row_counts SET nodes=?, edges=? WHERE view_gen=?", nodes, edges, id)
}

func execRetainedTestSQL(t testing.TB, store *store_sqlite.Store, query string, args ...any) {
	t.Helper()
	release, err := store.HoldWriteGate(t.Context())
	require.NoError(t, err)
	defer release()
	db, err := sql.Open("sqlite", store.Path())
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), "PRAGMA busy_timeout = 5000")
	require.NoError(t, err)
	result, err := db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
}
