package store_sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zzet/gortex/internal/graph"
)

type symbolSearchContextAPI interface {
	SearchSymbolsContext(context.Context, string, int) ([]graph.SymbolHit, error)
	SearchSymbolsRepoScopedContext(context.Context, string, []string, int) ([]graph.SymbolHit, error)
}

func newSymbolSearchContextStore(t *testing.T) (*Store, symbolSearchContextAPI) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "symbols.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	nodes := []*graph.Node{
		{ID: "repo-a::AlphaWorker", Kind: graph.KindFunction, Name: "AlphaWorker", RepoPrefix: "repo-a"},
		{ID: "repo-b::BetaWorker", Kind: graph.KindFunction, Name: "BetaWorker", RepoPrefix: "repo-b"},
	}
	if err := s.AddBatchChecked(nodes, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.BulkUpsertSymbolFTS("repo-a", []graph.SymbolFTSItem{{NodeID: nodes[0].ID, Tokens: "alpha worker search"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.BulkUpsertSymbolFTS("repo-b", []graph.SymbolFTSItem{{NodeID: nodes[1].ID, Tokens: "beta worker search"}}); err != nil {
		t.Fatal(err)
	}

	api, ok := any(s).(symbolSearchContextAPI)
	if !ok {
		t.Fatal("Store does not expose context-aware symbol search")
	}
	return s, api
}

func TestSearchSymbolsContextPreservesRankingScopeAndCancellation(t *testing.T) {
	_, api := newSymbolSearchContextStore(t)

	legacyStore := any(api).(*Store)
	legacy, err := legacyStore.SearchSymbolsRepoScoped("worker search", []string{"repo-a"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	got, err := api.SearchSymbolsRepoScopedContext(context.Background(), "worker search", []string{"repo-a"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, legacy) {
		t.Fatalf("context results = %#v, legacy = %#v", got, legacy)
	}
	if len(got) != 1 || got[0].NodeID != "repo-a::AlphaWorker" {
		t.Fatalf("scoped hits = %#v", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := api.SearchSymbolsContext(ctx, "worker search", 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled search error = %v, want context.Canceled", err)
	}
}

func TestSearchSymbolsContextCancelsBlockedExactAndFTSQueries(t *testing.T) {
	s, api := newSymbolSearchContextStore(t)
	s.db.SetMaxOpenConns(1)
	s.db.SetMaxIdleConns(1)

	for _, tc := range []struct {
		name string
		run  func(context.Context) error
	}{
		{
			name: "exact_name",
			run: func(ctx context.Context) error {
				_, err := api.SearchSymbolsContext(ctx, "AlphaWorker", 10)
				return err
			},
		},
		{
			name: "fts",
			run: func(ctx context.Context) error {
				_, err := api.SearchSymbolsRepoScopedContext(ctx, "worker search", []string{"repo-a"}, 10)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertBlockedSymbolSearchCancels(t, s, tc.run)
		})
	}
}

func assertBlockedSymbolSearchCancels(t *testing.T, s *Store, run func(context.Context) error) {
	t.Helper()
	blocker, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	blockerOpen := true
	defer func() {
		if blockerOpen {
			_ = blocker.Close()
		}
	}()

	before := s.db.Stats().WaitCount
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- run(ctx)
	}()

	waitDeadline := time.Now().Add(2 * time.Second)
	for s.db.Stats().WaitCount == before && time.Now().Before(waitDeadline) {
		time.Sleep(time.Millisecond)
	}
	if s.db.Stats().WaitCount == before {
		cancel()
		_ = blocker.Close()
		blockerOpen = false
		select {
		case <-result:
		case <-time.After(2 * time.Second):
		}
		t.Fatal("symbol search never waited for the held reader connection")
	}

	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("blocked search error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		_ = blocker.Close()
		blockerOpen = false
		select {
		case <-result:
		case <-time.After(2 * time.Second):
		}
		t.Fatal("blocked symbol search did not return after cancellation")
	}
	if err := blocker.Close(); err != nil {
		t.Fatal(err)
	}
	blockerOpen = false

	reuseCtx, reuseCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer reuseCancel()
	if err := run(reuseCtx); err != nil {
		t.Fatalf("reader pool was not reusable after cancellation: %v", err)
	}
}

type symbolReadFault struct {
	code int
}

func (e *symbolReadFault) Error() string { return "injected SQLite read failure" }
func (e *symbolReadFault) Code() int     { return e.code }

type symbolReadFaultConnector struct {
	driver.Connector
	conn *symbolReadFaultConn
}

func (c symbolReadFaultConnector) Connect(context.Context) (driver.Conn, error) {
	return c.conn, nil
}

type symbolReadFaultConn struct {
	driver.Conn
	fault      error
	statements []string
}

func (*symbolReadFaultConn) Close() error { return nil }

func (c *symbolReadFaultConn) QueryContext(_ context.Context, stmt string, _ []driver.NamedValue) (driver.Rows, error) {
	c.statements = append(c.statements, stmt)
	if stmt == symbolFTSOtherGenerationSQL {
		return &symbolReadFaultPlanRows{}, nil
	}
	return nil, c.fault
}

type symbolReadFaultPlanRows struct {
	done bool
}

func (*symbolReadFaultPlanRows) Columns() []string { return []string{"has_other_generations"} }
func (*symbolReadFaultPlanRows) Close() error      { return nil }

func (r *symbolReadFaultPlanRows) Next(values []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	values[0] = false
	return nil
}

func TestSymbolSearchContextCorruptReadsReachFatalHandler(t *testing.T) {
	for _, tc := range []struct {
		name      string
		statement string
		read      func(context.Context, *Store)
	}{
		{
			name:      "fts",
			statement: "WHERE symbol_fts MATCH ?",
			read: func(ctx context.Context, s *Store) {
				_, _ = s.SearchSymbolsContext(ctx, "missing worker", 5)
			},
		},
		{
			name:      "exact",
			statement: "WHERE name = ?",
			read: func(ctx context.Context, s *Store) {
				_, _ = s.SearchSymbolsContext(ctx, "MissingWorker", 5)
			},
		},
		{
			name:      "bundle",
			statement: "WHERE symbol_fts MATCH ?",
			read: func(ctx context.Context, s *Store) {
				_, _ = s.SearchSymbolBundlesContext(ctx, "missing worker", 5)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fault := &symbolReadFault{code: sqlite3.SQLITE_CORRUPT}
			conn := &symbolReadFaultConn{fault: fault}
			db := sql.OpenDB(symbolReadFaultConnector{conn: conn})
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			s := &Store{storeCore: &storeCore{db: db}}
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				tc.read(t.Context(), s)
			}()
			require.NotEmpty(t, conn.statements)
			require.Contains(t, conn.statements[len(conn.statements)-1], tc.statement)
			err, ok := recovered.(error)
			require.True(t, ok, "storage fault must reach the fatal handler, recovered %v", recovered)
			require.ErrorIs(t, err, fault)
			require.True(t, strings.HasPrefix(err.Error(), "store_sqlite:"))
			require.Equal(t, SymbolSearchErrorCounts{Fatal: 1}, s.SymbolSearchErrors())
		})
	}
}

func TestSymbolSearchContextBusyLockedAndTeardownAreDistinct(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fault     error
		wantError error
		counts    SymbolSearchErrorCounts
	}{
		{name: "busy", fault: &symbolReadFault{code: sqlite3.SQLITE_BUSY}, wantError: ErrSymbolSearchBusy, counts: SymbolSearchErrorCounts{Busy: 1}},
		{name: "locked", fault: &symbolReadFault{code: sqlite3.SQLITE_LOCKED}, wantError: ErrSymbolSearchBusy, counts: SymbolSearchErrorCounts{Busy: 1}},
		{name: "extended_busy", fault: &symbolReadFault{code: sqlite3.SQLITE_BUSY_SNAPSHOT}, wantError: ErrSymbolSearchBusy, counts: SymbolSearchErrorCounts{Busy: 1}},
		{name: "extended_locked", fault: &symbolReadFault{code: sqlite3.SQLITE_LOCKED_SHAREDCACHE}, wantError: ErrSymbolSearchBusy, counts: SymbolSearchErrorCounts{Busy: 1}},
		{name: "cancelled", fault: context.Canceled, wantError: context.Canceled, counts: SymbolSearchErrorCounts{Cancelled: 1}},
		{name: "teardown", fault: sql.ErrConnDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &symbolReadFaultConn{fault: tc.fault}
			db := sql.OpenDB(symbolReadFaultConnector{conn: conn})
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			s := &Store{storeCore: &storeCore{db: db}}
			hits, err := s.SearchSymbolsContext(t.Context(), "missing worker", 5)
			require.Empty(t, hits)
			if tc.wantError == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantError)
				require.ErrorIs(t, err, tc.fault)
			}
			require.Equal(t, tc.counts, s.SymbolSearchErrors())
		})
	}
}

// NewSymbolSearchFaultStoreForTest lets the external package inject a fault
// below the production MCP FTS rank adapter without modifying a database.
func NewSymbolSearchFaultStoreForTest(t *testing.T, code int) (*Store, func() []string) {
	t.Helper()
	conn := &symbolReadFaultConn{fault: &symbolReadFault{code: code}}
	db := sql.OpenDB(symbolReadFaultConnector{conn: conn})
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return &Store{storeCore: &storeCore{db: db}}, func() []string {
		return append([]string(nil), conn.statements...)
	}
}

func TestSymbolSearchSupplementalReadErrorsCountOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		statement string
		read      func(context.Context, *Store) error
	}{
		{
			name:      "batched names",
			statement: "WHERE name IN (",
			read: func(ctx context.Context, store *Store) error {
				_, err := store.FindNodesByNamesContext(ctx, []string{"Worker", "Sibling"})
				return err
			},
		},
		{
			name:      "hydration",
			statement: "WHERE id IN (",
			read: func(ctx context.Context, store *Store) error {
				_, err := store.GetNodesByIDsContext(ctx, []string{"repo/worker.go::Worker"})
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, statements := NewSymbolSearchFaultStoreForTest(t, sqlite3.SQLITE_LOCKED)
			require.ErrorIs(t, tc.read(graph.WithSymbolSearchRead(t.Context()), store), ErrSymbolSearchBusy)
			require.Len(t, statements(), 1)
			require.Contains(t, statements()[0], tc.statement)
			require.Equal(t, SymbolSearchErrorCounts{Busy: 1}, store.SymbolSearchErrors())
			require.NotErrorIs(t, tc.read(t.Context(), store), ErrSymbolSearchBusy)
			require.Equal(t, SymbolSearchErrorCounts{Busy: 1}, store.SymbolSearchErrors())
		})
	}
}
