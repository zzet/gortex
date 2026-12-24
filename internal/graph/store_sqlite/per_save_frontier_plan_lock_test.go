package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// Plan locks for three per-save frontier reads that the planner turned into a
// scan of the whole generation on a real store (946k edges, 185k nodes, with
// the open-time repair's statistics rows):
//
//   - the cross-repository candidate query of a changed-file frontier drove
//     from edges_by_to on view_gen alone and probed the frontier CTE per edge
//     (13-21 s per save) until the CTE was pinned as the outer loop, and its
//     incoming incident arm drove from edges_by_kind and probed the frontier
//     files per edge (1m50s for 5 files on a 6M-edge store) until the
//     frontier nodes were pinned as that arm's outer loop;
//   - the contract-eviction frontier's de-duplicating UNION was planned as a
//     sorted MERGE whose arms read every node and every edge of the generation
//     in id order (4.8 s per save) until it became UNION ALL;
//   - the repository coupling read drove its last part, the sources of the
//     edges into an unowned node, from every node of the generation (10 s for
//     one file of a 377k-node store) until each of its joins was pinned.
func TestPerSaveFrontierPlansLockedAcrossStatisticsRegimes(t *testing.T) {
	regimes := []struct {
		name  string
		apply func(t *testing.T, ctx context.Context, conn *sql.Conn)
	}{
		{"no_stats", func(t *testing.T, ctx context.Context, conn *sql.Conn) {
			if _, err := conn.ExecContext(ctx, `DROP TABLE IF EXISTS sqlite_stat1`); err != nil {
				if _, err := conn.ExecContext(ctx, `DELETE FROM sqlite_stat1`); err != nil {
					t.Fatalf("clear statistics: %v", err)
				}
			}
			reloadPlannerStats(t, ctx, conn)
		}},
		{"real_store_repair_stats", func(t *testing.T, ctx context.Context, conn *sql.Conn) {
			if _, err := conn.ExecContext(ctx, `ANALYZE edges_by_kind`); err != nil {
				t.Fatalf("create sqlite_stat1: %v", err)
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM sqlite_stat1`); err != nil {
				t.Fatalf("clear statistics: %v", err)
			}
			// The rows the measured real-repository store carried.
			for _, row := range [][3]string{
				{"edges", "edges_by_from_line", "946322 1001 14 3"},
				{"edges", "edges_by_from_line_kind", "946322 1001 14 3 3"},
				{"edges", "edges_by_generation", "946322 1001 1"},
				{"edges", "edges_by_kind", "946322 501"},
				{"nodes", "nodes_by_file", "185194 13 13"},
				{"nodes", "nodes_by_generation", "185194 1001 1"},
				{"nodes", "nodes_by_kind", "185194 501 501"},
				{"nodes", "nodes_by_name", "185194 2 2"},
				{"nodes", "nodes_by_repo", "185194 501 501"},
				{"nodes", "nodes_by_repo_kind", "185194 501 167"},
			} {
				if _, err := conn.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES (?, ?, ?)`,
					row[0], row[1], row[2]); err != nil {
					t.Fatalf("write stat row %s: %v", row[1], err)
				}
			}
			reloadPlannerStats(t, ctx, conn)
		}},
		{"fresh_analyze", func(t *testing.T, ctx context.Context, conn *sql.Conn) {
			if _, err := conn.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatalf("analyze: %v", err)
			}
			reloadPlannerStats(t, ctx, conn)
		}},
	}
	s := newGenerationScanPlanLockStore(t)
	files := []string{"pkg/file03.go"}
	crossQuery, crossArgs, ok := s.crossRepoCandidatesQuery(graph.BaseKindsForCrossRepo(), nil, files, files)
	if !ok {
		t.Fatal("no cross-repository frontier query")
	}
	repoQuery, repoArgs, ok := s.crossRepoCandidatesQuery(graph.BaseKindsForCrossRepo(), []string{"repo"}, nil, nil)
	if !ok {
		t.Fatal("no cross-repository repo query")
	}
	restQuery, restArgs, ok := s.crossRepoRestCandidatesQuery(graph.BaseKindsForCrossRepo(), "repo")
	if !ok {
		t.Fatal("no rest-driven cross-repository query")
	}
	filesJSON, _ := projectionJSON(files)
	scoped := evictFilesPredicate + ` AND view_gen = ?`
	doomedJSON, _ := projectionJSON([]string{"pkg/file00.go::sym00", "pkg/file02.go::sym00"})
	closureArgs := []any{doomedJSON, s.viewGen,
		string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute)}
	contractArgs := []any{s.viewGen, string(graph.KindContract), filesJSON, s.viewGen, filesJSON, s.viewGen,
		s.viewGen, string(graph.EdgeProvides), string(graph.EdgeConsumes), string(graph.EdgeHandlesRoute)}
	for _, regime := range regimes {
		t.Run(regime.name, func(t *testing.T) {
			withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
				regime.apply(t, ctx, conn)
				cross := explainOnConn(t, ctx, conn, crossQuery, crossArgs...)
				assertNoGenerationWalk(t, "cross_repo_frontier", cross, "e")
				assertCrossRepoEndpointPrimaryKeys(t, "cross_repo_frontier", cross)
				if joined := strings.Join(cross, "\n"); !strings.Contains(joined, "SCAN ce") {
					t.Errorf("cross_repo_frontier: the frontier CTE does not drive:\n%s", joined)
				}
				// Every edge of a base kind is most of the table: the incident
				// arms must reach edges through the frontier files' nodes,
				// never through the kind index.
				for _, line := range cross {
					if strings.Contains(line, "edges_by_kind") {
						t.Errorf("cross_repo_frontier: an arm walks edges by kind (%s):\n%s", trimPlanLine(line), strings.Join(cross, "\n"))
					}
				}
				// A repository frontier (a new or small repository in a large
				// store) must start both arms at that repository's nodes of the
				// selected generation and seek their incident edges. Left to
				// the planner, the arms walked edges_by_kind across every
				// generation and probed nodes per edge: 47-51 s for a repository
				// with no nodes on a large store.
				repos := explainOnConn(t, ctx, conn, repoQuery, repoArgs...)
				assertNoGenerationWalk(t, "cross_repo_repos", repos, "n", "e")
				assertCrossRepoEndpointPrimaryKeys(t, "cross_repo_repos", repos)
				repoSearches := 0
				for _, line := range repos {
					trimmed := trimPlanLine(line)
					if strings.Contains(trimmed, "edges_by_kind") {
						t.Errorf("cross_repo_repos: an arm walks edges by kind (%s):\n%s", trimmed, strings.Join(repos, "\n"))
					}
					if strings.HasPrefix(trimmed, "SEARCH n USING ") && strings.Contains(trimmed, "repo_prefix=? AND view_gen=?") {
						repoSearches++
					}
				}
				if repoSearches != 2 {
					t.Errorf("cross_repo_repos: want two repository-and-generation keyed node searches, got %d:\n%s", repoSearches, strings.Join(repos, "\n"))
				}
				// The rest-driven repository query must start both arms at the
				// other repositories' nodes through repo_prefix ranges and seek
				// their incident edges, never walking edges by kind or the
				// generation: its point is to leave the large repository's own
				// edges unread.
				rest := explainOnConn(t, ctx, conn, restQuery, restArgs...)
				assertNoGenerationWalk(t, "cross_repo_rest", rest, "nodes", "n", "e")
				assertCrossRepoEndpointPrimaryKeys(t, "cross_repo_rest", rest)
				restRanges, restSeeks := 0, 0
				for _, line := range rest {
					trimmed := trimPlanLine(line)
					if strings.Contains(trimmed, "edges_by_kind") || trimmed == "SCAN nodes" || strings.HasPrefix(trimmed, "SCAN nodes ") {
						t.Errorf("cross_repo_rest: walks a table (%s):\n%s", trimmed, strings.Join(rest, "\n"))
					}
					if strings.HasPrefix(trimmed, "SEARCH nodes USING ") && strings.Contains(trimmed, "repo_prefix>?") {
						restRanges++
					}
					if strings.HasPrefix(trimmed, "SEARCH e USING ") && (strings.Contains(trimmed, "from_id=?") || strings.Contains(trimmed, "to_id=?")) {
						restSeeks++
					}
				}
				if restRanges != 4 || restSeeks != 4 {
					t.Errorf("cross_repo_rest: want four repo_prefix range searches and four incident edge seeks (two ranges per arm), got %d and %d:\n%s",
						restRanges, restSeeks, strings.Join(rest, "\n"))
				}
				contract := explainOnConn(t, ctx, conn, contractFileEvictionFrontierSQL(scoped), contractArgs...)
				assertNoGenerationWalk(t, "contract_eviction_frontier", contract, "nodes", "edges")
				// The outgoing closure of doomed contract owners must drive from
				// the doomed ids and seek each one's edges by source. Left to the
				// planner, it read edges_by_to on view_gen alone, every edge of
				// the generation once per 128-id chunk (1.9 s cold on a large
				// store, under 1 ms driven from the ids).
				closure := explainOnConn(t, ctx, conn, contractFileEvictionClosureSQL, closureArgs...)
				assertNoGenerationWalk(t, "contract_eviction_closure", closure, "e", "edges")
				if len(closure) == 0 || !strings.HasPrefix(trimPlanLine(closure[0]), "SCAN doomed VIRTUAL TABLE") {
					t.Errorf("contract_eviction_closure: the doomed ids do not drive:\n%s", strings.Join(closure, "\n"))
				}
				sourceSeeks := 0
				for _, line := range closure {
					fields := strings.Fields(trimPlanLine(line))
					if len(fields) < 2 || (fields[1] != "e" && fields[1] != "edges") {
						continue
					}
					if fields[0] != "SEARCH" || !strings.Contains(line, "from_id=?") {
						t.Errorf("contract_eviction_closure: edges not sought by source (%s):\n%s", trimPlanLine(line), strings.Join(closure, "\n"))
					}
					sourceSeeks++
				}
				if sourceSeeks == 0 {
					t.Errorf("contract_eviction_closure: no edge seek by source:\n%s", strings.Join(closure, "\n"))
				}
				coupling := explainOnConn(t, ctx, conn, repoCouplingPairsForFilesSQL, filesJSON, filesJSON, filesJSON, s.viewGen, s.viewGen, s.viewGen)
				assertNoGenerationWalk(t, "repo_coupling_files", coupling, "n", "e", "o", "i", "ni")
				assertCrossRepoEndpointPrimaryKeys(t, "repo_coupling_files", coupling)
				// The read of the whole store takes one range of edge ids at a
				// time, and seeks the nodes of each edge too.
				page := explainOnConn(t, ctx, conn, repoCouplingPairsSQL, s.viewGen, 0, 1)
				assertNoGenerationWalk(t, "repo_coupling_page", page, "e", "o")
				assertCrossRepoEndpointPrimaryKeys(t, "repo_coupling_page", page)
			})
		})
	}
}

