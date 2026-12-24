package store_sqlite

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// saveEdgeProject is three files that call each other and a contract that two of
// them own and the third refers to.
func saveEdgeProject() ([]*graph.Node, []*graph.Edge) {
	nodes := []*graph.Node{{ID: "api", Kind: graph.KindContract, Name: "api", FilePath: "r/a.go", RepoPrefix: "r"}}
	var edges []*graph.Edge
	files := []string{"a", "b", "c"}
	for i, f := range files {
		file := "r/" + f + ".go"
		nodes = append(nodes, &graph.Node{ID: file + "::F", Kind: graph.KindFunction, Name: "F" + f, FilePath: file, RepoPrefix: "r"})
		for line, to := range files {
			edges = append(edges, &graph.Edge{From: file + "::F", To: "r/" + to + ".go::F", Kind: graph.EdgeCalls, FilePath: file, Line: 10*i + line})
		}
		owner := &graph.Edge{From: file + "::F", To: "api", Kind: graph.EdgeProvides, FilePath: file, Line: 1}
		if f == "c" {
			owner.Kind = graph.EdgeReferences // no owner: goes only when the contract does
		}
		edges = append(edges, owner)
	}
	return nodes, edges
}

func saveEdgeStore(t *testing.T) *Store {
	s := openPayloadStore(t)
	stopStoreBackgroundReaders(s)
	nodes, edges := saveEdgeProject()
	require.NoError(t, s.AddBatchChecked(nodes, edges))
	return s
}

// inBothIndexOrders checks a store that got the project like any other change, and
// one that got it through a bulk load, as the first project of a store does. A bulk
// load makes some indexes again at its end, so they come after all others. Between
// plans of equal cost SQLite decides by that order: the first store alone doesn't
// show every plan that goes wrong in the second.
func inBothIndexOrders(t *testing.T, nodes []*graph.Node, edges []*graph.Edge, check func(t *testing.T, s *Store, bulk bool)) {
	for _, bulk := range []bool{false, true} {
		name := "fresh from Open"
		if bulk {
			name = "after a bulk load"
		}
		t.Run(name, func(t *testing.T) {
			s := openPayloadStore(t)
			stopStoreBackgroundReaders(s)
			if bulk {
				require.True(t, s.BeginCoordinatedBulkLoad())
			}
			require.NoError(t, s.AddBatchChecked(nodes, edges))
			if bulk {
				require.NoError(t, s.EndCoordinatedBulkLoad())
			}
			check(t, s, bulk)
		})
	}
}

const (
	savedFilesNodesSQL    = `SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?`
	savedFilesNodeKeysSQL = `SELECT key FROM symbol_ids WHERE text IN (` + savedFilesNodesSQL + `)`
)

// recordedInFilesSQL are the statements of a save that find edges by the file they
// are recorded in.
func recordedInFilesSQL(t *testing.T, s *Store) (detached, betweenRepositories string) {
	betweenRepositories, _, ok := s.crossRepoCandidatesQuery([]graph.EdgeKind{graph.EdgeCalls}, nil, []string{"r/a.go"}, nil)
	require.True(t, ok)
	return replacedEdgesSQL(detachedEdges(savedFilesNodesSQL)), betweenRepositories
}

func setPlannerStats(t *testing.T, s *Store, rows map[string]string) {
	for index, stat := range rows {
		_, err := s.writerDB.Exec(`DELETE FROM sqlite_stat1 WHERE idx = ?`, index)
		require.NoError(t, err)
		table, _, _ := strings.Cut(index, "_")
		_, err = s.writerDB.Exec(`INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES (?, ?, ?)`, table, index, stat)
		require.NoError(t, err)
	}
	require.NoError(t, pinGenerationKeyStats(t.Context(), s.writerDB))
	_, err := s.writerDB.Exec(`ANALYZE sqlite_schema`)
	require.NoError(t, err)
	recycleStatsReadPool(s.db, s.writerDB)
}

