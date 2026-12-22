package store_sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func openPrefixDiagnosticsFixture(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "prefix-diagnostics.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.AddBatch([]*graph.Node{
		{ID: "repo/a.go::Owned", Kind: graph.KindFunction, FilePath: "repo/a.go", RepoPrefix: "repo"},
		{ID: "repo/b.go::OwnedToo", Kind: graph.KindFunction, FilePath: "repo/b.go", RepoPrefix: "repo"},
		{ID: "orphan.go::Unowned", Kind: graph.KindFunction, FilePath: "orphan.go"},
		{ID: "other/c.go::Wrong", Kind: graph.KindFunction, FilePath: "other/c.go", RepoPrefix: "repo"},
		{ID: "external::fmt", Kind: graph.KindFunction, FilePath: "external::fmt"},
		{ID: "repo/contract", Kind: "contract", FilePath: "repo/contract", RepoPrefix: "repo"},
		{ID: "repo/no-file::Synthetic", Kind: graph.KindFunction, RepoPrefix: "repo"},
	}, nil)
	return store
}

func legacyPrefixDiagnostics(t *testing.T, store *Store, sampleLimit int) graph.PrefixDiagnostics {
	t.Helper()
	var d graph.PrefixDiagnostics
	countAndSample := func(predicate string, wantSamples bool) (int, []string) {
		var count int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE `+predicate+` AND view_gen = ?`, store.viewGen).Scan(&count); err != nil {
			t.Fatalf("legacy count: %v", err)
		}
		if !wantSamples || count == 0 || sampleLimit <= 0 {
			return count, nil
		}
		rows, err := store.db.Query(`SELECT id FROM nodes WHERE `+predicate+` AND view_gen = ? LIMIT ?`, store.viewGen, sampleLimit)
		if err != nil {
			t.Fatalf("legacy samples: %v", err)
		}
		defer rows.Close()
		samples, err := collectStringColumn(rows, sampleLimit)
		require.NoError(t, err)
		return count, samples
	}
	d.OwnedCodeNodes, _ = countAndSample(ownedCodeNodePredicate, false)
	d.UnownedCodeNodes, d.UnownedSamples = countAndSample(unownedCodeNodePredicate, true)
	d.MisprefixedNodes, d.MisprefixedSamples = countAndSample(misprefixedNodePredicate, true)
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE view_gen = ?`, store.viewGen).Scan(&d.Scanned); err != nil {
		t.Fatalf("legacy scanned: %v", err)
	}
	return d
}

func TestPrefixDiagnosticsOnePassMatchesLegacyPredicates(t *testing.T) {
	store := openPrefixDiagnosticsFixture(t)
	for _, sampleLimit := range []int{-1, 0, 1, 10} {
		got := store.PrefixDiagnostics(sampleLimit)
		want := legacyPrefixDiagnostics(t, store, sampleLimit)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("sampleLimit=%d diagnostics = %#v, want %#v", sampleLimit, got, want)
		}
	}
	got := store.PrefixDiagnostics(10)
	if got.Scanned != 7 || got.OwnedCodeNodes != 2 || got.UnownedCodeNodes != 1 || got.MisprefixedNodes != 1 {
		t.Fatalf("diagnostic partition = %#v", got)
	}
}

func TestPrefixDiagnosticsOnePassIsolatesViewGeneration(t *testing.T) {
	store := openPrefixDiagnosticsFixture(t)
	generationID, handle, err := store.BeginPayloadGeneration(context.Background(), PayloadGenerationRequest{
		OwnerKind: "dedicated_graph", GraphID: "graph-prefix", LayerID: "layer-prefix",
		CheckoutID: "wt-prefix", GenerationKind: "dirty", TreeOID: "tree-prefix", CreatedAt: 100,
	})
	if err != nil {
		t.Fatalf("BeginPayloadGeneration: %v", err)
	}
	handle.AddBatch([]*graph.Node{
		{ID: "next/a.go::Owned", Kind: graph.KindFunction, FilePath: "next/a.go", RepoPrefix: "next"},
		{ID: "next-orphan.go::Unowned", Kind: graph.KindFunction, FilePath: "next-orphan.go"},
	}, nil)
	if err := store.PublishPayloadGeneration(context.Background(), generationID, 200); err != nil {
		t.Fatalf("PublishPayloadGeneration: %v", err)
	}

	base := store.AtGeneration(0).PrefixDiagnostics(5)
	derived := store.AtGeneration(generationID).PrefixDiagnostics(5)
	if base.Scanned != 7 || base.OwnedCodeNodes != 2 || base.UnownedCodeNodes != 1 || base.MisprefixedNodes != 1 {
		t.Fatalf("base diagnostics = %#v", base)
	}
	if derived.Scanned != 2 || derived.OwnedCodeNodes != 1 || derived.UnownedCodeNodes != 1 || derived.MisprefixedNodes != 0 {
		t.Fatalf("derived diagnostics = %#v", derived)
	}
}

