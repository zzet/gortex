package store_sqlite

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestEvictFilesRemovesOnlyRequestedFilesInOneMutation(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "batch-evict.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	store.AddBatch([]*graph.Node{
		{ID: "a1", Kind: graph.KindFunction, Name: "a1", FilePath: "a.go"},
		{ID: "a2", Kind: graph.KindFunction, Name: "a2", FilePath: "a.go"},
		{ID: "b", Kind: graph.KindFunction, Name: "b", FilePath: "b.go"},
		{ID: "c", Kind: graph.KindFunction, Name: "c", FilePath: "c.go"},
	}, []*graph.Edge{
		{From: "a1", To: "a2", Kind: graph.EdgeCalls},
		{From: "a1", To: "b", Kind: graph.EdgeCalls},
		{From: "b", To: "a2", Kind: graph.EdgeReferences},
		{From: "b", To: "c", Kind: graph.EdgeCalls},
		{From: "c", To: "b", Kind: graph.EdgeCalls},
	})

	nodes, edges := store.EvictFiles([]string{"", "a.go", "a.go"})
	if nodes != 2 || edges != 3 {
		t.Fatalf("EvictFiles removed nodes=%d edges=%d, want 2/3", nodes, edges)
	}
	if got := store.GetFileNodes("a.go"); len(got) != 0 {
		t.Fatalf("evicted file retained %d nodes", len(got))
	}
	if store.GetNode("b") == nil || store.GetNode("c") == nil {
		t.Fatal("unrequested file nodes were removed")
	}
	if got := store.EdgeCount(); got != 2 {
		t.Fatalf("surviving edge count=%d, want 2", got)
	}
	if got := len(store.GetOutEdges("b")); got != 1 || store.GetOutEdges("b")[0].To != "c" {
		t.Fatalf("b adjacency after batch eviction = %#v", store.GetOutEdges("b"))
	}
}

