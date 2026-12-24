package store_sqlite

import (
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zzet/gortex/internal/graph"
)

// A second connection that changes the schema while FTS5 connects symbol_fts
// must not turn a search into a panic.
func TestSymbolSearchSurvivesConcurrentSchemaChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	const id = "a.go::MissingWorker"
	s.AddNode(&graph.Node{ID: id, Name: "MissingWorker", Kind: graph.KindFunction, FilePath: "a.go"})
	require.NoError(t, s.UpsertSymbolFTS(id, "missing worker"))

	other, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })

	var stop atomic.Bool
	var changes atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			// A lost race for the write lock is fine; the next round retries.
			if _, err := other.Exec(`CREATE INDEX IF NOT EXISTS schema_churn ON nodes(name)`); err == nil {
				changes.Add(1)
			}
			_, _ = other.Exec(`DROP INDEX IF EXISTS schema_churn`)
		}
	}()
	defer func() { stop.Store(true); wg.Wait() }()
	// Otherwise a slow runner could finish every search before the first change.
	require.Eventually(t, func() bool { return changes.Load() > 0 }, 30*time.Second, time.Millisecond)

	for i := 0; i < 300; i++ {
		hits, err := s.SearchSymbolsContext(t.Context(), "missing wor", 5)
		if err != nil {
			require.ErrorIs(t, err, ErrSymbolSearchBusy)
			continue
		}
		require.Len(t, hits, 1)
		require.Equal(t, id, hits[0].NodeID)
	}
}

func TestSymbolSearchSchemaChangeIsRetriedThenRetryable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		statement string
		read      func(*testing.T, *Store) error
	}{
		{
			name:      "search",
			statement: "WHERE symbol_fts MATCH ?",
			read: func(t *testing.T, s *Store) error {
				_, err := s.SearchSymbolsContext(t.Context(), "missing worker", 5)
				return err
			},
		},
		{
			name:      "view batch",
			statement: "CROSS JOIN symbol_fts_rowid",
			read: func(t *testing.T, s *Store) error {
				_, err := s.SearchSymbolsViewGenerationsRepoScopedContext(t.Context(), "missing worker", nil, []int64{0}, 5)
				return err
			},
		},
		{
			name:      "generation rows",
			statement: "CROSS JOIN symbol_fts",
			read: func(t *testing.T, s *Store) error {
				_, _, err := s.SymbolFTSGenerationRows(t.Context(), 0, "", 0, 5)
				return s.ClassifySymbolSearchReadError(t.Context(), err)
			},
		},
		{
			name:      "view generation rows",
			statement: "WHERE symbol_fts MATCH ?",
			read: func(t *testing.T, s *Store) error {
				_, _, err := s.SymbolFTSViewGenerationRows(t.Context(), []int64{0}, "missing", 5)
				return s.ClassifySymbolSearchReadError(t.Context(), err)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, statements := NewSymbolSearchFaultStoreForTest(t, sqlite3.SQLITE_SCHEMA)
			require.ErrorIs(t, tc.read(t, s), ErrSymbolSearchBusy)
			runs := 0
			for _, statement := range statements() {
				if strings.Contains(statement, tc.statement) {
					runs++
				}
			}
			require.Equal(t, symbolSearchSchemaAttempts, runs)
			require.Equal(t, SymbolSearchErrorCounts{Busy: 1}, s.SymbolSearchErrors())
		})
	}
}

func TestRetrySymbolSchemaReadStopsAtFirstSuccess(t *testing.T) {
	runs := 0
	got, err := retrySymbolSchemaRead(t.Context(), func() (int, error) {
		if runs++; runs < 3 {
			return 0, &symbolReadFault{code: sqlite3.SQLITE_SCHEMA}
		}
		return runs, nil
	})
	require.NoError(t, err)
	require.Equal(t, 3, got)
}
