package store_sqlite

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A chunk of isolated conversions plus one same-key payload refresh used to
// run entirely through the simulator. The split writes the conversions in
// place and leaves only the refresh to the simulator.
func TestReindexSplitMixedChunk(t *testing.T) {
	store := openReindexReceiptTestStore(t)
	const conversions = 8
	seed := make([]*graph.Edge, 0, conversions+1)
	batch := make([]graph.EdgeReindex, 0, conversions+1)
	newKeys := make([]sqliteReindexKey, 0, conversions)
	for i := 0; i < conversions; i++ {
		from := fmt.Sprintf("repo/caller-%02d.go::Caller", i)
		oldTo := fmt.Sprintf("%sTarget%02d", graph.UnresolvedMarker, i)
		edge := &graph.Edge{From: from, To: oldTo, Kind: graph.EdgeCalls, FilePath: "repo/callers.go", Line: i + 1}
		seed = append(seed, edge)
		converted := &graph.Edge{
			From: from, To: fmt.Sprintf("repo/target-%02d.go::Target", i), Kind: graph.EdgeCalls,
			FilePath: "repo/callers.go", Line: i + 1, Origin: "resolved",
		}
		batch = append(batch, graph.EdgeReindex{OldTo: oldTo, Edge: converted})
		newKeys = append(newKeys, sqliteReindexNewKey(converted))
	}
	refreshed := &graph.Edge{
		From: "repo/refresh.go::R", To: "repo/target.go::T", Kind: graph.EdgeCalls,
		FilePath: "repo/refresh.go", Line: 5, Origin: "old",
	}
	seed = append(seed, refreshed)
	store.AddBatch(nil, seed)
	beforeIDs := make([]int64, conversions)
	for i, edge := range seed[:conversions] {
		beforeIDs[i] = reindexStoredEdgeID(t, store, sqliteReindexNewKey(edge))
	}
	payload := *refreshed
	payload.Origin = "refreshed"
	batch = append(batch, graph.EdgeReindex{
		Edge: &payload, OldTo: refreshed.To, RefreshIdentity: true,
		OldFilePath: refreshed.FilePath, OldLine: refreshed.Line,
	})

	stats, err := store.reindexEdgesSetOriented(batch)
	require.NoError(t, err)
	assert.Equal(t, conversions, stats.updatedRows, "isolated conversions update in place beside a non-conversion row")
	assert.Zero(t, stats.refreshUpdatedRows, "a same-key refresh is never isolated")
	assert.Equal(t, 1, stats.fastPath)
	assert.Equal(t, 1, stats.genericFallback)
	assert.Zero(t, stats.receiptFallback)
	assert.Equal(t, 1, stats.selectStatements, "only the refresh is read back")
	assert.Equal(t, 1, stats.deletedRows)
	assert.Equal(t, 1, stats.insertedRows)
	for i, key := range newKeys {
		assert.Equal(t, beforeIDs[i], reindexStoredEdgeID(t, store, key), "conversion %d must keep its row id", i)
	}
	out := store.GetOutEdges(refreshed.From)
	require.Len(t, out, 1)
	assert.Equal(t, "refreshed", out[0].Origin)
}

