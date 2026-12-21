package indexer

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Malformed ancestry and negative counters cannot be written through the
// catalog. Exclude the store's writer while changing one fixture row.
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
