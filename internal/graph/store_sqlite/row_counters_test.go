package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sqlite "modernc.org/sqlite"

	"github.com/zzet/gortex/internal/graph"
)

func exactCount(t *testing.T, s *Store, table string, gen int64) int {
	t.Helper()
	var n int
	require.NoError(t, s.db.QueryRow(`SELECT count(*) FROM `+table+` WHERE view_gen = ?`, gen).Scan(&n))
	return n
}

func requireCountersExact(t *testing.T, s *Store, gens ...int64) {
	t.Helper()
	for _, g := range gens {
		h := s.AtGeneration(g)
		require.Equal(t, exactCount(t, s, "nodes", g), h.NodeCount(), "nodes at generation %d", g)
		require.Equal(t, exactCount(t, s, "edges", g), h.EdgeCount(), "edges at generation %d", g)
		docs, err := h.SymbolFTSCount()
		require.NoError(t, err)
		require.Equal(t, exactCount(t, s, "symbol_fts_rowid", g), docs, "symbol documents at generation %d", g)
	}
	check, err := s.CheckRowCounters(context.Background(), false)
	require.NoError(t, err)
	require.True(t, check.Ready)
	require.Empty(t, check.Drift)
}

func rowCounterFixture(file string, n int) ([]*graph.Node, []*graph.Edge) {
	var nodes []*graph.Node
	var edges []*graph.Edge
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s::F%d", file, i)
		nodes = append(nodes, &graph.Node{ID: id, Kind: graph.KindFunction, Name: fmt.Sprintf("F%d", i), FilePath: file, RepoPrefix: "repo"})
		edges = append(edges, &graph.Edge{From: id, To: fmt.Sprintf("%s::F%d", file, (i+1)%n), Kind: graph.EdgeCalls, FilePath: file, Line: i})
	}
	return nodes, edges
}

// The counters follow every kind of write: the batch writer's insert, its
// upsert and INSERT OR IGNORE no-ops, raw deletes, a row moved between
// generations, and a generation's retirement sweep — and NodeCount/EdgeCount
// read them.
func TestRowCountersFollowEveryWritePath(t *testing.T) {
	ctx := context.Background()
	store, generationID, handle := beginManifestGeneration(t)
	nodes, edges := rowCounterFixture("repo/a.go", 40)
	store.AddBatch(nodes, edges)
	gn, ge := rowCounterFixture("repo/g.go", 25)
	handle.AddBatch(gn, ge)
	require.NoError(t, store.EnsureRowCounters(ctx))
	require.True(t, store.RowCountersReady())
	requireCountersExact(t, store, 0, generationID)

	more, moreEdges := rowCounterFixture("repo/b.go", 30)
	store.AddBatch(more, moreEdges)
	store.AddBatch(nodes, edges) // upsert / ignore: no new rows
	requireCountersExact(t, store, 0, generationID)

	store.writeMu.Lock()
	_, err := store.writerDB.Exec(`DELETE FROM edges WHERE view_gen = 0 AND file_key = (SELECT key FROM edge_paths WHERE text = 'repo/b.go') AND line < 10`)
	require.NoError(t, err)
	_, err = store.writerDB.Exec(`DELETE FROM nodes WHERE view_gen = 0 AND file_path = 'repo/b.go' AND name IN ('F1','F2','F3')`)
	require.NoError(t, err)
	_, err = store.writerDB.Exec(`UPDATE nodes SET view_gen = ? WHERE view_gen = 0 AND file_path = 'repo/b.go' AND name = 'F4'`, generationID)
	require.NoError(t, err)
	store.writeMu.Unlock()
	requireCountersExact(t, store, 0, generationID)

	require.NoError(t, store.PublishPayloadGeneration(ctx, generationID, 7000))
	require.NoError(t, store.RetirePayloadGeneration(ctx, generationID, nil))
	requireCountersExact(t, store, 0, generationID)
	require.Zero(t, store.AtGeneration(generationID).NodeCount())
}