func TestReindexRefreshIdentityUpdatePath(t *testing.T) {
	base := func() *graph.Edge {
		return &graph.Edge{
			From: "repo/a.go::A", To: "repo/b.go::B", Kind: graph.EdgeCalls,
			FilePath: "repo/a.go", Line: 10, Confidence: 0.5, Origin: "old", Tier: "syntax",
			Meta: map[string]any{"keep": "old"},
		}
	}
	refreshTo := func(old, updated *graph.Edge) graph.EdgeReindex {
		return graph.EdgeReindex{
			Edge: updated, OldFrom: old.From, OldTo: old.To, OldKind: old.Kind,
			RefreshIdentity: true, OldFilePath: old.FilePath, OldLine: old.Line,
		}
	}
	movedFrom := func(old *graph.Edge, change func(*graph.Edge)) *graph.Edge {
		updated := *old
		updated.Confidence = 0.75
		updated.Origin = "moved"
		updated.Tier = "semantic"
		updated.Meta = map[string]any{"keep": "new"}
		change(&updated)
		return &updated
	}

	shapes := []struct {
		name   string
		change func(*graph.Edge)
		d      uint8
	}{
		{"from_id", func(e *graph.Edge) { e.From = "repo/a.go::A2" }, sqliteRebindFromID},
		{"to_id", func(e *graph.Edge) { e.To = "repo/c.go::C" }, sqliteRebindToID},
		{"kind", func(e *graph.Edge) { e.Kind = graph.EdgeReferences }, sqliteRebindKind},
		{"file_path", func(e *graph.Edge) { e.FilePath = "repo/a2.go" }, sqliteRebindFilePath},
		{"line", func(e *graph.Edge) { e.Line = 11 }, sqliteRebindLine},
		{"file_path_line", func(e *graph.Edge) { e.FilePath, e.Line = "repo/a2.go", 3 }, sqliteRebindFilePath | sqliteRebindLine},
		{"from_id_line", func(e *graph.Edge) { e.From, e.Line = "repo/a.go::A2", 12 }, sqliteRebindFromID | sqliteRebindLine},
		{"all", func(e *graph.Edge) {
			e.From, e.To, e.Kind, e.FilePath, e.Line = "repo/z.go::Z", "repo/y.go::Y", graph.EdgeReferences, "repo/z.go", 99
		}, sqliteRebindAllColumns},
	}
	for _, tc := range shapes {
		t.Run(tc.name, func(t *testing.T) {
			store := openReindexReceiptTestStore(t)
			old := base()
			store.AddBatch(nil, []*graph.Edge{old})
			beforeID := reindexStoredEdgeID(t, store, sqliteReindexNewKey(old))
			updated := movedFrom(old, tc.change)
			require.Equal(t, tc.d, sqliteRebindChangedColumns(sqliteReindexNewKey(old), sqliteReindexNewKey(updated)))

			stats, err := store.reindexEdgesSetOriented([]graph.EdgeReindex{refreshTo(old, updated)})
			require.NoError(t, err)
			assert.Zero(t, stats.selectStatements, "an isolated refresh is not read back")
			assert.Equal(t, 1, stats.updateStatements)
			assert.Equal(t, 1, stats.updatedRows)
			assert.Equal(t, 1, stats.refreshUpdatedRows)
			assert.Zero(t, stats.deleteStatements)
			assert.Zero(t, stats.insertStatements)
			assert.Equal(t, 1, stats.fastPath)
			assert.Zero(t, stats.genericFallback)

			assert.Equal(t, beforeID, reindexStoredEdgeID(t, store, sqliteReindexNewKey(updated)), "the move keeps the row id")
			assert.Equal(t, 1, store.EdgeCount())
			out := store.GetOutEdges(updated.From)
			require.Len(t, out, 1)
			got := out[0]
			assert.Equal(t, updated.To, got.To)
			assert.Equal(t, updated.Kind, got.Kind)
			assert.Equal(t, updated.FilePath, got.FilePath)
			assert.Equal(t, updated.Line, got.Line)
			assert.Equal(t, 0.75, got.Confidence)
			assert.Equal(t, "moved", got.Origin)
			assert.Equal(t, "semantic", got.Tier)
			assert.Equal(t, "new", got.Meta["keep"])
		})
	}

	t.Run("stationary_destination", func(t *testing.T) {
		run := func(store *Store) sqliteReindexSetStats {
			old := base()
			occupant := base()
			occupant.Line, occupant.Origin = 11, "occupant"
			store.AddBatch(nil, []*graph.Edge{old, occupant})
			stats, err := store.reindexEdgesSetOriented([]graph.EdgeReindex{
				refreshTo(old, movedFrom(old, func(e *graph.Edge) { e.Line = 11 })),
			})
			require.NoError(t, err)
			return stats
		}
		onStore := openReindexReceiptTestStore(t)
		stats := run(onStore)
		assert.Equal(t, 1, stats.updateStatements)
		assert.Zero(t, stats.updatedRows, "the occupied destination ignores the move")
		assert.Equal(t, 1, stats.deletedRows, "the repair removes the moving source")
		assert.Zero(t, stats.insertedRows, "the stationary destination keeps its payload")
		out := onStore.GetOutEdges("repo/a.go::A")
		require.Len(t, out, 1)
		assert.Equal(t, 11, out[0].Line)
		assert.Equal(t, "occupant", out[0].Origin)

		offStore := openReindexReceiptTestStore(t)
		reindexSwitchOff(t, &reindexRefreshUpdateOff)
		run(offStore)
		assert.Equal(t, reindexTableDump(t, offStore, "edges", reindexDumpSkipID), reindexTableDump(t, onStore, "edges", reindexDumpSkipID))
	})

	t.Run("missing_source", func(t *testing.T) {
		store := openReindexReceiptTestStore(t)
		old := base()
		stats, err := store.reindexEdgesSetOriented([]graph.EdgeReindex{
			refreshTo(old, movedFrom(old, func(e *graph.Edge) { e.Line = 11 })),
		})
		require.NoError(t, err)
		assert.Equal(t, 1, stats.updateStatements)
		assert.Zero(t, stats.updatedRows)
		assert.Zero(t, stats.deletedRows)
		assert.Equal(t, 1, stats.insertedRows, "the repair inserts the missing destination")
		out := store.GetOutEdges("repo/a.go::A")
		require.Len(t, out, 1)
		assert.Equal(t, 11, out[0].Line)
		assert.Equal(t, "moved", out[0].Origin)
	})

	t.Run("receipt_keeps_unresolved_target_generic", func(t *testing.T) {
		unresolved := graph.UnresolvedMarker + "B"
		run := func(store *Store) (sqliteReindexSetStats, graph.MutationReceipt) {
			old := base()
			other := base()
			other.From, other.Line = "repo/a.go::Other", 20
			store.AddBatch(nil, []*graph.Edge{old, other})
			token := store.BeginMutationReceipt()
			stats, err := store.reindexEdgesSetOriented([]graph.EdgeReindex{
				refreshTo(old, movedFrom(old, func(e *graph.Edge) { e.To, e.Line = unresolved, 12 })),
				refreshTo(other, movedFrom(other, func(e *graph.Edge) { e.Line = 21 })),
			})
			require.NoError(t, err)
			return stats, store.EndMutationReceipt(token)
		}
		onStore := openReindexReceiptTestStore(t)
		stats, receipt := run(onStore)
		assert.Equal(t, 1, stats.refreshUpdatedRows, "the resolved move still updates in place")
		assert.Equal(t, 1, stats.receiptFallback)
		assert.Zero(t, stats.genericFallback)
		assert.Equal(t, 1, stats.deletedRows)
		assert.Equal(t, 1, stats.insertedRows, "the unresolved move is inserted by the simulator")
		assert.True(t, receipt.Complete)
		assert.True(t, receipt.ResolutionRelevant)
		assert.Equal(t, []string{unresolved}, receipt.TargetIDs)

		offStore := openReindexReceiptTestStore(t)
		reindexSwitchOff(t, &reindexRefreshUpdateOff)
		offStats, offReceipt := run(offStore)
		assert.Zero(t, offStats.refreshUpdatedRows)
		assert.Equal(t, offReceipt, receipt, "the receipt lists exactly the simulator's inserts")
		assert.Equal(t, reindexTableDump(t, offStore, "edges", reindexDumpSkipID), reindexTableDump(t, onStore, "edges", reindexDumpSkipID))
	})

	t.Run("set_list_names_only_changed_key_columns", func(t *testing.T) {
		payload := []string{
			"confidence", "confidence_label", "origin", "tier", "cross_repo",
			"meta", "resolve_terminal", "resolve_terminal_reason", "semantic_source",
		}
		pinned := map[uint8][]string{
			sqliteRebindLine:                        {"line"},
			sqliteRebindToID:                        {"to_id"},
			sqliteRebindFromID:                      {"from_id"},
			sqliteRebindKind:                        {"kind"},
			sqliteRebindFilePath | sqliteRebindLine: {"file_path", "line"},
			sqliteRebindFromID | sqliteRebindLine:   {"from_id", "line"},
			sqliteRebindAllColumns:                  {"from_id", "to_id", "kind", "file_path", "line"},
		}
		for d, keys := range pinned {
			assert.Equal(t, append(append([]string(nil), keys...), payload...), sqliteRefreshRebindSetColumns(d), "shape %05b", d)
		}
		keyNames := []string{"from_id", "to_id", "kind", "file_path", "line"}
		for d := uint8(1); d <= sqliteRebindAllColumns; d++ {
			apply := sqliteRefreshRebindApplySQL(d)
			start := strings.Index(apply, "SET (")
			end := strings.Index(apply, ") = (")
			require.True(t, start >= 0 && end > start, "shape %05b: %s", d, apply)
			set := strings.Split(apply[start+len("SET ("):end], ", ")
			want := make([]string, 0, len(keyNames)+len(payload))
			for i, name := range keyNames {
				if d&(1<<i) != 0 {
					want = append(want, name)
				}
			}
			want = append(want, payload...)
			assert.Equal(t, want, set, "shape %05b", d)
			assert.Contains(t, sqliteRefreshRebindStageSQL(d), "INDEXED BY sqlite_autoindex_edges_1")
		}
	})
}

