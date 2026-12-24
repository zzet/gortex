package store_sqlite

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// saveEdgeStore holds three files that call each other and a contract that two
// of them own and the third refers to.
func saveEdgeStore(t *testing.T) *Store {
	s := openPayloadStore(t)
	stopStoreBackgroundReaders(s)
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
	require.NoError(t, s.AddBatchChecked(nodes, edges))
	return s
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
	s := saveEdgeStore(t)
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

	const fileKeys = `SELECT key FROM symbol_ids WHERE text IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?)`
	for _, c := range []struct{ name, query, seek string }{
		{"references to the names of a file", references, "edges_by_to (view_gen=? AND to_key=?"},
		{"removal of a file's incoming edges", incidentEdgesDeleteSQL("to_key", fileKeys, ` AND view_gen = ?`) + ` AND from_key NOT IN (` + fileKeys + `)`, "edges_by_to (view_gen=? AND to_key=?"},
		{"removal of a file's contract edges", contractOwnerFileEdgesDeleteSQL, "edges_by_file (view_gen=? AND file_key=?"},
	} {
		require.Contains(t, planOfUnbound(t, s, c.query), c.seek, c.name)
		require.Contains(t, planOfUnbound(t, s, edgeIndexHint.ReplaceAllString(c.query, "")), "edges_by_from_line_kind (view_gen=?)", "%s: these statistics must make the planner read the generation", c.name)
	}
}

// A bulk window drops both indexes. A save in it does the same work without them.
func TestSaveGivesTheSameResultWithoutTheEdgeIndexes(t *testing.T) {
	run := func(drop bool) []string {
		s := saveEdgeStore(t)
		if drop {
			_, err := s.writerDB.Exec(`DROP INDEX edges_by_to; DROP INDEX edges_by_file`)
			require.NoError(t, err)
		}
		var out []string
		for _, e := range s.GetInEdgeIdentitiesByNodeIDs([]string{"r/a.go::F"})["r/a.go::F"] {
			out = append(out, fmt.Sprint("reference ", e.From, " ", e.Line))
		}
		slices.Sort(out)
		owners, err := s.ReplaceContractOwners(graph.ContractOwnerReplacement{RepoPrefix: "r", FilePaths: []string{"r/a.go", "r/b.go"}, TouchedNodeIDs: []string{"api"}})
		require.NoError(t, err)
		nodesRemoved, edgesRemoved := s.EvictFile("r/a.go")
		out = append(out, fmt.Sprint("owner edges and nodes removed ", owners.EdgesRemoved, " ", owners.NodesRemoved), fmt.Sprint("evicted ", nodesRemoved, " ", edgesRemoved))
		for _, e := range s.AllEdges() {
			out = append(out, fmt.Sprint(e.From, " ", e.Kind, " ", e.To))
		}
		slices.Sort(out)
		return out
	}
	with := run(false)
	require.Contains(t, with, "owner edges and nodes removed 3 1")
	require.Equal(t, with, run(true))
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