// assertCrossRepoEndpointPrimaryKeys fails unless both endpoint joins of the
// cross-repository projection seek the exact (id, view_gen) primary key.
func assertCrossRepoEndpointPrimaryKeys(t *testing.T, label string, plan []string) {
	t.Helper()
	joined := strings.Join(plan, "\n")
	for _, alias := range []string{"nf", "nt"} {
		if !strings.Contains(joined, "SEARCH "+alias+" USING PRIMARY KEY (id=? AND view_gen=?)") {
			t.Errorf("%s: endpoint %s does not seek the primary key:\n%s", label, alias, joined)
		}
	}
	assertNoGenerationWalk(t, label, plan, "nf", "nt")
}

// assertNoGenerationWalk fails when a plan scans one of tables or reads it
// through an index keyed on view_gen alone.
func assertNoGenerationWalk(t *testing.T, label string, plan []string, tables ...string) {
	t.Helper()
	joined := strings.Join(plan, "\n")
	for _, line := range plan {
		trimmed := trimPlanLine(line)
		for _, table := range tables {
			scan := trimmed == "SCAN "+table || strings.HasPrefix(trimmed, "SCAN "+table+" ")
			generationOnly := strings.HasPrefix(trimmed, "SEARCH "+table+" USING ") &&
				strings.HasSuffix(trimmed, "(view_gen=?)")
			if scan || generationOnly {
				t.Errorf("%s: walks the generation (%s):\n%s", label, trimmed, joined)
			}
		}
	}
}