// SymbolFTSCount reads its counter, which follows new, replaced, moved and
// deleted documents.
func TestSymbolDocumentCounterFollowsEveryWritePath(t *testing.T) {
	store, generationID, handle := beginManifestGeneration(t)
	nodes, edges := rowCounterFixture("repo/a.go", 20)
	items := func(tokens string) (out []graph.SymbolFTSItem) {
		for _, n := range nodes {
			out = append(out, graph.SymbolFTSItem{NodeID: n.ID, Tokens: tokens})
		}
		return out
	}
	fixtureDocs := exactCount(t, store, "symbol_fts_rowid", 0)
	store.AddBatch(nodes, edges)
	handle.AddBatch(nodes, edges)
	require.NoError(t, store.BatchUpsertSymbolFTS(items("first")[:12]))
	require.NoError(t, handle.BatchUpsertSymbolFTS(items("first")[:5]))
	require.NoError(t, store.EnsureRowCounters(t.Context()))
	requireCountersExact(t, store, 0, generationID)

	require.NoError(t, store.BatchUpsertSymbolFTS(items("second"))) // 12 replaced, 8 new
	requireCountersExact(t, store, 0, generationID)
	require.Equal(t, fixtureDocs+20, exactCount(t, store, "symbol_fts_rowid", 0))
	ids := make([]string, len(nodes))
	for i, n := range nodes {
		ids[i] = n.ID
	}
	require.NoError(t, store.BatchDeleteSymbolFTS(ids))
	requireCountersExact(t, store, 0, generationID)
	require.Equal(t, fixtureDocs, exactCount(t, store, "symbol_fts_rowid", 0))

	store.writeMu.Lock()
	_, err := store.writerDB.Exec(`UPDATE symbol_fts_rowid SET view_gen = 0 WHERE view_gen = ? AND node_id IN ('repo/a.go::F0', 'repo/a.go::F1')`, generationID)
	require.NoError(t, err)
	_, err = store.writerDB.Exec(`UPDATE ` + symbolFTSCountsTable + ` SET docs = docs + 7 WHERE view_gen = 0`)
	store.writeMu.Unlock()
	require.NoError(t, err)
	docs, err := store.SymbolFTSCount()
	require.NoError(t, err)
	require.Equal(t, fixtureDocs+2+7, docs, "SymbolFTSCount reads the counter")
	check, err := store.CheckRowCounters(t.Context(), true)
	require.NoError(t, err)
	require.True(t, check.Repaired)
	requireCountersExact(t, store, 0, generationID)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = store.SymbolFTSCountContext(canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, store.RowCountersReady(), "a canceled count must not turn the counters off")
}

// Seeding pins its snapshot before it releases the writer: a write committed
// right after the release is counted once (by the trigger), not twice.
func TestRowCountersSeedCountsAWriteAfterTheReleaseOnce(t *testing.T) {
	ctx := context.Background()
	s, err := openPristine(t, filepath.Join(t.TempDir(), "seed.sqlite"))
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	nodes, edges := rowCounterFixture("repo/a.go", 50)
	s.AddBatch(nodes, edges)
	late, lateEdges := rowCounterFixture("repo/late.go", 7)
	require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "early"))
	rowCountersAfterPinHook = func() {
		s.AddBatch(late, lateEdges)
		require.NoError(t, s.UpsertSymbolFTS(late[0].ID, "late"))
	}
	t.Cleanup(func() { rowCountersAfterPinHook = nil })
	require.NoError(t, s.EnsureRowCounters(ctx))
	rowCountersAfterPinHook = nil
	require.Equal(t, 57, exactCount(t, s, "nodes", 0))
	requireCountersExact(t, s, 0)
}

// An interrupted seed leaves empty document counts. An older binary then seeds
// nodes and edges only and sets the shared flag, which must not make the empty
// document counts count as seeded.
func TestRowCountersIgnoreASeedByABinaryWithoutDocumentCounts(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	s, err := openPristine(t, filepath.Join(t.TempDir(), "older.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	nodes, edges := rowCounterFixture("repo/a.go", 3)
	s.AddBatch(nodes, edges)
	require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "token"))

	ctx, cancel := context.WithCancel(t.Context())
	rowCountersAfterPinHook = cancel
	t.Cleanup(func() { rowCountersAfterPinHook = nil })
	require.ErrorIs(t, s.EnsureRowCounters(ctx), context.Canceled)
	rowCountersAfterPinHook = nil
	_, err = s.writerDB.ExecContext(t.Context(), `INSERT OR REPLACE INTO `+rowCountsTable+`(view_gen, nodes, edges) VALUES (0, ?, ?)`, len(nodes), len(edges))
	require.NoError(t, err)
	_, err = s.writerDB.ExecContext(t.Context(), `UPDATE `+rowCountsState+` SET seeded = 1`)
	require.NoError(t, err)

	installed, err := s.rowCountersInstalled(t.Context())
	require.NoError(t, err)
	require.False(t, installed)
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	requireCountersExact(t, s, 0)
	require.Equal(t, 1, exactCount(t, s, "symbol_fts_rowid", 0))
	installed, err = s.rowCountersInstalled(t.Context())
	require.NoError(t, err)
	require.True(t, installed)
}