// A store that measured its statistics with 3,000 edges keeps those rows until its
// second growth check: the first one measures only the nodes. The planner then
// finds it cheaper to read a whole generation than to look edges up, whatever the
// generation has grown to.
func TestSaveFindsItsEdgesByIndexInAStoreMeasuredWhileSmall(t *testing.T) {
	nodes, edges := saveEdgeProject()
	inBothIndexOrders(t, nodes, edges, func(t *testing.T, s *Store, bulk bool) {
		setPlannerStats(t, s, map[string]string{
			"edges_by_from_line_kind": "3000 1001 5 1 1 1 1", "edges_by_generation": "3000 1001", "edges_by_kind": "3000 1001 1001",
			"nodes_by_file": "600 20 20",
		})
		var references string
		readStatementObserver = func(q string) {
			if strings.Contains(q, "FROM edges") {
				references = q
			}
		}
		t.Cleanup(func() { readStatementObserver = nil })
		require.Len(t, s.GetInEdgeIdentitiesByNodeIDs([]string{"r/a.go::F"})["r/a.go::F"], 3)
		readStatementObserver = nil

		detached, betweenRepositories := recordedInFilesSQL(t, s)
		for _, c := range []struct{ name, query, seek string }{
			{"references to the names of a file", references, "edges_by_to (view_gen=? AND to_key=?"},
			{"removal of a file's incoming edges", incidentEdgesDeleteSQL("to_key", savedFilesNodeKeysSQL, ` AND view_gen = ?`) + ` AND from_key NOT IN (` + savedFilesNodeKeysSQL + `)`, "edges_by_to (view_gen=? AND to_key=?"},
			{"removal of a file's contract edges", contractOwnerFileEdgesDeleteSQL, "edges_by_file (view_gen=? AND file_key=?"},
			{"edges recorded in a file", detached, "edges_by_file (view_gen=? AND file_key=?"},
			{"edges of a file between repositories", betweenRepositories, "edges_by_file (view_gen=? AND file_key=?"},
		} {
			require.Contains(t, planOfUnbound(t, s, c.query), c.seek, c.name)
			if bulk {
				require.Regexp(t, `edges_by_(from_line_kind|generation) \(view_gen=\?\)`, planOfUnbound(t, s, edgeIndexHint.ReplaceAllString(c.query, "")), "%s: these statistics must make the planner read the generation", c.name)
			}
		}
	})
}