func TestPrefixDiagnosticsOnePassPlanHasSingleNodesAccess(t *testing.T) {
	store := openPrefixDiagnosticsFixture(t)
	rows, err := store.db.Query(`EXPLAIN QUERY PLAN `+prefixDiagnosticsCountQuery, store.viewGen)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	nodeAccesses := 0
	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		details = append(details, detail)
		if strings.Contains(strings.ToLower(detail), "nodes") {
			nodeAccesses++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	if nodeAccesses != 1 {
		t.Fatalf("nodes accesses = %d, want 1; plan=%v", nodeAccesses, details)
	}
	if strings.Count(prefixDiagnosticsCountQuery, "SUM(CASE WHEN") != 3 || strings.Count(prefixDiagnosticsCountQuery, "FROM nodes") != 1 {
		t.Fatalf("aggregate query shape changed: %s", prefixDiagnosticsCountQuery)
	}
}

func TestPrefixDiagnosticsOnePassClosedStoreStaysQuiet(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "closed.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := store.PrefixDiagnostics(5); !reflect.DeepEqual(got, graph.PrefixDiagnostics{}) {
		t.Fatalf("closed-store diagnostics = %#v, want zero value", got)
	}
}

type auditQueryProbe struct {
	fixtureSQLiteConnector
	onQuery func(context.Context, string, driver.Conn) func()
}

func (p auditQueryProbe) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := p.fixtureSQLiteConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return auditQueryConn{Conn: conn, probe: p}, nil
}

type auditQueryConn struct {
	driver.Conn
	probe auditQueryProbe
}

func (c auditQueryConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	defer c.probe.onQuery(ctx, query, c.Conn)()
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func TestPrefixDiagnosticsYieldsExecutingCensusToWALReclaim(t *testing.T) {
	for _, action := range []string{"count/advance", "count/quiesce", "sample/advance"} {
		t.Run(action, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.sqlite")
			writer, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, writer.Close()) })
			gate := newSQLiteReadGate()
			fixtureDriver := &sqlite.Driver{}
			var sqliteInterrupted func() bool
			var driverCanceled bool
			var sampling bool
			interrupt := true
			require.NoError(t, fixtureDriver.RegisterScalarFunction("audit_path", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				if args[0] != "b" {
					return "a.go", nil
				}
				if interrupt && sampling == strings.HasPrefix(action, "sample/") {
					interrupt = false
					if _, err := writer.Exec(`INSERT INTO fixture VALUES ('c')`); err != nil {
						return nil, err
					}
					if strings.HasSuffix(action, "/advance") {
						gate.advance()
					} else {
						_, _, _ = gate.quiesce(t.Context(), time.Now())
					}
					if sqliteInterrupted != nil {
						deadline := time.Now().Add(time.Second)
						for !sqliteInterrupted() && time.Now().Before(deadline) {
							time.Sleep(time.Millisecond)
						}
						driverCanceled = sqliteInterrupted()
					}
				}
				return "", nil
			}))
			connector := auditQueryProbe{fixtureSQLiteConnector{driver: fixtureDriver, path: path}, func(ctx context.Context, query string, conn driver.Conn) func() {
				handle, tls, ok := driverConnHandles(conn)
				require.True(t, ok)
				sqliteInterrupted = func() bool { return ctx.Err() != nil && sqlite3.Xsqlite3_is_interrupted(tls, handle) != 0 }
				sampling = query != prefixDiagnosticsCountQuery
				return func() { sqliteInterrupted = nil }
			}}
			db := sql.OpenDB(gatedConnector{inner: connector, gate: gate})
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, err = writer.Exec(`PRAGMA journal_mode=WAL; CREATE TABLE fixture(id TEXT); INSERT INTO fixture VALUES ('a'), ('b');
CREATE VIEW nodes AS SELECT id, 0 AS view_gen, '' AS repo_prefix, 'function' AS kind, audit_path(id) AS file_path FROM fixture`)
			require.NoError(t, err)
			store := &Store{storeCore: &storeCore{db: db, readGate: gate}}
			_, ok := graph.ReadPrefixDiagnostics(store, 3)
			require.False(t, interrupt, "the census must enter SQLite")
			require.True(t, driverCanceled, "reclaim must cancel the query while SQLite is evaluating a row")
			require.False(t, ok, "an interrupted census cannot report a clean graph")
			require.Zero(t, gate.activeCount())
			var busy, frames, copied int
			require.NoError(t, writer.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &copied))
			require.Zero(t, busy)
			require.Zero(t, frames)
			require.Zero(t, copied)
			audit, ok := graph.ReadPrefixDiagnostics(store, 0)
			require.True(t, ok)
			require.Equal(t, 2, audit.UnownedCodeNodes)
		})
	}
}
