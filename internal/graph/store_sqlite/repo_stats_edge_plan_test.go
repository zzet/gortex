package store_sqlite

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepoStatsExactEdgeCounts(t *testing.T) {
	s := openCatalogStore(t)
	writeTextEdges(t, s.writerDB)
	_, err := s.writerDB.Exec(`INSERT INTO nodes(id, view_gen, kind, name, repo_prefix, file_path) VALUES
		('source',0,'function','F','a','a/f'), ('target',0,'function','G','b','b/g'),
		('global',0,'function','H','','h'), ('source',1,'function','F','other','other/f');
		INSERT INTO edges_text(from_id,to_id,kind,view_gen,line) VALUES
		('source','target','calls',0,1), ('source','target','calls',0,2),
		('global','target','calls',0,3), ('absent','target','calls',0,4),
		('source','target','calls',1,1)`)
	require.NoError(t, err)
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	checkCounts := func() {
		t.Helper()
		stats, err := s.RepoStatsContext(t.Context())
		require.NoError(t, err)
		require.Len(t, stats, 2)
		require.Equal(t, 2, stats["a"].TotalEdges)
		require.Zero(t, stats["b"].TotalEdges)
		counts, err := s.ScanRepoMemoryEstimates(t.Context())
		require.NoError(t, err)
		require.Equal(t, 2, counts["a"].EdgeCount)
		other := s.AtGeneration(1)
		require.Same(t, s.stmtAllRepoCountsEdges, other.repoEdgeCountsStmt(t.Context()))
		stats, err = other.RepoStatsContext(t.Context())
		require.NoError(t, err)
		require.Len(t, stats, 1)
		require.Equal(t, 1, stats["other"].TotalEdges)
	}
	checkDensePlan := func() {
		t.Helper()
		require.Same(t, s.stmtRepoStatsEdges, s.repoEdgeCountsStmt(t.Context()))
		plan := sqliteExplainPlan(t, s.db, baseRepoStatsEdgesSQL, 0)
		require.Contains(t, plan, "SEARCH n USING COVERING INDEX nodes_by_repo_kind (")
		require.Contains(t, plan, "view_gen=? AND from_key=?")
		require.NotContains(t, plan, "edges_by_generation")
		require.NotContains(t, plan, "TEMP B-TREE")
		checkCounts()
	}
	checkDensePlan()

	// Stale stats must not break the dense plan while adjacency indexes exist,
	// and dropping all generation-first adjacency indexes (cold bulk load) must
	// fall back to the original query rather than risking a nested generation scan.
	_, err = s.writerDB.Exec(`ANALYZE edges_by_generation;
		DELETE FROM sqlite_stat1;
		INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES
			('edges', 'edges_by_generation', '1 1 1'),
			('nodes', 'nodes_by_repo_kind', '3118377 1001 334');
		ANALYZE sqlite_schema`)
	require.NoError(t, err)
	s.recycleStatsReadPools()
	checkDensePlan()

	_, err = s.writerDB.Exec(`DROP INDEX IF EXISTS edges_by_from;
		DROP INDEX IF EXISTS edges_by_from_line_kind`)
	require.NoError(t, err)
	require.Same(t, s.stmtAllRepoCountsEdges, s.repoEdgeCountsStmt(t.Context()))
	fallbackPlan := sqliteExplainPlan(t, s.db, generationRepoStatsEdgesSQL, 0)
	require.Contains(t, fallbackPlan, "SEARCH edges USING COVERING INDEX edges_by_from_to (view_gen=?)")
	require.Contains(t, fallbackPlan, "SEARCH n USING PRIMARY KEY (view_gen=? AND id=?)")
	checkCounts()

	// Restoring an adjacency index re-enables the dense plan; empty edge or
	// empty-corpus states (including a retained 0/0 counter row after deletes)
	// must stay on the original query.
	_, err = s.writerDB.Exec(edgesByFromLineKindIndexDDL)
	require.NoError(t, err)
	checkDensePlan()

	_, err = s.writerDB.Exec(`DELETE FROM edges WHERE view_gen=0`)
	require.NoError(t, err)
	require.Same(t, s.stmtAllRepoCountsEdges, s.repoEdgeCountsStmt(t.Context()))

	_, err = s.writerDB.Exec(`DELETE FROM nodes; DELETE FROM edges`)
	require.NoError(t, err)
	require.Same(t, s.stmtAllRepoCountsEdges, s.repoEdgeCountsStmt(t.Context()))
	emptyStats, err := s.RepoStatsContext(t.Context())
	require.NoError(t, err)
	require.Empty(t, emptyStats)

	// An externally dropped counter table must clear readiness and fall back.
	require.True(t, s.RowCountersReady())
	_, err = s.writerDB.Exec(`DROP TABLE ` + rowCountsTable)
	require.NoError(t, err)
	require.Same(t, s.stmtAllRepoCountsEdges, s.repoEdgeCountsStmt(t.Context()))
	require.False(t, s.RowCountersReady())
}

func BenchmarkRepoStatsExactEdgeCounts(b *testing.B) {
	for _, fanout := range []int{0, 1, 5} {
		b.Run(fmt.Sprintf("fanout-%d", fanout), func(b *testing.B) {
			s := openCatalogStore(b)
			_, err := s.writerDB.Exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<30000)
				INSERT INTO nodes(id,kind,name,repo_prefix,file_path)
				SELECT printf('r%d/f::%d',i%12,i),'function','F',printf('r%d',i%12),'f' FROM seq`)
			require.NoError(b, err)
			writeTextEdges(b, s.writerDB)
			for j := range fanout {
				_, err := s.writerDB.Exec(`INSERT INTO edges_text(from_id,to_id,kind,line)
					SELECT id, 'r1/f::1', 'calls', ? FROM nodes`, j+1)
				require.NoError(b, err)
			}
			require.NoError(b, s.EnsureRowCounters(b.Context()))
			b.Run("edge-first", func(b *testing.B) {
				for b.Loop() {
					_, err := s.scanRepoCounts(b.Context(), s.stmtAllRepoCountsEdges)
					require.NoError(b, err)
				}
			})
			b.Run("selected", func(b *testing.B) {
				for b.Loop() {
					_, err := s.scanRepoCounts(b.Context(), s.repoEdgeCountsStmt(b.Context()))
					require.NoError(b, err)
				}
			})
		})
	}
}
