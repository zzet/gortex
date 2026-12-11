package store_sqlite

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepoStatsExactEdgeCounts(t *testing.T) {
	s := openCatalogStore(t)
	_, err := s.writerDB.Exec(`INSERT INTO nodes(id, view_gen, kind, name, repo_prefix, file_path) VALUES
		('source',0,'function','F','a','a/f'), ('target',0,'function','G','b','b/g'),
		('global',0,'function','H','','h'), ('source',1,'function','F','other','other/f');
		INSERT INTO edges(from_id,to_id,kind,view_gen,line) VALUES
		('source','target','calls',0,1), ('source','target','calls',0,2),
		('global','target','calls',0,3), ('absent','target','calls',0,4),
		('source','target','calls',1,1)`)
	require.NoError(t, err)
	require.NoError(t, s.EnsureRowCounters(t.Context()))
	check := func() {
		t.Helper()
		require.Same(t, s.stmtRepoStatsEdges, s.repoEdgeCountsStmt(t.Context()))
		plan := sqliteExplainPlan(t, s.db, baseRepoStatsEdgesSQL, 0)
		require.Contains(t, plan, "COVERING INDEX nodes_by_repo_kind")
		require.Contains(t, plan, "from_id=?")
		require.NotContains(t, plan, "TEMP B-TREE")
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
	check()
	// Simulate the loss of adjacency indexes during a cold load.
	_, err = s.writerDB.Exec(`DROP INDEX IF EXISTS edges_by_from;
		DROP INDEX IF EXISTS edges_by_from_line;
		DROP INDEX IF EXISTS edges_by_from_line_kind`)
	require.NoError(t, err)
	check()
	_, err = s.writerDB.Exec(`DELETE FROM edges WHERE view_gen=0`)
	require.NoError(t, err)
	require.Same(t, s.stmtAllRepoCountsEdges, s.repoEdgeCountsStmt(t.Context()))
}

func BenchmarkRepoStatsExactEdgeCounts(b *testing.B) {
	for _, fanout := range []int{0, 1, 5} {
		b.Run(fmt.Sprintf("fanout-%d", fanout), func(b *testing.B) {
			s := openCatalogStore(b)
			_, err := s.writerDB.Exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<30000)
				INSERT INTO nodes(id,kind,name,repo_prefix,file_path)
				SELECT printf('r%d/f::%d',i%12,i),'function','F',printf('r%d',i%12),'f' FROM seq`)
			require.NoError(b, err)
			for j := range fanout {
				_, err := s.writerDB.Exec(`INSERT INTO edges(from_id,to_id,kind,line)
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