func TestRowCountersSeedStorageFailureLeavesCountersUnreadyUntilRetry(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	s, err := openPristine(t, filepath.Join(t.TempDir(), "seed.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	nodes, edges := rowCounterFixture("repo/a.go", 3)
	s.AddBatch(nodes, edges)

	// Refuse the final seed write after SQLite has staged the counter rows.
	// The same transaction must roll back both the counts and the ready bit.
	rowCountersAfterPinHook = func() {
		_, err := s.writerDB.ExecContext(t.Context(), `CREATE TRIGGER test_fail_row_counter_seed
			BEFORE UPDATE OF seeded ON generation_row_counts_state WHEN NEW.seeded = 1
			BEGIN SELECT RAISE(ABORT, 'fixture row counter seed failure'); END`)
		require.NoError(t, err)
	}
	t.Cleanup(func() { rowCountersAfterPinHook = nil })
	require.ErrorContains(t, s.EnsureRowCounters(t.Context()), "fixture row counter seed failure")
	rowCountersAfterPinHook = nil
	require.False(t, s.RowCountersReady())
	require.Zero(t, exactCount(t, s, rowCountsTable, 0))
	require.Equal(t, len(nodes), s.NodeCount())
	require.Equal(t, len(edges), s.EdgeCount())

	_, err = s.writerDB.ExecContext(t.Context(), `DROP TRIGGER test_fail_row_counter_seed`)
	require.NoError(t, err)
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	requireCountersExact(t, s, 0)
}

// A drifted counter is reported, repaired by the snapshot's difference, and
// NodeCount reads the counter (so a drift would be visible there).
func TestRowCountersDriftIsReportedAndRepaired(t *testing.T) {
	ctx := context.Background()
	s, err := openPristine(t, filepath.Join(t.TempDir(), "drift.sqlite"))
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	nodes, edges := rowCounterFixture("repo/a.go", 20)
	s.AddBatch(nodes, edges)
	require.NoError(t, s.EnsureRowCounters(ctx))
	s.writeMu.Lock()
	_, err = s.writerDB.Exec(`UPDATE generation_row_counts SET nodes = nodes + 7 WHERE view_gen = 0`)
	s.writeMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, 27, s.NodeCount(), "NodeCount reads the counter")
	check, err := s.CheckRowCounters(ctx, false)
	require.NoError(t, err)
	require.Len(t, check.Drift, 1)
	require.Equal(t, RowCounterDrift{GenerationID: 0, CounterNodes: 27, ExactNodes: 20, CounterEdges: 20, ExactEdges: 20}, check.Drift[0])
	require.False(t, check.Repaired)
	check, err = s.CheckRowCounters(ctx, true)
	require.NoError(t, err)
	require.True(t, check.Repaired)
	requireCountersExact(t, s, 0)
}

// Triggers lost to a table rebuild are noticed at the next install, which
// re-seeds; with the kill switch the exact counts stay in use.
func TestRowCountersReinstallAfterLostTriggersAndKillSwitch(t *testing.T) {
	ctx := context.Background()
	s, err := openPristine(t, filepath.Join(t.TempDir(), "lost.sqlite"))
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	nodes, edges := rowCounterFixture("repo/a.go", 12)
	s.AddBatch(nodes, edges)
	require.NoError(t, s.EnsureRowCounters(ctx))
	s.writeMu.Lock()
	_, err = s.writerDB.Exec(`DROP TRIGGER generation_row_counts_edges_insert`)
	s.writeMu.Unlock()
	require.NoError(t, err)
	installed, err := s.rowCountersInstalled(ctx)
	require.NoError(t, err)
	require.False(t, installed)
	more, moreEdges := rowCounterFixture("repo/b.go", 5)
	s.AddBatch(more, moreEdges) // uncounted edges: the trigger is gone
	require.NoError(t, s.EnsureRowCounters(ctx))
	requireCountersExact(t, s, 0)

	t.Setenv("GORTEX_SQLITE_ROW_COUNTERS", "0")
	s2, err := openPristine(t, filepath.Join(t.TempDir(), "off.sqlite"))
	require.NoError(t, err)
	defer func() { _ = s2.Close() }()
	s2.AddBatch(nodes, edges)
	require.NoError(t, s2.EnsureRowCounters(ctx))
	require.False(t, s2.RowCountersReady())
	require.Equal(t, 12, s2.NodeCount())
}

// A failed read of the counters turns them off for the moment, not until the store
// is opened again.
func TestRowCounterInstallerChecksCountersAgain(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "on")
	delay, poll := rowCountersInitialDelay, rowCountersPollInterval
	rowCountersInitialDelay, rowCountersPollInterval = time.Millisecond, time.Millisecond
	t.Cleanup(func() { rowCountersInitialDelay, rowCountersPollInterval = delay, poll })
	s, err := Open(filepath.Join(t.TempDir(), "installer.sqlite"))
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	for range 2 {
		require.Eventually(t, s.RowCountersReady, 30*time.Second, time.Millisecond)
		s.rowCountersReady.Store(false)
	}
}