// The incident-edge DELETEs of a derived contract replacement remove exactly
// the edges touching the removed bridges and orphaned topics, in either
// direction, and nothing else.
func TestReplaceDerivedContractsRemovesIncidentEdgesBothWays(t *testing.T) {
	s := newGenerationScanPlanLockStore(t)
	nodes := []*graph.Node{
		{ID: "bridge::1", Kind: graph.KindContractBridge, Name: "b1"},
		{ID: "bridge::2", Kind: graph.KindContractBridge, Name: "b2"},
		{ID: "topic::orphan", Kind: graph.KindTopic, Name: "orphan"},
		{ID: "topic::owned", Kind: graph.KindTopic, Name: "owned"},
	}
	edges := []*graph.Edge{
		{From: "bridge::1", To: "pkg/file00.go::sym00", Kind: graph.EdgeBridges, FilePath: "x", Line: 1},
		{From: "pkg/file01.go::sym00", To: "bridge::1", Kind: graph.EdgeReferences, FilePath: "x", Line: 2},
		{From: "bridge::2", To: "pkg/file02.go::sym00", Kind: graph.EdgeBridges, FilePath: "x", Line: 3},
		{From: "topic::orphan", To: "pkg/file03.go::sym00", Kind: graph.EdgeReferences, FilePath: "x", Line: 4},
		{From: "pkg/file04.go::sym00", To: "topic::orphan", Kind: graph.EdgeReferences, FilePath: "x", Line: 5},
		{From: "pkg/file05.go::sym00", To: "topic::owned", Kind: graph.EdgeProducesTopic, FilePath: "x", Line: 6},
		{From: "topic::owned", To: "pkg/file06.go::sym00", Kind: graph.EdgeReferences, FilePath: "x", Line: 7},
	}
	s.AddBatch(nodes, edges)
	before := allEdgeRows(t, s)
	result, err := s.ReplaceDerivedContracts(graph.DerivedContractReplacement{
		RemoveBridgeNodeIDs: []string{"bridge::1"},
		TouchedTopicNodeIDs: []string{"topic::orphan", "topic::owned"},
	})
	if err != nil {
		t.Fatal(err)
	}
	after := allEdgeRows(t, s)
	var removed []string
	kept := make(map[string]struct{}, len(after))
	for _, row := range after {
		kept[row] = struct{}{}
	}
	for _, row := range before {
		if _, ok := kept[row]; !ok {
			removed = append(removed, row)
		}
	}
	sort.Strings(removed)
	want := []string{
		"bridge::1->pkg/file00.go::sym00",
		"pkg/file01.go::sym00->bridge::1",
		"pkg/file04.go::sym00->topic::orphan",
		"topic::orphan->pkg/file03.go::sym00",
	}
	if fmt.Sprint(removed) != fmt.Sprint(want) || len(after) != len(before)-len(want) {
		t.Fatalf("removed edges = %v, want %v (before %d, after %d)", removed, want, len(before), len(after))
	}
	if result.EdgesRemoved != len(want) || result.NodesRemoved != 2 {
		t.Fatalf("result = %+v, want %d edges and 2 nodes removed", result, len(want))
	}
	if s.GetNode("topic::owned") == nil || s.GetNode("bridge::2") == nil {
		t.Fatal("an owned topic or an untouched bridge was removed")
	}
}

func allEdgeRows(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT from_id, to_id FROM edges WHERE view_gen = ?`, s.viewGen)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			t.Fatal(err)
		}
		out = append(out, from+"->"+to)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}
