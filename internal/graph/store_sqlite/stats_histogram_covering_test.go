package store_sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRepoStatsHistogramUpgradeAndFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repos.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	_, err = s.writerDB.Exec(`INSERT INTO nodes(id, view_gen, repo_prefix, kind, language, name, file_path) VALUES
		('x',0,'a','function','go','X','x'), ('y',0,'a','','','Y','y'),
		('z',0,'b','function','go','Z','z'), ('g',0,'','function','go','G','g'),
		('x',1,'other','type','rust','X','x');
		DROP INDEX nodes_stats_histogram;
		CREATE INDEX nodes_stats_histogram ON nodes(view_gen,kind,language);
		PRAGMA user_version=47`)
	require.NoError(t, err)
	// Check before Open's planner repair can mask a missing ANALYZE.
	require.NoError(t, applyInPlaceMigrations(s.writerDB, pendingBetween(47, 48, schemaMigrations)))
	var stat string
	require.NoError(t, s.writerDB.QueryRow(`SELECT stat FROM sqlite_stat1 WHERE idx='nodes_stats_histogram'`).Scan(&stat))
	require.NotEmpty(t, stat)
	require.NoError(t, s.Close())
	s, err = Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	plan := sqliteExplainPlan(t, s.db, `SELECT repo_prefix, kind, language, COUNT(*) FROM nodes WHERE repo_prefix <> '' AND view_gen = ? GROUP BY repo_prefix, kind, language`, 0)
	require.Contains(t, plan, "COVERING INDEX nodes_stats_histogram")
	require.NotContains(t, plan, "TEMP B-TREE")
	check := func() {
		t.Helper()
		stats, err := s.RepoStatsContext(t.Context())
		require.NoError(t, err)
		require.Len(t, stats, 2)
		require.Equal(t, 2, stats["a"].TotalNodes)
		require.Equal(t, 1, stats["a"].ByKind[""])
		require.Equal(t, 1, stats["a"].ByLanguage[""])
		require.Equal(t, 1, stats["b"].ByLanguage["go"])
		other, err := s.AtGeneration(1).RepoStatsContext(t.Context())
		require.NoError(t, err)
		require.Len(t, other, 1)
		require.Equal(t, 1, other["other"].ByKind["type"])
	}
	check()
	_, err = s.writerDB.Exec("DROP INDEX nodes_stats_histogram")
	require.NoError(t, err)
	check()
}

func TestRepoStatsHistogramEmptyUpgrade(t *testing.T) {
	s := openCatalogStore(t)
	_, err := s.writerDB.Exec(`DROP INDEX nodes_stats_histogram;
		CREATE INDEX nodes_stats_histogram ON nodes(view_gen,kind,language);
		ANALYZE sqlite_schema;
		PRAGMA user_version=47`)
	require.NoError(t, err)
	require.NoError(t, applyInPlaceMigrations(s.writerDB, pendingBetween(47, 48, schemaMigrations)))
	var rows int
	require.NoError(t, s.writerDB.QueryRow(`SELECT COUNT(*) FROM sqlite_stat1 WHERE idx='nodes_stats_histogram'`).Scan(&rows))
	require.Zero(t, rows)
}

func TestStatsHistogramCoveringPlan(t *testing.T) {
	s := openPayloadStore(t)
	for _, column := range []string{"kind", "language"} {
		rows, err := s.db.Query("EXPLAIN QUERY PLAN SELECT "+column+", COUNT(*) FROM nodes WHERE view_gen = ? GROUP BY "+column, 0)
		require.NoError(t, err)
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan = append(plan, detail)
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.Contains(t, strings.Join(plan, "\n"), "COVERING INDEX nodes_stats_histogram (view_gen=?)")
	}
}

func TestStatsHistogramCoveringPreservesMembershipAndBulkFallback(t *testing.T) {
	s := openPayloadStore(t)
	seedPayloadControlPlane(t, s)
	generation, selected, err := s.BeginPayloadGeneration(t.Context(), payloadRequest())
	require.NoError(t, err)
	nodes := []*graph.Node{
		{ID: "repo/a.go::Known", Kind: graph.KindFunction, Language: "go", RepoPrefix: "repo"},
		{ID: "external", Kind: graph.NodeKind("unknown"), Language: "custom"},
		{ID: "empty", Kind: graph.NodeKind(""), Language: ""},
	}
	require.NoError(t, s.AddBatchChecked(nodes, nil))
	require.NoError(t, selected.AddBatchChecked(nodes[:1], nil))
	check := func() {
		for _, handle := range []*Store{s, selected, s.AtGeneration(generation + 1)} {
			legacy := handle.Stats()
			checked, err := handle.StatsContext(t.Context())
			require.NoError(t, err)
			require.Equal(t, legacy, checked)
		}
		got, err := s.StatsContext(t.Context())
		require.NoError(t, err)
		require.Equal(t, map[string]int{"function": 1, "unknown": 1, "": 1}, got.ByKind)
		require.Equal(t, map[string]int{"go": 1, "custom": 1, "": 1}, got.ByLanguage)
		got, err = selected.StatsContext(t.Context())
		require.NoError(t, err)
		require.Equal(t, map[string]int{"function": 1}, got.ByKind)
		require.Equal(t, map[string]int{"go": 1}, got.ByLanguage)
	}
	check()
	// Prepared readers must remain valid when cold bulk temporarily drops a
	// read index; the query has no mandatory INDEXED BY dependency.
	_, err = s.writerDB.Exec("DROP INDEX nodes_stats_histogram")
	require.NoError(t, err)
	check()
	_, err = s.writerDB.Exec(nodesStatsHistogramIndexDDL)
	require.NoError(t, err)
	check()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := s.StatsContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, graph.GraphStats{}, got)
}