func TestBatchDeleteSymbolFTSUsesOwnershipSidecarAndPreservesSiblings(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "batch-fts-delete.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	store.AddBatch([]*graph.Node{
		{ID: "a", Kind: graph.KindFunction, Name: "a", FilePath: "a.go", RepoPrefix: "repo"},
		{ID: "b", Kind: graph.KindFunction, Name: "b", FilePath: "b.go", RepoPrefix: "repo"},
	}, nil)
	if err := store.BatchUpsertSymbolFTS([]graph.SymbolFTSItem{
		{NodeID: "a", Tokens: "zqxalpha"},
		{NodeID: "b", Tokens: "zqxbeta"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.BatchDeleteSymbolFTS([]string{"", "a", "a", "missing"}); err != nil {
		t.Fatal(err)
	}

	alpha, err := store.SearchSymbols("zqxalpha", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(alpha) != 0 {
		t.Fatalf("deleted symbol remained searchable: %#v", alpha)
	}
	beta, err := store.SearchSymbols("zqxbeta", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(beta) != 1 || beta[0].NodeID != "b" {
		t.Fatalf("sibling symbol search = %#v, want b", beta)
	}
	var ownership int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM symbol_fts_rowid WHERE node_id = 'a'`).Scan(&ownership); err != nil {
		t.Fatal(err)
	}
	if ownership != 0 {
		t.Fatalf("deleted symbol retained %d ownership rows", ownership)
	}
}

// The removal of a file's incoming edges looks each of them up among the kept ones.
// NOT IN, the shorter form of the same condition, removes the same edges, but it
// goes through all kept ones for every edge it doesn't find.
func TestKeptEdgesAreLookedUp(t *testing.T) {
	s, _ := openTempStore(t)
	edge := func(from, to string, kind graph.EdgeKind, file string, line int) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: kind, FilePath: file, Line: line}
	}
	stored := []*graph.Edge{
		edge("b.go::B", "a.go::A", graph.EdgeCalls, "b.go", 0),
		edge("b.go::B", "a.go::A", graph.EdgeCalls, "b.go", 3),
		edge("b.go::B", "a.go::A", graph.EdgeReferences, "b.go", 3),
		edge("b.go::B", "a.go::A2", graph.EdgeCalls, "b.go", 3),
		edge("c.go::C", "a.go::A", graph.EdgeCalls, "c.go", 3),
		edge("c.go::C", "a.go::A", graph.EdgeCalls, "c_test.go", 3),
		edge("null", "a.go::A", graph.EdgeCalls, "null", 1),
		// Without a file: never among the kept ones.
		edge("c.go::C", "a.go::A2", graph.EdgeCalls, "", 3),
	}
	s.AddBatch([]*graph.Node{
		{ID: "a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "a.go"},
		{ID: "a.go::A2", Kind: graph.KindFunction, Name: "A2", FilePath: "a.go"},
		{ID: "b.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "b.go"},
		{ID: "c.go::C", Kind: graph.KindFunction, Name: "C", FilePath: "c.go"},
		{ID: "null", Kind: graph.KindFunction, Name: "null", FilePath: "null"},
	}, stored)
	ids := func(query string, args ...any) []int64 {
		t.Helper()
		rows, err := s.db.Query(query, args...)
		require.NoError(t, err)
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			out = append(out, id)
		}
		require.NoError(t, rows.Err())
		return out
	}
	rowOf := make([]int64, len(stored))
	for i, e := range stored {
		found := ids(`SELECT id FROM edges_text WHERE from_id = ? AND to_id = ? AND kind = ? AND ifnull(file_path, '') = ? AND line = ?`,
			e.From, e.To, string(e.Kind), e.FilePath, e.Line)
		require.Len(t, found, 1, "%+v", e)
		rowOf[i] = found[0]
	}

	removal := incidentEdgesDeleteSQL("to_key", savedFilesNodeKeysSQL, ` AND view_gen = ?`)
	notIn := ` AND NOT ` + strings.TrimSuffix(strings.TrimPrefix(notKeptEdgeSQL, ` AND `), ` IS NOT TRUE`)
	args := func(keep []*graph.Edge) []any {
		t.Helper()
		keepJSON, err := keptEdgeKeysJSON(keep)
		require.NoError(t, err)
		return []any{`["a.go"]`, s.viewGen, s.viewGen, keepJSON}
	}
	// Kept edges that aren't stored: names the store has never seen, and a stored
	// edge's names in another place.
	others := []*graph.Edge{
		edge("d.go::D", "a.go::A", graph.EdgeCalls, "b.go", 3),
		edge("b.go::B", "a.go::Gone", graph.EdgeCalls, "b.go", 3),
		edge("b.go::B", "a.go::A", graph.EdgeCalls, "gone.go", 3),
		edge("b.go::B", "a.go::A", graph.EdgeCalls, "b.go", 4),
		edge("b.go::B", "a.go::A", "", "b.go", 3),
	}
	for chosen := range 1 << len(stored) {
		keep := append([]*graph.Edge(nil), others...)
		var want []int64
		for i, e := range stored {
			if chosen&(1<<i) != 0 {
				keep = append(keep, e)
			}
			if chosen&(1<<i) == 0 || e.FilePath == "" {
				want = append(want, rowOf[i])
			}
		}
		for _, condition := range []string{notKeptEdgeSQL, notIn} {
			query := strings.Replace(removal, `DELETE`, `SELECT id`, 1) + condition
			require.ElementsMatch(t, want, ids(query, args(keep)...), "kept: %b%s", chosen, condition)
		}
	}

	// Both forms have the same query plan. The program shows the difference: a
	// Rewind on the list, the only one with five columns, starts to go through it.
	program := func(query string) (found, walked bool) {
		t.Helper()
		rows, err := s.db.Query("EXPLAIN "+query, args(others)...)
		require.NoError(t, err)
		defer rows.Close()
		list := -1
		for rows.Next() {
			var addr, p1, p2, p3, p5 int
			var opcode string
			var p4, comment any
			require.NoError(t, rows.Scan(&addr, &opcode, &p1, &p2, &p3, &p4, &p5, &comment))
			switch {
			case opcode == "OpenEphemeral" && p2 == 5:
				list = p1
			case p1 != list:
			case opcode == "Found" || opcode == "NotFound":
				found = true
			case opcode == "Rewind":
				walked = true
			}
		}
		require.NoError(t, rows.Err())
		return found, walked
	}
	found, walked := program(removal + notKeptEdgeSQL)
	require.True(t, found)
	require.False(t, walked)
	_, walked = program(removal + notIn)
	require.True(t, walked, "NOT IN no longer goes through the list: the program looks different now")
}