// With the statistics of a project of a few functions, more statements read the
// whole generation, those of the receivers once for every edge they were given and
// the list of unused symbols once for every symbol. With those of about a hundred
// functions, the edges that leave a file are found by reading the whole table.
func TestSaveFindsItsEdgesByIndexInAStoreMeasuredWithAFewFunctions(t *testing.T) {
	nodes, edges := saveEdgeProject()
	inBothIndexOrders(t, nodes, edges, func(t *testing.T, s *Store, bulk bool) {
		detached, betweenRepositories := recordedInFilesSQL(t, s)
		const few, hundred = 0, 2
		for i, stats := range []map[string]string{
			{"edges_by_from_line_kind": "2 2 2 2 1 1 1", "edges_by_generation": "2 2", "edges_by_kind": "2 2 1"},
			{"edges_by_from_line_kind": "13 13 6 5 4 1 1", "edges_by_generation": "13 13", "edges_by_kind": "13 13 6"},
			{"edges_by_from_line_kind": "800 800 50 5 4 1 1", "edges_by_generation": "800 800", "edges_by_kind": "800 800 400"},
			{"edges_by_from_line_kind": "2700000 1001 20 4 4 1 1", "edges_by_generation": "2700000 1001", "edges_by_kind": "2700000 1001 501"},
		} {
			setPlannerStats(t, s, stats)
			_, err := s.writerDB.Exec(goMethodReceiverCandidateTableSQL)
			require.NoError(t, err)
			for _, c := range []struct {
				name, query, seek string
				misled            int // the statistics that lead to another plan without the name
			}{
				{"owner edges of evicted files", evictedOwnerEdgesDeleteSQL, "SEARCH edges USING INDEX edges_by_to (view_gen=? AND to_key=?", few},
				{"receivers bound to a known edge", goMethodReceiverBatchConflictDeleteSQL, "SEARCH old USING INTEGER PRIMARY KEY (rowid=?)", few},
				{"receivers bound twice", goMethodReceiverBatchDuplicateDeleteSQL, "SEARCH old USING INTEGER PRIMARY KEY (rowid=?)", few},
				{"calls through a receiver", receiverMutationCallRowsSQL, "SEARCH e USING INTEGER PRIMARY KEY (rowid=?)", few},
				{"edges recorded in saved files", detached, "SEARCH edges USING INDEX edges_by_file (view_gen=? AND file_key=?", few},
				{"edges of saved files between repositories", betweenRepositories, "SEARCH e USING COVERING INDEX edges_by_file (view_gen=? AND file_key=?", few},
				{"importers of a file", fileImportersSQL, "SEARCH e USING INDEX edges_by_to (view_gen=? AND to_key=?", few},
				{"unused symbols", deadCodeVerdictPageSQL(0), "SEARCH e USING INDEX edges_by_to (view_gen=? AND to_key=?", few},
				{"symbols without an edge of one kind", deadCodeVerdictPageSQL(1), "SEARCH e USING INDEX edges_by_to (view_gen=? AND to_key=?", few},
				{"unused symbols of a repository", deadCodeScopedVerdictPageSQL(0), "SEARCH e USING INDEX edges_by_to (view_gen=? AND to_key=?", few},
				{"edges leaving saved files", replacedEdgesSQL(outgoingEdges(savedFilesNodesSQL)), "SEARCH edges USING INDEX edges_by_from_line_kind (view_gen=? AND from_key=?", hundred},
				{"removal of the edges leaving a file", incidentEdgesDeleteSQL("from_key", savedFilesNodeKeysSQL, ` AND view_gen = ?`), "SEARCH edges USING COVERING INDEX edges_by_from_line_kind (view_gen=? AND from_key=?", hundred},
			} {
				require.Contains(t, planOfUnbound(t, s, c.query), c.seek, "%s, %v", c.name, stats)
				if bulk && i == c.misled {
					free := edgeIndexHint.ReplaceAllString(strings.ReplaceAll(c.query, " NOT INDEXED", ""), "")
					require.NotContains(t, planOfUnbound(t, s, free), c.seek, "%s: these statistics must mislead the planner", c.name)
				}
			}
		}
	})
}