// The in-place rebind changes no stored content: with the rebind UPDATE on and
// forced off, a randomized corpus leaves identical edges (rowid aside),
// identical nodes and identical receipts after every batch.
func TestReindexUpdatePathStoredOutputUnchanged(t *testing.T) {
	corpus := newReindexCorpus(0x5eed0001, 24, 40, reindexCorpusWeights{
		isolatedRefresh: 40, chain: 5, swap: 4, converge: 4, duplicate: 3, sameKey: 4,
		forward: 4, reverse: 3, badUTF8: 3, infConfidence: 2, nilEdge: 2,
	}, false)
	_, _, onStats := compareReindexPaths(t, corpus, &reindexRefreshUpdateOff)
	assert.Positive(t, onStats.refreshUpdatedRows, "the corpus must exercise the rebind UPDATE")
}

// The mixed-chunk split changes no stored content: with the split on and
// forced off (the whole-chunk choice), a randomized corpus covering every
// entry shape leaves identical edges, nodes and receipts, and errors in the
// same batches.
func TestReindexChunkSplitStoredOutputUnchanged(t *testing.T) {
	corpus := newReindexCorpus(0x5eed0002, 30, 48, reindexCorpusWeights{
		isolatedRefresh: 20, chain: 5, swap: 4, converge: 4, duplicate: 3, sameKey: 5,
		forward: 10, reverse: 8, toOnly: 4, kindChange: 3, badUTF8: 2, infConfidence: 1, nilEdge: 2,
	}, true)
	_, _, onStats := compareReindexPaths(t, corpus, &reindexMixedChunkSplitOff)
	assert.Positive(t, onStats.refreshUpdatedRows, "the corpus must exercise the rebind UPDATE")
	assert.Positive(t, onStats.updatedRows-onStats.refreshUpdatedRows, "the corpus must exercise split conversions")
}

