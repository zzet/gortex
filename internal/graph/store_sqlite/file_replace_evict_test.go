package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// tableRows renders every stored column of a table but the edge row id.
func tableRows(t *testing.T, db *sql.DB, columns, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT ` + columns + ` FROM ` + table)
	require.NoError(t, err)
	defer rows.Close()
	names, err := rows.Columns()
	require.NoError(t, err)
	var out []string
	for rows.Next() {
		values, dests := make([]any, len(names)), make([]any, len(names))
		for i := range values {
			dests[i] = &values[i]
		}
		require.NoError(t, rows.Scan(dests...))
		out = append(out, fmt.Sprintf("%#v", values))
	}
	require.NoError(t, rows.Err())
	sort.Strings(out)
	return out
}

// edgeOrder lists the edges by row id, grouped by source, kind and file.
func edgeOrder(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT printf('%s %s %s: %s@%d', from_id, kind, file_path, to_id, line) FROM edges_text ORDER BY from_id, kind, file_path, id`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// Whatever a replacement changes, leaving rows in place ends in the tables,
// and the receipt, that deleting and re-adding every row ends in.
func TestReplaceFilesEqualsRewrite(t *testing.T) {
	fn := func(name string, line int, meta map[string]any) *graph.Node {
		return &graph.Node{ID: "b.go::" + name, Kind: graph.KindFunction, Name: name, FilePath: "b.go",
			StartLine: line, EndLine: line + 5, Language: "go", Meta: meta}
	}
	call := func(from, to string, line int) *graph.Edge {
		return &graph.Edge{From: "b.go::" + from, To: to, Kind: graph.EdgeCalls, FilePath: "b.go", Line: line, Confidence: 0.9, Origin: "ast"}
	}
	file := &graph.Node{ID: "b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "b.go", Language: "go"}
	outside := []*graph.Node{
		{ID: "a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "a.go", Language: "go"},
		{ID: "a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "a.go", Language: "go"},
	}
	incoming := &graph.Edge{From: "a.go::A", To: "b.go::B", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 2}
	storedNodes := []*graph.Node{file, fn("B", 1, map[string]any{"clone_sig": "sig", "doc": "b"}), fn("C", 10, nil)}
	storedEdges := []*graph.Edge{
		{From: "b.go", To: "b.go::B", Kind: graph.EdgeDefines, FilePath: "b.go", Line: 1},
		call("B", "a.go::A", 2), call("B", "a.go::A", 3), call("B", "b.go::C", 4),
		call("C", "unresolved::X", 11), call("C", "b.go::C", 12),
	}
	retyped := call("B", "a.go::A", 2)
	retyped.Origin = "compiler"
	retypedAndMoved := call("B", "b.go::C", 5)
	retypedAndMoved.Meta = map[string]any{"receiver": "x"}
	renamed := fn("B", 1, nil)
	renamed.Kind = graph.KindType
	detached := func(from, to string, line int) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeValueFlow, FilePath: "b.go", Line: line}
	}
	storedDetached := []*graph.Edge{detached("unresolved::X", "b.go::B", 3), detached("unresolved::X", "a.go::A", 3), detached("unresolved::Gone", "a.go::A", 4)}

	for _, tc := range []struct {
		name     string
		nodes    []*graph.Node
		edges    []*graph.Edge
		keep     []*graph.Edge
		detached []*graph.Edge // stored besides storedEdges
		inPlace  int           // edge rows that keep their id
		maxWrite int64
	}{
		{"unchanged", storedNodes, append(append([]*graph.Edge{}, storedEdges...), incoming), []*graph.Edge{incoming}, nil, 7, 2},
		{"moved onto a neighbour's line", []*graph.Node{file, fn("B", 1, map[string]any{"clone_sig": "sig", "doc": "b"}), fn("C", 11, nil)},
			[]*graph.Edge{storedEdges[0], call("B", "a.go::A", 3), call("B", "a.go::A", 4), call("B", "b.go::C", 5), call("C", "unresolved::X", 12), call("C", "b.go::C", 13), incoming},
			[]*graph.Edge{incoming}, nil, 6, 8},
		{"attributes", []*graph.Node{file, fn("B", 1, map[string]any{"doc": "changed"}), fn("C", 10, nil)},
			[]*graph.Edge{retyped, storedEdges[1], retypedAndMoved, incoming}, []*graph.Edge{incoming}, nil, 3, 0},
		{"added and removed", []*graph.Node{file, storedNodes[1], fn("D", 20, nil)},
			append(append([]*graph.Edge{}, storedEdges[:3]...), call("D", "a.go::A", 21), call("B", "a.go::A", 9)), nil, nil, 4, 0},
		{"kind", []*graph.Node{file, renamed}, []*graph.Edge{storedEdges[0], incoming}, []*graph.Edge{incoming}, nil, 2, 0},
		{"detached", storedNodes, append(append([]*graph.Edge{}, storedEdges...), incoming, storedDetached[0], detached("unresolved::X", "a.go::A", 8)),
			[]*graph.Edge{incoming}, storedDetached, 9, 0},
		{"detached and unchanged", storedNodes, append(append([]*graph.Edge{}, storedEdges...), incoming, detached("unresolved::X", "a.go", 4)),
			[]*graph.Edge{incoming}, []*graph.Edge{detached("unresolved::X", "a.go", 4)}, 8, 2},
		{"dataflow between other files", storedNodes, append(append([]*graph.Edge{}, storedEdges...), incoming, detached("a.go::A", "a.go", 5), detached("a.go::A", "b.go::B", 6)),
			[]*graph.Edge{incoming}, []*graph.Edge{detached("a.go::A", "a.go", 3), detached("a.go::A", "a.go::A", 4), detached("a.go::A", "b.go::B", 6)}, 9, 0},
		{"call added before kept ones", storedNodes, append([]*graph.Edge{storedEdges[0], call("B", "b.go::C", 1), storedEdges[1], storedEdges[2], call("B", "unresolved::X", 3)}, append(append([]*graph.Edge{}, storedEdges[3:]...), incoming)...),
			[]*graph.Edge{incoming}, nil, 7, 0},
		{"call removed at the end and added at the start", storedNodes, append([]*graph.Edge{storedEdges[0], call("B", "unresolved::X", 1), storedEdges[1], storedEdges[2]}, append(append([]*graph.Edge{}, storedEdges[4:]...), incoming)...),
			[]*graph.Edge{incoming}, nil, 7, 0},
		{"calls swapped", storedNodes, []*graph.Edge{storedEdges[0], call("B", "a.go::A", 2), call("B", "b.go::C", 3), call("B", "a.go::A", 4), call("C", "b.go::C", 11), call("C", "unresolved::X", 12), incoming},
			[]*graph.Edge{incoming}, nil, 5, 0},
		{"target changed in place", storedNodes, append([]*graph.Edge{storedEdges[0], call("B", "unresolved::X", 2)}, append(append([]*graph.Edge{}, storedEdges[2:]...), incoming)...),
			[]*graph.Edge{incoming}, nil, 7, 3},
		{"rows stored out of source order", storedNodes, append([]*graph.Edge{storedEdges[0], call("B", "unresolved::X", 1)}, append(append([]*graph.Edge{}, storedEdges[1:]...), incoming)...),
			[]*graph.Edge{incoming}, []*graph.Edge{call("B", "unresolved::X", 1)}, 5, 8},
		{"rows stored out of source order, and a call replaced", storedNodes, append([]*graph.Edge{storedEdges[0], call("B", "unresolved::X", 1), storedEdges[1], call("B", "unresolved::Gone", 3)}, append(append([]*graph.Edge{}, storedEdges[3:]...), incoming)...),
			[]*graph.Edge{incoming}, []*graph.Edge{call("B", "unresolved::X", 1)}, 5, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(inPlace bool) (nodes, edges []string, receipt graph.MutationReceipt, ids map[int64]bool, writes int64, order []string) {
				s, err := Open(filepath.Join(t.TempDir(), "g.sqlite"))
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				s.AddBatch(append(append([]*graph.Node{}, outside...), storedNodes...), append(append([]*graph.Edge{incoming}, storedEdges...), tc.detached...))
				token := s.BeginMutationReceipt()
				before := WriteMark()
				if inPlace {
					changed, err := s.ReplaceFiles(FileReplacement{Paths: []string{"b.go"}, Nodes: tc.nodes, Edges: tc.edges, Keep: tc.keep, Target: "b.go"})
					require.NoError(t, err)
					require.True(t, changed)
				} else {
					s.EvictFiles([]string{"b.go"})
					s.RemoveEdgesExact(tc.detached)
					s.AddBatch(tc.nodes, tc.edges)
				}
				writes = WriteMark().Since(before).Rows.Total()
				ids = map[int64]bool{}
				rows, err := s.db.Query(`SELECT id FROM edges`)
				require.NoError(t, err)
				for rows.Next() {
					var id int64
					require.NoError(t, rows.Scan(&id))
					ids[id] = true
				}
				require.NoError(t, rows.Err())
				require.NoError(t, rows.Close())
				return tableRows(t, s.db, "*", "nodes"), tableRows(t, s.db, edgeInsertColumns, "edges"), s.EndMutationReceipt(token), ids, writes, edgeOrder(t, s.db)
			}
			wantNodes, wantEdges, wantReceipt, _, _, wantOrder := run(false)
			nodes, edges, receipt, ids, writes, order := run(true)
			require.Equal(t, wantNodes, nodes)
			require.Equal(t, wantEdges, edges)
			require.Equal(t, wantOrder, order, "readers that take rows in id order see the source's order")
			// RemoveEdgesExact fails a receipt closed; the replacement
			// describes the same removal.
			require.True(t, receipt.Complete, receipt.IncompleteReason)
			wantReceipt.Complete, wantReceipt.IncompleteReason = true, ""
			require.Equal(t, wantReceipt, receipt)
			kept := 0
			for id := range ids {
				if id <= int64(len(storedEdges)+1+len(tc.detached)) {
					kept++
				}
			}
			require.Equal(t, tc.inPlace, kept)
			if tc.maxWrite > 0 {
				require.LessOrEqual(t, writes, tc.maxWrite)
			}
		})
	}
}

// An edge leaving a replaced file's function can be recorded in another file
// (the argument of `gone(B())`). Restated as it was, it is no new unresolved
// reference of that file; once the save takes its target away, it is.
func TestReplaceFilesReceiptOfAnotherFilesEdge(t *testing.T) {
	arg := func(to string) *graph.Edge {
		return &graph.Edge{From: "b.go::B", To: to, Kind: graph.EdgeArgOf, FilePath: "a.go", Line: 3}
	}
	own := &graph.Edge{From: "b.go::B", To: "unresolved::X", Kind: graph.EdgeCalls, FilePath: "b.go", Line: 2}
	nodes := []*graph.Node{
		{ID: "b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "b.go", Language: "go"},
		{ID: "b.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "b.go", Language: "go"},
	}
	for name, tc := range map[string]struct {
		stored, stated string
		want           []string
	}{
		"unchanged":         {"unresolved::gone", "unresolved::gone", []string{"b.go"}},
		"loses its target":  {"b.go::B", "unresolved::B", []string{"a.go", "b.go"}},
		"names another one": {"unresolved::gone", "unresolved::other", []string{"a.go", "b.go"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "g.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			s.AddBatch(nodes, []*graph.Edge{own, arg(tc.stored)})
			token := s.BeginMutationReceipt()
			_, err = s.ReplaceFiles(FileReplacement{Paths: []string{"b.go"}, Nodes: nodes, Edges: []*graph.Edge{own, arg(tc.stated)}})
			require.NoError(t, err)
			receipt := s.EndMutationReceipt(token)
			require.True(t, receipt.Complete, receipt.IncompleteReason)
			require.Equal(t, tc.want, receipt.UnresolvedFiles)
			require.Equal(t, []string{"a.go", "b.go"}, receipt.ChangedFiles)
		})
	}
}

// The links the git history gives a file are about its path. A replacement
// leaves them where they are, in both directions and without naming the files
// at their other ends as changed. They go with a file that does not come back.
func TestReplaceFilesKeepsTheLinksOfTheGitHistory(t *testing.T) {
	var nodes []*graph.Node
	var edges []*graph.Edge
	paths := []string{"a.go", "b.go", "c.go"}
	for _, path := range paths {
		nodes = append(nodes, &graph.Node{ID: path, Kind: graph.KindFile, Name: path, FilePath: path, Language: "go"},
			&graph.Node{ID: path + "::F", Kind: graph.KindFunction, Name: "F", FilePath: path, Language: "go"})
		edges = append(edges, &graph.Edge{From: path, To: path + "::F", Kind: graph.EdgeDefines, FilePath: path, Line: 1})
		for _, other := range paths {
			if other != path {
				edges = append(edges, &graph.Edge{From: path, To: other, Kind: graph.EdgeCoChange, FilePath: path,
					Confidence: 0.5, Meta: map[string]any{"count": 2, "score": 0.5}})
			}
		}
	}
	for name, tc := range map[string]struct {
		replaced, back []string
		links          int
	}{
		"one file":         {[]string{"b.go"}, []string{"b.go"}, 6},
		"two linked files": {[]string{"a.go", "b.go"}, []string{"a.go", "b.go"}, 6},
		"one of them gone": {[]string{"a.go", "b.go"}, []string{"a.go"}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "g.sqlite"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })
			s.AddBatch(nodes, edges)
			const links = `edges WHERE kind = 'co_change'`
			before := tableRows(t, s.db, "*", links)
			next := FileReplacement{Paths: tc.replaced}
			for _, n := range nodes {
				if slices.Contains(tc.back, n.FilePath) {
					next.Nodes = append(next.Nodes, n)
				}
			}
			for _, e := range edges {
				if e.Kind == graph.EdgeDefines && slices.Contains(tc.back, e.FilePath) {
					next.Edges = append(next.Edges, e)
				}
			}
			token := s.BeginMutationReceipt()
			_, err = s.ReplaceFiles(next)
			require.NoError(t, err)
			receipt := s.EndMutationReceipt(token)
			require.Subset(t, tc.replaced, receipt.ChangedFiles)
			after := tableRows(t, s.db, "*", links)
			require.Len(t, after, tc.links)
			require.Subset(t, before, after)
		})
	}
}