func registerTestAuthorizer(t *testing.T, db *sql.DB, fn func(action sqlite.AuthorizerActionCode, arg1, arg2, dbName, trigger string) sqlite.AuthorizerReturnCode) {
	t.Helper()
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(dc any) error {
		if gc, ok := dc.(*gatedConn); ok {
			dc = gc.inner
		}
		reg, ok := dc.(sqlite.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("missing SQLite authorizer on %T", dc)
		}
		return reg.RegisterAuthorizer(fn)
	}))
	require.NoError(t, conn.Close())
}

// A store whose node and edge counters are already seeded (upgraded from a
// binary without symbol document counters) must seed only
// symbol_fts_generation_counts on its first start, without reading nodes or
// edges, touching generation_row_counts / generation_row_counts_state, or
// recreating the node/edge triggers.
func TestRowCountersUpgradeSeedsOnlyDocumentCounter(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	path := filepath.Join(t.TempDir(), "upgrade.sqlite")
	s, err := openPristine(t, path)
	require.NoError(t, err)
	nodes0, edges0 := rowCounterFixture("repo/a.go", 15)
	s.AddBatch(nodes0, edges0)
	var items0 []graph.SymbolFTSItem
	for _, n := range nodes0[:7] {
		items0 = append(items0, graph.SymbolFTSItem{NodeID: n.ID, Tokens: "tok"})
	}
	require.NoError(t, s.BatchUpsertSymbolFTS(items0))

	gen1 := int64(2)
	nodes1, edges1 := rowCounterFixture("repo/b.go", 9)
	h1 := s.AtGeneration(gen1)
	h1.AddBatch(nodes1, edges1)
	var items1 []graph.SymbolFTSItem
	for _, n := range nodes1[:4] {
		items1 = append(items1, graph.SymbolFTSItem{NodeID: n.ID, Tokens: "tok"})
	}
	require.NoError(t, h1.BatchUpsertSymbolFTS(items1))

	require.NoError(t, s.EnsureRowCounters(t.Context()))
	requireCountersExact(t, s, 0, gen1)

	// Revert the store to the exact state left by a pre-document-counter binary:
	// node/edge counters and symbol FTS revisions are seeded and intact, while
	// symbol_fts_generation_counts, its triggers and its ready mark do not exist.
	revertStoreToPreDocumentCounterState(t, s, false)
	var installedBefore, seededBefore int64
	require.NoError(t, s.db.QueryRow(`SELECT installed_at, seeded_at FROM `+rowCountsState+` WHERE id = 1`).Scan(&installedBefore, &seededBefore))
	require.NoError(t, s.Close())

	reopened, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })

	installed, err := reopened.rowCountersInstalled(t.Context())
	require.NoError(t, err)
	require.False(t, installed)

	assertNoNodeEdgeWork, docReads, docWrites := forbidNodeEdgeCounterWork(t, reopened)
	require.NoError(t, reopened.EnsureRowCounters(t.Context()))
	assertNoNodeEdgeWork()

	require.Positive(t, *docReads, "authorizer must observe the real document count scan")
	require.Positive(t, *docWrites, "authorizer must observe seeding symbol_fts_generation_counts")

	var installedAfter, seededAfter int64
	require.NoError(t, reopened.db.QueryRow(`SELECT installed_at, seeded_at FROM `+rowCountsState+` WHERE id = 1`).Scan(&installedAfter, &seededAfter))
	require.Equal(t, installedBefore, installedAfter, "installed_at must remain untouched")
	require.Equal(t, seededBefore, seededAfter, "seeded_at must remain untouched")
	require.True(t, reopened.RowCountersReady())
	requireCountersExact(t, reopened, 0, gen1)

	// Writes after the partial upgrade seed must keep all three counters exact.
	more, moreEdges := rowCounterFixture("repo/c.go", 4)
	reopened.AddBatch(more, moreEdges)
	require.NoError(t, reopened.UpsertSymbolFTS(more[0].ID, "newdoc"))
	require.NoError(t, reopened.UpsertSymbolFTS(nodes0[0].ID, "replaced"))
	require.NoError(t, reopened.BatchDeleteSymbolFTS([]string{nodes0[1].ID}))
	requireCountersExact(t, reopened, 0, gen1)
	require.NoError(t, reopened.Close())

	// A second start after the upgrade adopts all counters without reading any
	// data table or writing any counter table.
	reopened2, err := Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened2.Close() })
	assertNoWork, docReads2, docWrites2 := forbidNodeEdgeCounterWork(t, reopened2)
	require.NoError(t, reopened2.EnsureRowCounters(t.Context()))
	assertNoWork()
	require.Zero(t, *docReads2)
	require.Zero(t, *docWrites2)
	require.True(t, reopened2.RowCountersReady())
	requireCountersExact(t, reopened2, 0, gen1)
}