// An UPDATE keeps a moved edge's rowid while DELETE+INSERT takes a new one, so
// reads that enumerate in rowid order can return the same edges in another
// order depending on the path. The edges each read returns must be identical
// once order-normalized; the raw order difference is logged, not asserted.
func TestReindexRebindUserVisibleReadsUnchanged(t *testing.T) {
	const (
		hub     = "repo/hub.go::Hub"
		callers = 40
	)
	nodes := []*graph.Node{{ID: hub, Kind: graph.KindFunction, Name: "Hub", FilePath: "repo/hub.go", RepoPrefix: "repo"}}
	seed := make([]*graph.Edge, 0, callers)
	batch := make([]graph.EdgeReindex, 0, callers/2)
	fromIDs := make([]string, 0, callers)
	for i := 0; i < callers; i++ {
		from := fmt.Sprintf("repo/c%02d.go::Caller%02d", i, i)
		file := fmt.Sprintf("repo/c%02d.go", i)
		fromIDs = append(fromIDs, from)
		nodes = append(nodes, &graph.Node{
			ID: from, Kind: graph.KindFunction, Name: fmt.Sprintf("Caller%02d", i), FilePath: file, RepoPrefix: "repo",
		})
		stored := &graph.Edge{From: from, To: hub, Kind: graph.EdgeCalls, FilePath: file, Line: 10, Confidence: 1, Origin: "parser"}
		seed = append(seed, stored)
		if i%2 == 0 {
			// An edit above every other call site shifts it down one line.
			moved := *stored
			moved.Line = 11
			batch = append(batch, graph.EdgeReindex{
				Edge: &moved, OldFrom: from, OldTo: hub, RefreshIdentity: true, OldFilePath: file, OldLine: 10,
			})
		}
	}
	corpus := reindexCorpus{nodes: nodes, seed: seed, batches: [][]graph.EdgeReindex{batch}}
	onStore, offStore, onStats := compareReindexPaths(t, corpus, &reindexMixedChunkSplitOff)
	require.Equal(t, callers/2, onStats.refreshUpdatedRows, "every shifted call site moves in place")

	render := func(edges []*graph.Edge) []string {
		out := make([]string, 0, len(edges))
		for _, e := range edges {
			out = append(out, fmt.Sprintf("%s|%s|%s|%s|%d|%v|%s|%s|%s|%t|%v",
				e.From, e.To, e.Kind, e.FilePath, e.Line, e.Confidence, e.ConfidenceLabel, e.Origin, e.Tier, e.CrossRepo, e.Meta))
		}
		return out
	}
	sorted := func(edges []*graph.Edge) []string {
		out := render(edges)
		sort.Strings(out)
		return out
	}

	assert.Equal(t, sorted(offStore.GetInEdges(hub)), sorted(onStore.GetInEdges(hub)))
	assert.Equal(t, sorted(offStore.AllEdges()), sorted(onStore.AllEdges()))
	for _, from := range fromIDs {
		assert.Equal(t, sorted(offStore.GetOutEdges(from)), sorted(onStore.GetOutEdges(from)), from)
	}
	onRaw, offRaw := render(onStore.GetInEdges(hub)), render(offStore.GetInEdges(hub))
	if !assert.ObjectsAreEqual(offRaw, onRaw) {
		t.Logf("GetInEdges enumerates the same %d edges in a path-dependent order (rowid order is storage-only)", len(onRaw))
	}
}

