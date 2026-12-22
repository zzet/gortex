package store_sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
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
			[]*graph.Edge{incoming}, nil, 7, 7},
		{"attributes", []*graph.Node{file, fn("B", 1, map[string]any{"doc": "changed"}), fn("C", 10, nil)},
			[]*graph.Edge{retyped, storedEdges[1], retypedAndMoved, incoming}, []*graph.Edge{incoming}, nil, 1, 0},
		{"added and removed", []*graph.Node{file, storedNodes[1], fn("D", 20, nil)},
			append(append([]*graph.Edge{}, storedEdges[:3]...), call("D", "a.go::A", 21), call("B", "a.go::A", 9)), nil, nil, 3, 0},
		{"kind", []*graph.Node{file, renamed}, []*graph.Edge{storedEdges[0], incoming}, []*graph.Edge{incoming}, nil, 2, 0},
		{"detached", storedNodes, append(append([]*graph.Edge{}, storedEdges...), incoming, storedDetached[0], detached("unresolved::X", "a.go::A", 8)),
			[]*graph.Edge{incoming}, storedDetached, 9, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(inPlace bool) (nodes, edges []string, receipt graph.MutationReceipt, ids map[int64]bool, writes int64) {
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
				return tableRows(t, s.db, "*", "nodes"), tableRows(t, s.db, edgeInsertColumns, "edges"), s.EndMutationReceipt(token), ids, writes
			}
			wantNodes, wantEdges, wantReceipt, _, _ := run(false)
			nodes, edges, receipt, ids, writes := run(true)
			require.Equal(t, wantNodes, nodes)
			require.Equal(t, wantEdges, edges)
			wantReceipt.IncompleteReason, receipt.IncompleteReason = "", "" // names the source line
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
