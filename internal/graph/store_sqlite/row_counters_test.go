package store_sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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

// A store seeded by a binary without the document counts seeds only those, also
// after an interrupted attempt; the node and edge counters are not written.
func TestRowCountersSeedOnlyMissingDocumentCounts(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "0")
	path := filepath.Join(t.TempDir(), "older.sqlite")
	s, err := openPristine(t, path)
	require.NoError(t, err)
	nodes, edges := rowCounterFixture("repo/a.go", 20)
	var items []graph.SymbolFTSItem
	for _, n := range nodes {
		items = append(items, graph.SymbolFTSItem{NodeID: n.ID, Tokens: "tokens"})
	}
	s.AddBatch(nodes, edges)
	require.NoError(t, s.BatchUpsertSymbolFTS(items[:12]))
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	exec := func(statements ...string) {
		t.Helper()
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		for _, statement := range statements {
			_, err := s.writerDB.ExecContext(t.Context(), statement)
			require.NoError(t, err, statement)
		}
	}
	// What the older binary leaves: no document counts, triggers or ready mark.
	exec(`DROP TRIGGER `+symbolFTSCountsTable+`_insert`, `DROP TRIGGER `+symbolFTSCountsTable+`_delete`,
		`DROP TRIGGER `+symbolFTSCountsTable+`_move`, `DROP TABLE `+symbolFTSCountsTable, `DROP TABLE `+symbolFTSCountsReady)
	require.NoError(t, s.Close())
	s, err = Open(path)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	var drop []string
	for _, table := range []string{rowCountsTable, rowCountsState} {
		for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
			name := "test_refuse_" + table + "_" + event
			exec(`CREATE TRIGGER ` + name + ` BEFORE ` + event + ` ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'node and edge counters written'); END`)
			drop = append(drop, `DROP TRIGGER `+name)
		}
	}
	t.Cleanup(func() { rowCountersAfterPinHook = nil })

	interrupted, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	rowCountersAfterPinHook = interrupt
	require.ErrorIs(t, s.EnsureRowCounters(interrupted), context.Canceled)
	require.False(t, s.RowCountersReady())

	// Documents written while the seed counts: 2 replaced, 3 new.
	rowCountersAfterPinHook = func() { require.NoError(t, s.BatchUpsertSymbolFTS(items[10:15])) }
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	require.True(t, s.RowCountersReady())
	exec(drop...)
	requireCountersExact(t, s, 0)
	require.Equal(t, 20, s.NodeCount())
	docs, err := s.SymbolFTSCount()
	require.NoError(t, err)
	require.Equal(t, 15, docs)
}

// A converted edges table has lost its triggers, so the kept node and edge
// counts can be stale although they are marked as seeded: count everything.
func TestRowCountersCountAgainWithoutAnEdgeTrigger(t *testing.T) {
	for _, tc := range []struct{ name, setup string }{
		{"missing", ""},
		{"renamed-table", "CREATE TABLE old_edges (view_gen INTEGER); CREATE TRIGGER generation_row_counts_edges_insert AFTER INSERT ON old_edges BEGIN SELECT 1; END"},
		{"nodes", "CREATE TRIGGER generation_row_counts_edges_insert AFTER INSERT ON nodes BEGIN SELECT 1; END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEdgeCounterReopen(t, tc.setup)
		})
	}
}

func testEdgeCounterReopen(t *testing.T, setup string) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "0")
	path := filepath.Join(t.TempDir(), "converted.sqlite")
	s, err := openPristine(t, path)
	require.NoError(t, err)
	nodes, edges := rowCounterFixture("repo/a.go", 20)
	s.AddBatch(nodes, edges)
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	requireCountersExact(t, s, 0)

	s.writeMu.Lock()
	_, err = s.writerDB.ExecContext(t.Context(), `DROP TRIGGER `+rowCountsTable+`_edges_insert`)
	if err == nil && setup != "" {
		_, err = s.writerDB.ExecContext(t.Context(), setup)
	}
	s.writeMu.Unlock()
	require.NoError(t, err)
	// These edges are not counted.
	moreNodes, moreEdges := rowCounterFixture("repo/b.go", 5)
	s.AddBatch(moreNodes, moreEdges)
	var seeded, kept, actual int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT seeded FROM `+rowCountsState+` WHERE id = 1`).Scan(&seeded))
	require.Equal(t, 1, seeded)
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT edges FROM `+rowCountsTable+` WHERE view_gen = 0`).Scan(&kept))
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM edges WHERE view_gen = 0`).Scan(&actual))
	require.Less(t, kept, actual)
	require.NoError(t, s.Close())

	s, err = Open(path)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	require.True(t, s.RowCountersReady())
	requireCountersExact(t, s, 0)
	require.Equal(t, actual, s.EdgeCount())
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