// --- shared harness ---------------------------------------------------------

var reindexDumpSkipID = map[string]bool{"id": true}

// reindexSwitchOff turns a test-only path switch off for the rest of the test.
func reindexSwitchOff(t *testing.T, sw *atomic.Bool) {
	t.Helper()
	sw.Store(true)
	t.Cleanup(func() { sw.Store(false) })
}

// reindexTableDump renders every row of table as its quoted columns, minus
// skip, sorted, so two stores compare by content regardless of rowids.
func reindexTableDump(t *testing.T, store *Store, table string, skip map[string]bool) []string {
	t.Helper()
	rows, err := store.db.Query(`SELECT name FROM pragma_table_info('` + table + `') ORDER BY cid`)
	require.NoError(t, err)
	var columns []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		if !skip[name] {
			columns = append(columns, "quote("+name+")")
		}
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.NotEmpty(t, columns)

	rows, err = store.db.Query(`SELECT ` + strings.Join(columns, ` || '|' || `) + ` FROM ` + table)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		out = append(out, line)
	}
	require.NoError(t, rows.Err())
	sort.Strings(out)
	return out
}

type reindexCorpus struct {
	nodes   []*graph.Node
	seed    []*graph.Edge
	batches [][]graph.EdgeReindex
}

// compareReindexPaths seeds two stores identically and applies every batch to
// both, the first with the paths under test on and the second with sw forced
// off. Odd batches run inside a mutation receipt. After each batch the error
// outcome, the receipt and the order-normalized edge table (rowid aside) must
// match; the node tables must match at the end. It returns both stores and the
// first store's accumulated stats.
func compareReindexPaths(t *testing.T, corpus reindexCorpus, sw *atomic.Bool) (onStore, offStore *Store, onStats sqliteReindexSetStats) {
	t.Helper()
	t.Cleanup(func() { sw.Store(false) })
	onStore, offStore = openReindexReceiptTestStore(t), openReindexReceiptTestStore(t)
	for _, store := range []*Store{onStore, offStore} {
		store.AddBatch(cloneReindexCorpusNodes(corpus.nodes), cloneReindexCorpusEdges(corpus.seed))
	}
	require.Equal(t, reindexTableDump(t, offStore, "edges", reindexDumpSkipID), reindexTableDump(t, onStore, "edges", reindexDumpSkipID))

	apply := func(store *Store, batch []graph.EdgeReindex, withReceipt, off bool) (sqliteReindexSetStats, graph.MutationReceipt, error) {
		sw.Store(off)
		defer sw.Store(false)
		var token graph.MutationReceiptToken
		if withReceipt {
			token = store.BeginMutationReceipt()
		}
		stats, err := store.reindexEdgesSetOriented(cloneReindexCorpusBatch(batch))
		var receipt graph.MutationReceipt
		if withReceipt {
			receipt = store.EndMutationReceipt(token)
		}
		return stats, receipt, err
	}
	for i, batch := range corpus.batches {
		withReceipt := i%2 == 1
		stats, onReceipt, onErr := apply(onStore, batch, withReceipt, false)
		onStats.add(stats)
		_, offReceipt, offErr := apply(offStore, batch, withReceipt, true)
		require.Equal(t, offErr != nil, onErr != nil, "batch %d: on error %v, off error %v", i, onErr, offErr)
		require.Equal(t, offReceipt, onReceipt, "batch %d receipt", i)
		require.Equal(t,
			reindexTableDump(t, offStore, "edges", reindexDumpSkipID),
			reindexTableDump(t, onStore, "edges", reindexDumpSkipID),
			"batch %d stored edges", i)
	}
	require.Equal(t, reindexTableDump(t, offStore, "nodes", nil), reindexTableDump(t, onStore, "nodes", nil))
	return onStore, offStore, onStats
}

