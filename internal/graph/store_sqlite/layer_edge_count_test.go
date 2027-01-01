package store_sqlite

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The edges of a worktree's layer are counted after each build. The count must read the
// layer only, whatever the planner believes about the store: it has no statistics in a
// new store, keeps those of a small store while it grows, and with those of a large one
// it expects half of all edges in the layer.
func TestEdgeCountOfALayerReadsNoOtherNodes(t *testing.T) {
	nodes, edges := saveEdgeProject()
	// The same count with the nodes joined, not looked up.
	joined := "SELECT n.repo_prefix, COUNT(*) FROM edges e INDEXED BY edges_by_from_to CROSS JOIN nodes n INDEXED BY " + nodesPrimaryKeyIndexName +
		" ON n.id = (SELECT text FROM symbol_ids WHERE key = e.from_key) AND n.view_gen = e.view_gen WHERE e.view_gen = ? GROUP BY n.repo_prefix"
	for _, c := range []struct {
		name       string
		statistics map[string]string
		filtered   bool // with them a join reads every node first
	}{
		{name: "none"},
		{name: "one row in each table", statistics: map[string]string{
			"nodes": "1 1 1", "nodes_by_generation": "1 1 1", "nodes_by_repo": "1 1 1", "nodes_by_name": "1 1 1 1 1 1 1 1 1", "nodes_stats_histogram": "1 1 1 1 1",
			"edges_by_generation": "1 1", "edges_by_to": "1 1 1 1", "edges_by_from": "1 1 1 1", "edges_by_from_to": "1 1 1 1", "edges_by_from_line_kind": "1 1 1 1 1 1 1",
		}},
		{name: "a small store", statistics: map[string]string{
			"nodes": "3000 1500 1", "nodes_by_generation": "3000 1001 1", "nodes_by_name": "3000 1001 1 1 1 1 1 1 1", "nodes_stats_histogram": "3000 1001 1001 1001 1001",
			"edges_by_generation": "18000 9000", "edges_by_kind": "18000 9000 9000", "edges_by_from_line_kind": "18000 9000 50 5 4 1 1",
		}, filtered: true},
		{name: "a large store", statistics: map[string]string{
			"nodes": "104190 52095 1", "nodes_by_generation": "104190 501 1", "nodes_by_name": "104190 501 1 1 1 1 1 1 1", "nodes_stats_histogram": "104190 501 501 501 501",
			"edges_by_generation": "629900 314950", "edges_by_kind": "629900 314950 50000", "edges_by_from_line_kind": "629900 314950 50 5 4 1 1",
		}, filtered: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			inBothIndexOrders(t, nodes, edges, func(t *testing.T, s *Store, _ bool) {
				if c.statistics != nil {
					setPlannerStats(t, s, c.statistics)
				} else {
					_, err := s.writerDB.Exec(`DELETE FROM sqlite_stat1; ANALYZE sqlite_schema`)
					require.NoError(t, err)
					recycleStatsReadPool(s.db, s.writerDB)
				}
				plan := sqliteExplainPlan(t, s.db, generationRepoStatsEdgesSQL, 7)
				require.NotContains(t, plan, "BLOOM FILTER", "the filter is filled from every node of the store")
				require.Contains(t, plan, "SEARCH edges USING COVERING INDEX edges_by_from_to (view_gen=?)")
				require.Contains(t, plan, "SEARCH n USING PRIMARY KEY (view_gen=? AND id=?)")
				require.Less(t, strings.Index(plan, "SEARCH edges "), strings.Index(plan, "SEARCH n "), "the edges come first")
				if c.filtered {
					require.Contains(t, sqliteExplainPlan(t, s.db, joined, 7), "BLOOM FILTER ON n", "with these statistics a join must bring the filter")
				}
			})
		})
	}
}

// The counts of a layer against their definition: the nodes of a repository, and the
// edges whose source is one of them in the same generation.
func TestRepoCountsOfALayerMatchTheirDefinition(t *testing.T) {
	s := openPayloadStore(t)
	node := func(id, repo string) *graph.Node {
		file, name, _ := strings.Cut(id, "::")
		return &graph.Node{ID: id, Kind: graph.KindFunction, Name: name, FilePath: file, RepoPrefix: repo}
	}
	call := func(from, to string, line int) *graph.Edge {
		file, _, _ := strings.Cut(from, "::")
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: line}
	}
	base := []*graph.Node{node("r/a.go::F", "r"), node("r/b.go::F", "r"), node("r/gone.go::F", "r"), node("q/c.go::F", "q"), node("free::F", "")}
	require.NoError(t, s.AddBatchChecked(base, []*graph.Edge{
		call("r/a.go::F", "r/b.go::F", 1), call("r/b.go::F", "q/c.go::F", 1), call("q/c.go::F", "r/a.go::F", 1), call("free::F", "r/a.go::F", 1),
	}))
	layer := s.AtGeneration(7)
	require.NoError(t, layer.AddBatchChecked(
		[]*graph.Node{node("r/a.go::F", "r"), node("r/a.go::G", "r"), node("r/gone.go::F", "r"), node("q/c.go::F", "q"), node("free::F", "")},
		[]*graph.Edge{
			call("r/a.go::F", "r/a.go::G", 1), call("r/a.go::F", "r/a.go::G", 2), call("r/a.go::G", "unresolved::X", 3), call("r/gone.go::F", "r/a.go::F", 4),
			call("q/c.go::F", "r/a.go::F", 5), call("free::F", "r/a.go::F", 6),
			call("r/b.go::F", "r/a.go::F", 7), // its source is only in the base
		}))
	check := func(generation int64, want string) {
		t.Helper()
		h := s.AtGeneration(generation)
		owner, nodes, edges := map[string]string{}, map[string]int{}, map[string]int{}
		for _, n := range h.AllNodes() {
			owner[n.ID] = n.RepoPrefix
			nodes[n.RepoPrefix]++
		}
		for _, e := range h.AllEdges() {
			if repo, ok := owner[e.From]; ok {
				edges[repo]++
			}
		}
		delete(nodes, "")
		delete(edges, "")
		require.Equal(t, want, fmt.Sprint(nodes, edges), "the definition, generation %d", generation)
		scanned, err := h.ScanRepoMemoryEstimates(t.Context())
		require.NoError(t, err)
		gotNodes, gotEdges := map[string]int{}, map[string]int{}
		for repo, count := range scanned {
			gotNodes[repo], gotEdges[repo] = count.NodeCount, count.EdgeCount
		}
		require.Equal(t, want, fmt.Sprint(gotNodes, gotEdges), "the scan, generation %d", generation)
		clear(gotNodes)
		clear(gotEdges)
		for repo, count := range h.RepoStats() {
			gotNodes[repo], gotEdges[repo] = count.TotalNodes, count.TotalEdges
		}
		require.Equal(t, want, fmt.Sprint(gotNodes, gotEdges), "the statistics, generation %d", generation)
	}
	check(0, "map[q:1 r:3] map[q:1 r:2]")
	check(7, "map[q:1 r:3] map[q:1 r:4]")
	check(8, "map[] map[]")
	removed, _ := layer.EvictFile("r/gone.go")
	require.Equal(t, 1, removed)
	check(7, "map[q:1 r:2] map[q:1 r:3]")
	check(0, "map[q:1 r:3] map[q:1 r:2]")
}
