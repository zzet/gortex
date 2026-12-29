package store_sqlite_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	_ "github.com/zzet/gortex/internal/mcp" // Register the daemon's production FTS rank adapter.
	"github.com/zzet/gortex/internal/search"
)

func TestSymbolSearchOptimizedGenerationFaultClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		query     string
		statement string
	}{
		{name: "exact", query: "SearchWorker", statement: "WHERE name = ?"},
		{name: "ranker", query: "search worker", statement: "FROM symbol_fts_data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("busy", func(t *testing.T) {
				store, statements := store_sqlite.NewSymbolSearchFaultStoreForTest(t, sqlite3.SQLITE_BUSY)
				backend := search.NewSymbolSearcherBackend(store)
				hits, handled, err := backend.SearchViewBatchContextErr(t.Context(), tc.query, nil, []search.Backend{backend}, 5)
				require.True(t, handled)
				require.Empty(t, hits)
				require.Len(t, statements(), 1)
				require.Contains(t, statements()[0], tc.statement)
				require.ErrorIs(t, err, store_sqlite.ErrSymbolSearchBusy)
				require.Equal(t, store_sqlite.SymbolSearchErrorCounts{Busy: 1}, store.SymbolSearchErrors())
			})
			t.Run("corrupt", func(t *testing.T) {
				store, statements := store_sqlite.NewSymbolSearchFaultStoreForTest(t, sqlite3.SQLITE_CORRUPT)
				backend := search.NewSymbolSearcherBackend(store)
				require.Panics(t, func() {
					_, _, _ = backend.SearchViewBatchContextErr(t.Context(), tc.query, nil, []search.Backend{backend}, 5)
				})
				require.Len(t, statements(), 1)
				require.Contains(t, statements()[0], tc.statement)
				require.Equal(t, store_sqlite.SymbolSearchErrorCounts{Fatal: 1}, store.SymbolSearchErrors())
			})
		})
	}
}