// A project of a few edges is indexed first and a large one after it: until the
// statistics are measured again, SQLite takes the store for a tiny one.
func TestMovedLinesFindTheirEdgesByRowID(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	seedBatchUpdatePlanLockStore(t, s)
	for _, rows := range [][][3]string{
		nil,
		{{"edges", "edges_by_generation", "10 10 1"}, {"edges", "edges_by_kind", "10 3"}},
		{{"edges", "edges_by_generation", "2670445 1001 1"}, {"edges", "edges_by_kind", "2670445 501"}},
	} {
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
			writeBatchUpdatePlanLockStats(t, ctx, conn, rows)
			require.Equal(t, []string{edgeRowidSeek}, explainOnConn(t, ctx, conn, moveEdgeLineSQL, 7, 1), "%v", rows)
		})
	}
}

// Every order of up to five stored rows against every list of up to six edges
// that keeps some of them and adds others.
// Like the test above, for the nodes. A refresh of their statistics that was cut
// short leaves some indexes measured and the others as the small project had them.
func TestReplacedNodesAreUpdatedByKey(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	seedBatchUpdatePlanLockStore(t, s)
	small := [][3]string{
		{"nodes", "nodes_by_kind", "8 2 2"},
		{"nodes", "nodes_by_file", "8 4 4"},
		{"nodes", "nodes_by_generation", "8 8 1"},
		{"nodes", "nodes_by_name", "8 8 1 1 1 1 1 1 1"},
		{"nodes", "nodes_by_repo", "8 8 8"},
		{"nodes", "nodes_by_repo_kind", "8 8 2 2"},
		{"nodes", "nodes_by_repo_language_name", "8 8 8 8 1"},
		{"nodes", "nodes_stats_histogram", "8 8 2 2 2"},
	}
	large := [][3]string{
		{"nodes", "nodes_by_kind", "83111 1001 1001"},
		{"nodes", "nodes_by_file", "83111 41 41"},
		{"nodes", "nodes_by_generation", "83111 1001 1"},
		{"nodes", "nodes_by_name", "83111 1001 3 1 1 1 1 1 1"},
		{"nodes", "nodes_by_repo", "83111 1001 1001"},
		{"nodes", "nodes_by_repo_kind", "83111 1001 1001 1001"},
		{"nodes", "nodes_by_repo_language_name", "83111 1001 1001 1001 3"},
		{"nodes", "nodes_stats_histogram", "83111 1001 1001 1001 1001"},
	}
	for measured := range len(large) + 1 {
		rows := slices.Concat([][3]string{{"nodes", "nodes", "2000000 1000000 1"}}, large[:measured], small[measured:])
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
			writeBatchUpdatePlanLockStats(t, ctx, conn, rows)
			for query, args := range map[string][]any{
				moveNodeLinesSQL: {1, 2, 3, 4, 0, "a"},
				dropCloneSigSQL:  {0, "a"},
			} {
				plan := explainOnConn(t, ctx, conn, query, args...)
				require.Len(t, plan, 1, "%d indexes measured: %s", measured, query)
				require.Regexp(t, `^SEARCH nodes USING .*\(view_gen=\? AND id=\?\)$`, plan[0], "%d indexes measured: %s", measured, query)
			}
		})
	}
}