// A bulk window drops these indexes. A save in it does the same work without them,
// and the list of unused symbols is the same.
func TestSaveGivesTheSameResultWithoutTheEdgeIndexes(t *testing.T) {
	run := func(drop, replace bool) []string {
		s := saveEdgeStore(t)
		require.NoError(t, s.AddBatchChecked(
			[]*graph.Node{
				{ID: "q/d.go::F", Kind: graph.KindFunction, Name: "Fd", FilePath: "q/d.go", RepoPrefix: "q"},
				{ID: "q/d.go::Unused", Kind: graph.KindFunction, Name: "Unused", FilePath: "q/d.go", RepoPrefix: "q"},
			},
			[]*graph.Edge{
				{From: "r/a.go::F", To: "q/d.go::F", Kind: graph.EdgeCalls, FilePath: "r/a.go", Line: 40},
				{From: "r/b.go::F", To: "q/d.go::F", Kind: graph.EdgeImports, FilePath: "r/b.go", Line: 41},
				{From: "r/b.go::F", To: "unresolved::gone", Kind: graph.EdgeArgOf, FilePath: "r/c.go", Line: 42},
			}))
		if drop {
			_, err := s.writerDB.Exec(`DROP INDEX edges_by_to; DROP INDEX edges_by_file; DROP INDEX nodes_by_file`)
			require.NoError(t, err)
		}
		var out []string
		for _, e := range s.GetInEdgeIdentitiesByNodeIDs([]string{"r/a.go::F"})["r/a.go::F"] {
			out = append(out, fmt.Sprint("reference ", e.From, " ", e.Line))
		}
		for _, c := range s.CrossRepoCandidatesForMutation([]graph.EdgeKind{graph.EdgeCalls}, []string{"r/a.go"}, nil) {
			out = append(out, fmt.Sprint("between repositories ", c.Edge.From, " ", c.Edge.To))
		}
		for _, f := range s.FileImporters("q/d.go") {
			out = append(out, fmt.Sprint("importer ", f.FromFile))
		}
		pairs, err := s.RepoCouplingPairsForFiles(t.Context(), []string{"r/a.go"})
		require.NoError(t, err)
		out = append(out, fmt.Sprint("joined repositories ", pairs))
		for _, repos := range [][]string{nil, {"q"}} {
			unused, err := s.DeadCodeCandidatesInReposContext(t.Context(), []graph.NodeKind{graph.KindFunction}, nil, repos)
			require.NoError(t, err)
			for _, n := range unused {
				out = append(out, fmt.Sprint("unused in ", repos, " ", n.ID))
			}
		}
		slices.Sort(out)
		if replace {
			owners, err := s.ReplaceContractOwners(graph.ContractOwnerReplacement{RepoPrefix: "r", FilePaths: []string{"r/a.go", "r/b.go"}, TouchedNodeIDs: []string{"api"}})
			require.NoError(t, err)
			out = append(out, fmt.Sprint("owner edges and nodes removed ", owners.EdgesRemoved, " ", owners.NodesRemoved))
		}
		c := &graph.Node{ID: "r/c.go::F", Kind: graph.KindFunction, Name: "Fc", FilePath: "r/c.go", RepoPrefix: "r"}
		_, err = s.ReplaceFiles(FileReplacement{Paths: []string{"r/c.go"}, Nodes: []*graph.Node{c}})
		require.NoError(t, err)
		nodesRemoved, edgesRemoved := s.EvictFile("r/a.go")
		out = append(out, fmt.Sprint("evicted ", nodesRemoved, " ", edgesRemoved))
		for _, e := range s.AllEdges() {
			out = append(out, fmt.Sprint(e.From, " ", e.Kind, " ", e.To))
		}
		slices.Sort(out)
		return out
	}
	with := run(false, true)
	require.Subset(t, with, []string{"owner edges and nodes removed 3 1", "between repositories r/a.go::F q/d.go::F", "importer r/b.go", "joined repositories [[r q]]", "unused in [] q/d.go::Unused", "unused in [q] q/d.go::Unused"})
	require.NotContains(t, with, "r/b.go::F arg_of unresolved::gone", "recorded in the replaced file only")
	require.Equal(t, with, run(true, true))
	require.Equal(t, run(false, false), run(true, false), "a file that still owns the contract")
}

// ANALYZE cuts a generation off at about 1,000 rows. That is corrected for edges.
// A corrected nodes_by_name would lose the reads of a whole generation it covers.
func TestMeasuredStatisticsAreCorrectedForEdgesOnly(t *testing.T) {
	s := saveEdgeStore(t)
	setPlannerStats(t, s, map[string]string{
		"edges_by_kind": "1006031 1001 1001", "nodes_by_name": "143031 1001 2 1 1 1 1 1 1", "nodes_by_generation": "143031 1001 1",
		"nodes_stats_histogram": "143031 1001 501 501 334",
	})
	row := func(index string) (stat string) {
		require.NoError(t, s.writerDB.QueryRow(`SELECT stat FROM sqlite_stat1 WHERE idx = ?`, index).Scan(&stat))
		return stat
	}
	require.Equal(t, "1006031 503015 50000", row("edges_by_kind"))
	require.Equal(t, "143031 1001 2 1 1 1 1 1 1", row("nodes_by_name"))
	require.Contains(t, planOfUnbound(t, s, `SELECT id, file_path FROM nodes WHERE view_gen = ?`), "COVERING INDEX nodes_by_name")
}