func cloneReindexCorpusNodes(nodes []*graph.Node) []*graph.Node {
	out := make([]*graph.Node, len(nodes))
	for i, node := range nodes {
		copied := *node
		out[i] = &copied
	}
	return out
}

func cloneReindexCorpusEdges(edges []*graph.Edge) []*graph.Edge {
	out := make([]*graph.Edge, len(edges))
	for i, edge := range edges {
		copied := *edge
		out[i] = &copied
	}
	return out
}

func cloneReindexCorpusBatch(batch []graph.EdgeReindex) []graph.EdgeReindex {
	out := make([]graph.EdgeReindex, len(batch))
	for i, entry := range batch {
		out[i] = entry
		if entry.Edge != nil {
			copied := *entry.Edge
			out[i].Edge = &copied
		}
	}
	return out
}

// --- randomized corpus ------------------------------------------------------

var (
	reindexCorpusFroms = []string{
		"repo/a.go::F0", "repo/a.go::F1", "repo/a.go::F2", "repo/a.go::F3", "repo/a.go::F4", "repo/a.go::F5",
	}
	// The first four targets are resolved, the last four unresolved.
	reindexCorpusTos = []string{
		"repo/t.go::T0", "repo/t.go::T1", "repo/t.go::T2", "repo/t.go::T3",
		graph.UnresolvedMarker + "U0", graph.UnresolvedMarker + "U1",
		graph.UnresolvedMarker + "U2", graph.UnresolvedMarker + "U3",
	}
	reindexCorpusFiles       = []string{"repo/a.go", "repo/b.go", ""}
	reindexCorpusConfidences = []float64{0, 0.25, 0.5, 0.75, 0.9, 1}
)

type reindexCorpusKey struct {
	from, to string
	kind     graph.EdgeKind
	file     string
	line     int
}

type reindexCorpusWeights struct {
	isolatedRefresh, chain, swap, converge, duplicate, sameKey int
	forward, reverse, toOnly, kindChange                       int
	badUTF8, infConfidence, nilEdge                            int
}

type reindexCorpusGen struct {
	rng     *rand.Rand
	seed    []reindexCorpusKey
	payload int
}