func TestStatsHistogramCoveringMigratesVersion35(t *testing.T) {
	path := filepath.Join(t.TempDir(), "histograms.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, s.AddBatchChecked([]*graph.Node{{ID: "untitled", Kind: graph.KindFunction}}, nil))
	_, err = s.writerDB.Exec("DROP INDEX nodes_stats_histogram; PRAGMA user_version=35")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	s, err = Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	var version, present int
	require.NoError(t, s.db.QueryRow("PRAGMA user_version").Scan(&version))
	// Open applies every later additive migration too; the v36 histogram
	// itself remains proven by the exact index and membership assertions below.
	require.Equal(t, currentSchemaVersion, version)
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name='nodes_stats_histogram'").Scan(&present))
	require.Equal(t, 1, present)
	got, err := s.StatsContext(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, got.ByKind["function"])
	require.Equal(t, 1, got.ByLanguage[""])
}

func TestStatsHistogramCoveringColdBulkLifecycle(t *testing.T) {
	s, err := openPristine(t, filepath.Join(t.TempDir(), "bulk.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.True(t, s.BeginCoordinatedBulkLoad())
	var present int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name='nodes_stats_histogram'").Scan(&present))
	require.Zero(t, present)
	require.NoError(t, s.AddBatchChecked([]*graph.Node{{ID: "nameless", Kind: graph.KindFunction, Language: "go"}}, nil))
	before, err := s.StatsContext(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, s.Stats())
	require.NoError(t, s.EndCoordinatedBulkLoad())
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name='nodes_stats_histogram'").Scan(&present))
	require.Equal(t, 1, present)
	after, err := s.StatsContext(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
}

// The histogram index must not redirect full ordered reads through a sort.
func TestStatsHistogramOrderedReadProtection(t *testing.T) {
	s := openPayloadStore(t)
	seedPayloadControlPlane(t, s)
	generation, selected, err := s.BeginPayloadGeneration(t.Context(), payloadRequest())
	require.NoError(t, err)
	nodes := []*graph.Node{
		{ID: "z", Kind: graph.NodeKind("unknown"), Language: ""},
		{ID: "a", Kind: graph.KindFunction, Language: "go"},
	}
	require.NoError(t, s.AddBatchChecked(nodes, nil))
	require.NoError(t, selected.AddBatchChecked(nodes[:1], nil))
	check := func() {
		for _, handle := range []*Store{s, selected, s.AtGeneration(generation + 1)} {
			all := handle.AllNodes()
			bounded, truncated, err := handle.ContractAnalysisNodesContext(t.Context(), 16)
			require.NoError(t, err)
			require.False(t, truncated)
			if len(all) == 0 {
				require.Empty(t, bounded)
			} else {
				require.Equal(t, all, bounded)
			}
			var fullIDs, lightIDs []string
			for _, n := range all {
				fullIDs = append(fullIDs, n.ID)
			}
			for n := range handle.NodesLightSeq() {
				lightIDs = append(lightIDs, n.ID)
			}
			require.Equal(t, fullIDs, lightIDs)
			expected := []string(nil)
			switch handle.viewGen {
			case 0:
				expected = []string{"a", "z"}
			case generation:
				expected = []string{"z"}
			}
			require.Equal(t, expected, fullIDs)
			for _, query := range []string{baseAllNodesSQL, generationAllNodesSQL, nodesLightOrderedSQL, contractAnalysisNodesSQL} {
				args := []any{handle.viewGen}
				if query == contractAnalysisNodesSQL {
					args = append(args, 17) // The production limit+1 truncation probe.
				}
				rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
				require.NoError(t, err)
				var plan []string
				for rows.Next() {
					var id, parent, unused int
					var detail string
					require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
					plan = append(plan, detail)
				}
				require.NoError(t, rows.Err())
				require.NoError(t, rows.Close())
				require.Contains(t, strings.Join(plan, "\n"), "nodes_by_generation")
				require.NotContains(t, strings.Join(plan, "\n"), "TEMP B-TREE")
			}
		}
	}
	check()
	_, err = s.writerDB.Exec("DROP INDEX nodes_stats_histogram")
	require.NoError(t, err)
	check()
	_, err = s.writerDB.Exec(nodesStatsHistogramIndexDDL)
	require.NoError(t, err)
	check()
}