func revertStoreToPreDocumentCounterState(t *testing.T, s *Store, dropRevisions bool) {
	t.Helper()
	stmts := []string{
		`DROP TABLE IF EXISTS ` + symbolFTSCountsReady,
		`DROP TABLE IF EXISTS ` + symbolFTSCountsTable,
		`DROP TRIGGER IF EXISTS ` + symbolFTSCountsTable + `_insert`,
		`DROP TRIGGER IF EXISTS ` + symbolFTSCountsTable + `_delete`,
		`DROP TRIGGER IF EXISTS ` + symbolFTSCountsTable + `_move`,
	}
	if dropRevisions {
		stmts = append(stmts,
			`DROP TABLE IF EXISTS `+symbolFTSRevisionsTable,
			`DROP TRIGGER IF EXISTS `+symbolFTSRevisionsTable+`_insert`,
			`DROP TRIGGER IF EXISTS `+symbolFTSRevisionsTable+`_delete`,
			`DROP TRIGGER IF EXISTS `+symbolFTSRevisionsTable+`_update`,
		)
	}
	for _, stmt := range stmts {
		_, err := s.writerDB.ExecContext(t.Context(), stmt)
		require.NoError(t, err)
	}
	s.rowCountersReady.Store(false)
}

func forbidNodeEdgeCounterWork(t *testing.T, s *Store) (check func(), docReads, docWrites *int) {
	t.Helper()
	stopStoreBackgroundReaders(s)
	s.db.SetMaxOpenConns(1)
	s.db.SetMaxIdleConns(1)
	var mu sync.Mutex
	var forbidden []string
	var reads, writes int
	auth := func(action sqlite.AuthorizerActionCode, arg1, arg2, _, _ string) sqlite.AuthorizerReturnCode {
		mu.Lock()
		defer mu.Unlock()
		switch action {
		case sqlite.AuthRead:
			switch arg1 {
			case "nodes", "edges", rowCountsTable:
				forbidden = append(forbidden, fmt.Sprintf("READ %s.%s", arg1, arg2))
			case "symbol_fts_rowid":
				reads++
			}
		case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
			switch arg1 {
			case rowCountsTable, rowCountsState:
				forbidden = append(forbidden, fmt.Sprintf("WRITE(%d) %s", action, arg1))
			case symbolFTSCountsTable:
				writes++
			}
		case sqlite.AuthCreateTrigger, sqlite.AuthDropTrigger:
			if strings.HasPrefix(arg1, rowCountsTable+"_") {
				forbidden = append(forbidden, fmt.Sprintf("TRIGGER(%d) %s", action, arg1))
			}
		}
		return sqlite.AuthorizerOK
	}
	registerTestAuthorizer(t, s.db, auth)
	registerTestAuthorizer(t, s.writerDB, auth)
	cleared := false
	clear := func() {
		if cleared {
			return
		}
		cleared = true
		registerTestAuthorizer(t, s.db, nil)
		registerTestAuthorizer(t, s.writerDB, nil)
	}
	t.Cleanup(clear)
	return func() {
		t.Helper()
		clear()
		mu.Lock()
		defer mu.Unlock()
		require.Empty(t, forbidden, "doc-only seed must not read nodes/edges or touch node/edge counters")
	}, &reads, &writes
}