// newReindexCorpus builds a deterministic corpus: 400 stored edges over a
// small identity universe, then batches whose entries are drawn by weight.
// Old identities come from the stored set three times in four, so moves meet
// stored sources, missing sources and occupied destinations. With nanBatch, a
// final batch carries a NaN confidence, which SQLite cannot store; both paths
// must fail it the same way.
func newReindexCorpus(seed uint64, batches, entries int, w reindexCorpusWeights, nanBatch bool) reindexCorpus {
	g := &reindexCorpusGen{rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
	var corpus reindexCorpus
	for _, from := range reindexCorpusFroms {
		corpus.nodes = append(corpus.nodes, &graph.Node{
			ID: from, Kind: graph.KindFunction, Name: from[strings.LastIndex(from, ":")+1:],
			FilePath: "repo/a.go", RepoPrefix: "repo",
		})
	}
	seen := make(map[reindexCorpusKey]bool)
	for len(g.seed) < 400 {
		key := g.key()
		if seen[key] {
			continue
		}
		seen[key] = true
		g.seed = append(g.seed, key)
		corpus.seed = append(corpus.seed, g.edge(key))
	}
	for b := 0; b < batches; b++ {
		batch := make([]graph.EdgeReindex, 0, entries+2)
		for len(batch) < entries {
			batch = append(batch, g.entry(w)...)
		}
		corpus.batches = append(corpus.batches, batch)
	}
	if nanBatch {
		first, second, third := g.seed[0], g.seed[1], g.seed[2]
		poisoned := g.refresh(second, g.moved(second))
		poisoned.Edge.Confidence = math.NaN()
		corpus.batches = append(corpus.batches, []graph.EdgeReindex{
			g.refresh(first, g.moved(first)), poisoned, g.refresh(third, g.moved(third)),
		})
	}
	return corpus
}

func (g *reindexCorpusGen) key() reindexCorpusKey {
	kind := graph.EdgeCalls
	if g.rng.IntN(2) == 0 {
		kind = graph.EdgeReferences
	}
	return reindexCorpusKey{
		from: reindexCorpusFroms[g.rng.IntN(len(reindexCorpusFroms))],
		to:   reindexCorpusTos[g.rng.IntN(len(reindexCorpusTos))],
		kind: kind,
		file: reindexCorpusFiles[g.rng.IntN(len(reindexCorpusFiles))],
		line: 1 + g.rng.IntN(30),
	}
}

func (g *reindexCorpusGen) old() reindexCorpusKey {
	if g.rng.IntN(4) > 0 {
		return g.seed[g.rng.IntN(len(g.seed))]
	}
	return g.key()
}

func (g *reindexCorpusGen) oldWithTo(unresolved bool) reindexCorpusKey {
	for i := 0; i < 8; i++ {
		if key := g.old(); graph.IsUnresolvedTarget(key.to) == unresolved {
			return key
		}
	}
	key := g.key()
	key.to = g.target(unresolved)
	return key
}

func (g *reindexCorpusGen) target(unresolved bool) string {
	if unresolved {
		return reindexCorpusTos[4+g.rng.IntN(4)]
	}
	return reindexCorpusTos[g.rng.IntN(4)]
}

func (g *reindexCorpusGen) other(values []string, current string) string {
	for {
		if value := values[g.rng.IntN(len(values))]; value != current {
			return value
		}
	}
}

func flipReindexCorpusKind(kind graph.EdgeKind) graph.EdgeKind {
	if kind == graph.EdgeCalls {
		return graph.EdgeReferences
	}
	return graph.EdgeCalls
}

// moved changes a random non-empty set of key columns.
func (g *reindexCorpusGen) moved(key reindexCorpusKey) reindexCorpusKey {
	mask := 1 + g.rng.IntN(31)
	out := key
	if mask&1 != 0 {
		out.from = g.other(reindexCorpusFroms, key.from)
	}
	if mask&2 != 0 {
		out.to = g.other(reindexCorpusTos, key.to)
	}
	if mask&4 != 0 {
		out.kind = flipReindexCorpusKind(key.kind)
	}
	if mask&8 != 0 {
		out.file = g.other(reindexCorpusFiles, key.file)
	}
	if mask&16 != 0 {
		out.line = key.line + 1 + g.rng.IntN(5)
	}
	return out
}

func (g *reindexCorpusGen) edge(key reindexCorpusKey) *graph.Edge {
	g.payload++
	edge := &graph.Edge{
		From: key.from, To: key.to, Kind: key.kind, FilePath: key.file, Line: key.line,
		Confidence:      reindexCorpusConfidences[g.rng.IntN(len(reindexCorpusConfidences))],
		ConfidenceLabel: []string{"", "heuristic", "confirmed"}[g.rng.IntN(3)],
		Origin:          fmt.Sprintf("o%d", g.payload),
		Tier:            []string{"", "syntax", "semantic"}[g.rng.IntN(3)],
		CrossRepo:       g.rng.IntN(5) == 0,
	}
	switch g.rng.IntN(4) {
	case 0:
		edge.Meta = map[string]any{"p": fmt.Sprintf("m%d", g.payload)}
	case 1:
		edge.Meta = map[string]any{"resolve_terminal": true, "resolve_terminal_reason": "bound"}
	}
	return edge
}

func (g *reindexCorpusGen) refresh(old, updated reindexCorpusKey) graph.EdgeReindex {
	return graph.EdgeReindex{
		Edge: g.edge(updated), OldFrom: old.from, OldTo: old.to, OldKind: old.kind,
		RefreshIdentity: true, OldFilePath: old.file, OldLine: old.line,
	}
}

// rebind is a resolver-shaped entry: only To and Kind move.
func (g *reindexCorpusGen) rebind(old reindexCorpusKey, to string, kind graph.EdgeKind) graph.EdgeReindex {
	updated := old
	updated.to, updated.kind = to, kind
	return graph.EdgeReindex{Edge: g.edge(updated), OldTo: old.to, OldKind: old.kind}
}

func (g *reindexCorpusGen) entry(w reindexCorpusWeights) []graph.EdgeReindex {
	shapes := []struct {
		weight int
		build  func() []graph.EdgeReindex
	}{
		{w.isolatedRefresh, func() []graph.EdgeReindex {
			old := g.old()
			return []graph.EdgeReindex{g.refresh(old, g.moved(old))}
		}},
		{w.chain, func() []graph.EdgeReindex {
			a := g.old()
			b, c := a, a
			b.line, c.line = a.line+1, a.line+2
			first, second := g.refresh(a, b), g.refresh(b, c)
			if g.rng.IntN(2) == 0 {
				return []graph.EdgeReindex{second, first}
			}
			return []graph.EdgeReindex{first, second}
		}},
		{w.swap, func() []graph.EdgeReindex {
			a := g.old()
			b := a
			b.line = a.line + 1 + g.rng.IntN(3)
			return []graph.EdgeReindex{g.refresh(a, b), g.refresh(b, a)}
		}},
		{w.converge, func() []graph.EdgeReindex {
			a, b := g.old(), g.old()
			dest := g.moved(a)
			return []graph.EdgeReindex{g.refresh(a, dest), g.refresh(b, dest)}
		}},
		{w.duplicate, func() []graph.EdgeReindex {
			old := g.old()
			entry := g.refresh(old, g.moved(old))
			return []graph.EdgeReindex{entry, entry}
		}},
		{w.sameKey, func() []graph.EdgeReindex {
			old := g.old()
			if g.rng.IntN(2) == 0 {
				return []graph.EdgeReindex{g.refresh(old, old)}
			}
			return []graph.EdgeReindex{g.rebind(old, old.to, old.kind)}
		}},
		{w.forward, func() []graph.EdgeReindex {
			old := g.oldWithTo(true)
			return []graph.EdgeReindex{g.rebind(old, g.target(false), old.kind)}
		}},
		{w.reverse, func() []graph.EdgeReindex {
			old := g.oldWithTo(false)
			return []graph.EdgeReindex{g.rebind(old, g.target(true), old.kind)}
		}},
		{w.toOnly, func() []graph.EdgeReindex {
			old := g.oldWithTo(false)
			return []graph.EdgeReindex{g.rebind(old, g.other(reindexCorpusTos[:4], old.to), old.kind)}
		}},
		{w.kindChange, func() []graph.EdgeReindex {
			old := g.old()
			return []graph.EdgeReindex{g.rebind(old, old.to, flipReindexCorpusKind(old.kind))}
		}},
		{w.badUTF8, func() []graph.EdgeReindex {
			old := g.old()
			entry := g.refresh(old, g.moved(old))
			if g.rng.IntN(2) == 0 {
				entry.Edge.Origin = "bad\xff"
			} else {
				entry.Edge.From = "repo/a.go::F\xfe"
			}
			return []graph.EdgeReindex{entry}
		}},
		{w.infConfidence, func() []graph.EdgeReindex {
			old := g.old()
			entry := g.refresh(old, g.moved(old))
			entry.Edge.Confidence = math.Inf(1)
			return []graph.EdgeReindex{entry}
		}},
		{w.nilEdge, func() []graph.EdgeReindex { return []graph.EdgeReindex{{}} }},
	}
	total := 0
	for _, shape := range shapes {
		total += shape.weight
	}
	pick := g.rng.IntN(total)
	for _, shape := range shapes {
		if pick < shape.weight {
			return shape.build()
		}
		pick -= shape.weight
	}
	panic("unreachable")
}