func TestAssignKeepsStatedOrder(t *testing.T) {
	row := func(target, line int) sqliteReindexRow {
		return sqliteReindexRow{key: sqliteReindexKey{fromID: "f", toID: fmt.Sprint(target), kind: "calls", filePath: "b.go", line: line}}
	}
	// state adds one more edge to next: a new one, or one stored on a later line.
	var state func(g edgeGroup, line int)
	state = func(g edgeGroup, line int) {
		into := g.assign()
		if len(into) != len(g.next) {
			t.Fatalf("%d rows for %d edges", len(into), len(g.next))
		}
		last := -1
		for i, at := range into {
			if at < 0 {
				last = len(g.stored) // appended behind every stored row
			} else if at <= last || at >= len(g.stored) {
				t.Fatalf("edge %d of rows %v is out of order: stored %v, stated %v", i, into, g.stored, g.next)
			} else {
				last = at
			}
		}
		if len(g.next) == 6 {
			return
		}
		next := g.next[:len(g.next):len(g.next)]
		state(edgeGroup{g.stored, append(next, row(100+len(next), line+1))}, line+1)
		for _, r := range g.stored {
			if r.row.key.line > line {
				state(edgeGroup{g.stored, append(next, r.row)}, r.row.key.line)
			}
		}
	}
	var store func(stored []storedEdgeRow, size int)
	store = func(stored []storedEdgeRow, size int) {
		if len(stored) == size {
			state(edgeGroup{stored: stored}, 0)
			return
		}
		for target := range size {
			r := row(target, 10*(target+1))
			if !slices.ContainsFunc(stored, func(s storedEdgeRow) bool { return s.row.key == r.key }) {
				store(append(stored[:len(stored):len(stored)], storedEdgeRow{int64(len(stored) + 1), r}), size)
			}
		}
	}
	for size := range 6 {
		store(nil, size)
	}
}