// Empty store, pre-revisions store, interrupted/retried doc-only seed,
// concurrent writes during doc-only seed, and partial corruption/recovery paths.
func TestRowCountersPartialSeedEdgeCases(t *testing.T) {
	t.Run("empty_store_upgrade", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
		path := filepath.Join(t.TempDir(), "empty-upgrade.sqlite")
		s, err := openPristine(t, path)
		require.NoError(t, err)
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		revertStoreToPreDocumentCounterState(t, s, false)
		require.NoError(t, s.Close())

		reopened, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		assertNoNodeEdgeWork, docReads, _ := forbidNodeEdgeCounterWork(t, reopened)
		require.NoError(t, reopened.EnsureRowCounters(t.Context()))
		assertNoNodeEdgeWork()
		require.Positive(t, *docReads)
		require.True(t, reopened.RowCountersReady())
		requireCountersExact(t, reopened, 0)

		nodes, edges := rowCounterFixture("repo/empty.go", 3)
		reopened.AddBatch(nodes, edges)
		require.NoError(t, reopened.UpsertSymbolFTS(nodes[0].ID, "hello"))
		requireCountersExact(t, reopened, 0)
	})

	t.Run("pre_revisions_upgrade", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
		path := filepath.Join(t.TempDir(), "pre-rev-upgrade.sqlite")
		s, err := openPristine(t, path)
		require.NoError(t, err)
		nodes, edges := rowCounterFixture("repo/r.go", 6)
		s.AddBatch(nodes, edges)
		require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "alpha"))
		require.NoError(t, s.UpsertSymbolFTS(nodes[1].ID, "beta"))
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		revertStoreToPreDocumentCounterState(t, s, true)
		require.NoError(t, s.Close())

		reopened, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		assertNoNodeEdgeWork, docReads, docWrites := forbidNodeEdgeCounterWork(t, reopened)
		require.NoError(t, reopened.EnsureRowCounters(t.Context()))
		assertNoNodeEdgeWork()
		require.Positive(t, *docReads)
		require.Positive(t, *docWrites)
		require.True(t, reopened.RowCountersReady())
		requireCountersExact(t, reopened, 0)
		var rev int64
		require.NoError(t, reopened.db.QueryRow(`SELECT rev FROM `+symbolFTSRevisionsTable+` WHERE view_gen = 0`).Scan(&rev))
		require.Positive(t, rev)
	})

	t.Run("concurrent_writes_during_doc_only_seed", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
		s, err := openPristine(t, filepath.Join(t.TempDir(), "concurrent-doc.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		nodes0, edges0 := rowCounterFixture("repo/a.go", 10)
		s.AddBatch(nodes0, edges0)
		for _, n := range nodes0[:5] {
			require.NoError(t, s.UpsertSymbolFTS(n.ID, "early"))
		}
		const gen1 = int64(3)
		nodes1, edges1 := rowCounterFixture("repo/b.go", 4)
		s.AtGeneration(gen1).AddBatch(nodes1, edges1)
		require.NoError(t, s.AtGeneration(gen1).UpsertSymbolFTS(nodes1[0].ID, "gen1"))
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		revertStoreToPreDocumentCounterState(t, s, false)

		var seededBefore int64
		require.NoError(t, s.db.QueryRow(`SELECT seeded_at FROM `+rowCountsState+` WHERE id = 1`).Scan(&seededBefore))
		late, lateEdges := rowCounterFixture("repo/late.go", 3)
		rowCountersAfterPinHook = func() {
			s.AddBatch(late, lateEdges)
			require.NoError(t, s.UpsertSymbolFTS(nodes0[0].ID, "replaced"))
			require.NoError(t, s.UpsertSymbolFTS(late[0].ID, "newdoc"))
			require.NoError(t, s.BatchDeleteSymbolFTS([]string{nodes0[1].ID}))
			s.writeMu.Lock()
			_, err := s.writerDB.Exec(`UPDATE symbol_fts_rowid SET view_gen = ? WHERE view_gen = 0 AND node_id = ?`, gen1, nodes0[2].ID)
			s.writeMu.Unlock()
			require.NoError(t, err)
		}
		t.Cleanup(func() { rowCountersAfterPinHook = nil })
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		rowCountersAfterPinHook = nil

		var seededAfter int64
		require.NoError(t, s.db.QueryRow(`SELECT seeded_at FROM `+rowCountsState+` WHERE id = 1`).Scan(&seededAfter))
		require.Equal(t, seededBefore, seededAfter)
		requireCountersExact(t, s, 0, gen1)
	})

	t.Run("interrupted_doc_only_seed_preserves_row_counts_and_retries", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
		s, err := openPristine(t, filepath.Join(t.TempDir(), "retry-doc.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		nodes, edges := rowCounterFixture("repo/a.go", 8)
		s.AddBatch(nodes, edges)
		require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "one"))
		require.NoError(t, s.UpsertSymbolFTS(nodes[1].ID, "two"))
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		revertStoreToPreDocumentCounterState(t, s, false)

		ctx, cancel := context.WithCancel(t.Context())
		rowCountersAfterPinHook = cancel
		t.Cleanup(func() { rowCountersAfterPinHook = nil })
		require.ErrorIs(t, s.EnsureRowCounters(ctx), context.Canceled)
		rowCountersAfterPinHook = nil
		require.False(t, s.RowCountersReady())

		// Node/edge seeded state stays intact despite the interrupted doc seed.
		var seeded int
		require.NoError(t, s.db.QueryRow(`SELECT seeded FROM `+rowCountsState+` WHERE id = 1`).Scan(&seeded))
		require.Equal(t, 1, seeded)

		// Writes between the interrupted attempt and retry still maintain node/edge counts.
		more, moreEdges := rowCounterFixture("repo/more.go", 2)
		s.AddBatch(more, moreEdges)
		require.NoError(t, s.UpsertSymbolFTS(more[0].ID, "three"))

		assertNoNodeEdgeWork, docReads, docWrites := forbidNodeEdgeCounterWork(t, s)
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		assertNoNodeEdgeWork()
		require.Positive(t, *docReads)
		require.Positive(t, *docWrites)
		requireCountersExact(t, s, 0)
	})

	t.Run("dropped_counter_tables_reseed_only_missing_set", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
		s, err := openPristine(t, filepath.Join(t.TempDir(), "dropped-tables.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		nodes, edges := rowCounterFixture("repo/a.go", 6)
		s.AddBatch(nodes, edges)
		require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "doc"))
		require.NoError(t, s.EnsureRowCounters(t.Context()))

		// 1. Dropping symbol_fts_generation_counts alone reseeds only docs.
		_, err = s.writerDB.ExecContext(t.Context(), `DROP TABLE `+symbolFTSCountsTable)
		require.NoError(t, err)
		installed, err := s.rowCountersInstalled(t.Context())
		require.NoError(t, err)
		require.False(t, installed)
		assertNoNodeEdgeWork, docReads, docWrites := forbidNodeEdgeCounterWork(t, s)
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		assertNoNodeEdgeWork()
		require.Positive(t, *docReads)
		require.Positive(t, *docWrites)
		requireCountersExact(t, s, 0)

		// 2. Dropping generation_row_counts alone reseeds only nodes and edges
		// without reading symbol_fts_rowid or rewriting symbol_fts_generation_counts.
		_, err = s.writerDB.ExecContext(t.Context(), `DROP TABLE `+rowCountsTable)
		require.NoError(t, err)
		installed, err = s.rowCountersInstalled(t.Context())
		require.NoError(t, err)
		require.False(t, installed)
		var mu sync.Mutex
		var forbiddenDocs []string
		var rowReads int
		auth := func(action sqlite.AuthorizerActionCode, arg1, arg2, _, _ string) sqlite.AuthorizerReturnCode {
			mu.Lock()
			defer mu.Unlock()
			switch action {
			case sqlite.AuthRead:
				switch arg1 {
				case "symbol_fts_rowid", symbolFTSCountsTable:
					forbiddenDocs = append(forbiddenDocs, fmt.Sprintf("READ %s.%s", arg1, arg2))
				case "nodes", "edges":
					rowReads++
				}
			case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
				if arg1 == symbolFTSCountsTable {
					forbiddenDocs = append(forbiddenDocs, fmt.Sprintf("WRITE(%d) %s", action, arg1))
				}
			case sqlite.AuthCreateTrigger, sqlite.AuthDropTrigger:
				if strings.HasPrefix(arg1, symbolFTSCountsTable+"_") {
					forbiddenDocs = append(forbiddenDocs, fmt.Sprintf("TRIGGER(%d) %s", action, arg1))
				}
			}
			return sqlite.AuthorizerOK
		}
		registerTestAuthorizer(t, s.db, auth)
		registerTestAuthorizer(t, s.writerDB, auth)
		clearAuth := func() {
			registerTestAuthorizer(t, s.db, nil)
			registerTestAuthorizer(t, s.writerDB, nil)
		}
		t.Cleanup(clearAuth)
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		clearAuth()
		require.Positive(t, rowReads)
		require.Empty(t, forbiddenDocs)
		requireCountersExact(t, s, 0)

		// 3. Dropping only a revision trigger restores revisions without
		// touching either counter table or recounting nodes/edges.
		var revBefore int64
		require.NoError(t, s.db.QueryRow(`SELECT rev FROM `+symbolFTSRevisionsTable+` WHERE view_gen = 0`).Scan(&revBefore))
		_, err = s.writerDB.ExecContext(t.Context(), `DROP TRIGGER `+symbolFTSRevisionsTable+`_update`)
		require.NoError(t, err)
		installed, err = s.rowCountersInstalled(t.Context())
		require.NoError(t, err)
		require.False(t, installed)
		assertNoNodeEdgeWork, _, docWrites = forbidNodeEdgeCounterWork(t, s)
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		assertNoNodeEdgeWork()
		require.Zero(t, *docWrites)
		var revAfter int64
		require.NoError(t, s.db.QueryRow(`SELECT rev FROM `+symbolFTSRevisionsTable+` WHERE view_gen = 0`).Scan(&revAfter))
		require.Greater(t, revAfter, revBefore)
		requireCountersExact(t, s, 0)
	})

	t.Run("fts_rowid_unique_conflict_repaired_by_exact_check", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
		s, err := openPristine(t, filepath.Join(t.TempDir(), "fts-rowid-conflict.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		nodes, edges := rowCounterFixture("repo/a.go", 3)
		s.AddBatch(nodes, edges)
		require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "first"))
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		requireCountersExact(t, s, 0)

		var rowid int64
		require.NoError(t, s.db.QueryRow(`SELECT fts_rowid FROM symbol_fts_rowid WHERE view_gen = 0 AND node_id = ?`, nodes[0].ID).Scan(&rowid))
		// Replacing via the unique fts_rowid index with a different node_id
		// skips the delete trigger in SQLite, leaving docs drifted by +1 until
		// CheckRowCounters repairs it.
		s.writeMu.Lock()
		_, err = s.writerDB.Exec(`INSERT OR REPLACE INTO symbol_fts_rowid(view_gen, node_id, repo_prefix, fts_rowid) VALUES (0, ?, 'repo', ?)`, nodes[1].ID, rowid)
		s.writeMu.Unlock()
		require.NoError(t, err)

		check, err := s.CheckRowCounters(t.Context(), false)
		require.NoError(t, err)
		require.Len(t, check.Drift, 1)
		require.Equal(t, int64(2), check.Drift[0].CounterDocs)
		require.Equal(t, int64(1), check.Drift[0].ExactDocs)

		check, err = s.CheckRowCounters(t.Context(), true)
		require.NoError(t, err)
		require.True(t, check.Repaired)
		requireCountersExact(t, s, 0)
	})

	t.Run("doc_only_seed_bulk_window_defers_and_retries", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
		s, err := openPristine(t, filepath.Join(t.TempDir(), "bulk-doc.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		nodes, edges := rowCounterFixture("repo/a.go", 8)
		s.AddBatch(nodes, edges)
		require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "base"))
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		revertStoreToPreDocumentCounterState(t, s, false)

		const gen = int64(22)
		rowCountersAfterPinHook = func() {
			engaged, err := s.BeginGenerationBulkLoad(gen)
			require.NoError(t, err)
			require.True(t, engaged)
			wn, we := rowCounterFixture("repo/w.go", 4)
			require.NoError(t, s.AtGeneration(gen).AddBatchChecked(wn, we))
			require.NoError(t, s.AtGeneration(gen).UpsertSymbolFTS(wn[0].ID, "bulk"))
		}
		t.Cleanup(func() { rowCountersAfterPinHook = nil })
		err = returnsWithin(t, 3*time.Second, "EnsureRowCounters", func() error { return s.EnsureRowCounters(t.Context()) })
		rowCountersAfterPinHook = nil
		require.ErrorIs(t, err, errRowCountersBulkWindow)
		require.False(t, s.RowCountersReady())
		require.NoError(t, returnsWithin(t, 3*time.Second, "EndGenerationBulkLoadFor", func() error {
			return s.EndGenerationBulkLoadFor(gen)
		}))

		assertNoNodeEdgeWork, docReads, docWrites := forbidNodeEdgeCounterWork(t, s)
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		assertNoNodeEdgeWork()
		require.Positive(t, *docReads)
		require.Positive(t, *docWrites)
		requireCountersExact(t, s, 0, gen)
	})

	t.Run("doc_only_seed_storage_failure_retries_cleanly", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
		s, err := openPristine(t, filepath.Join(t.TempDir(), "fail-doc.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		nodes, edges := rowCounterFixture("repo/a.go", 5)
		s.AddBatch(nodes, edges)
		require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "doc"))
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		revertStoreToPreDocumentCounterState(t, s, false)

		rowCountersAfterPinHook = func() {
			_, err := s.writerDB.ExecContext(t.Context(), `CREATE TRIGGER test_fail_doc_counter_seed
				BEFORE INSERT ON `+symbolFTSCountsTable+`
				BEGIN SELECT RAISE(ABORT, 'fixture doc counter seed failure'); END`)
			require.NoError(t, err)
		}
		t.Cleanup(func() { rowCountersAfterPinHook = nil })
		require.ErrorContains(t, s.EnsureRowCounters(t.Context()), "fixture doc counter seed failure")
		rowCountersAfterPinHook = nil
		require.False(t, s.RowCountersReady())
		var seeded int
		require.NoError(t, s.db.QueryRow(`SELECT seeded FROM `+rowCountsState+` WHERE id = 1`).Scan(&seeded))
		require.Equal(t, 1, seeded)

		_, err = s.writerDB.ExecContext(t.Context(), `DROP TRIGGER test_fail_doc_counter_seed`)
		require.NoError(t, err)
		assertNoNodeEdgeWork, docReads, docWrites := forbidNodeEdgeCounterWork(t, s)
		require.NoError(t, s.EnsureRowCounters(t.Context()))
		assertNoNodeEdgeWork()
		require.Positive(t, *docReads)
		require.Positive(t, *docWrites)
		requireCountersExact(t, s, 0)
	})
}