// A write refused at any point of a replacement leaves the file, its callers
// and the alias digest as they were.
func TestReplaceFilesRefusedLeavesPriorRows(t *testing.T) {
	refusal := errors.New("injected refusal")
	file := &graph.Node{ID: "b.ts", Kind: graph.KindFile, Name: "b.ts", FilePath: "b.ts", Language: "typescript"}
	fn := &graph.Node{ID: "b.ts::B", Kind: graph.KindFunction, Name: "B", FilePath: "b.ts", Language: "typescript"}
	caller := &graph.Edge{From: "a.ts::A", To: "b.ts::B", Kind: graph.EdgeCalls, FilePath: "a.ts", Line: 2}
	s, err := Open(filepath.Join(t.TempDir(), "g.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	s.AddBatch([]*graph.Node{file, fn}, []*graph.Edge{caller})
	require.NoError(t, s.SetTSAliasDigest("", "d1"))
	nodes, edges := tableRows(t, s.db, "*", "nodes"), tableRows(t, s.db, "*", "edges")
	moved := *fn
	moved.StartLine = 9
	next := FileReplacement{Paths: []string{"b.ts"}, Nodes: []*graph.Node{file, &moved}, ClearAliasFence: true}
	unchanged := func() {
		t.Helper()
		require.Equal(t, nodes, tableRows(t, s.db, "*", "nodes"))
		require.Equal(t, edges, tableRows(t, s.db, "*", "edges"))
		digest, err := s.TSAliasDigest("")
		require.NoError(t, err)
		require.Equal(t, "d1", digest)
	}

	restore := s.SetEvictWriteHookForTest(func(bool) error { return refusal })
	_, err = s.ReplaceFiles(next)
	require.ErrorIs(t, err, refusal)
	restore()
	unchanged()

	restore = s.SetBatchWriteHookForTest(func(int, int) error { return refusal })
	require.Panics(t, func() { _, _ = s.ReplaceFiles(next) })
	restore()
	unchanged()

	_, err = s.ReplaceFiles(next)
	require.NoError(t, err)
	digest, err := s.TSAliasDigest("")
	require.NoError(t, err)
	require.Empty(t, digest)
	require.Equal(t, 9, s.GetNode("b.ts::B").StartLine)
}
