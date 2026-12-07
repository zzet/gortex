package store_sqlite

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestDependencyModuleProjectionColdPlansAndGenerations(t *testing.T) {
	s := openResolverProjectionTestStore(t)
	require.True(t, s.BeginCoordinatedBulkLoad())
	nodes := make([]*graph.Node, 0, 1800)
	for i := 0; i < 1200; i++ {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("zz-contract-%04d", i), Kind: graph.KindContract, RepoPrefix: "unrelated"})
	}
	want := resolverProjectionPageSize*2 + 1
	for i := 0; i < want; i++ {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("dep::module-%04d", i), Kind: graph.KindContract, RepoPrefix: "a"})
	}
	nodes = append(nodes, &graph.Node{ID: "dep:;outside", Kind: graph.KindContract}, &graph.Node{ID: "dep::not-contract", Kind: graph.KindFunction})
	s.AddBatch(nodes, nil)
	require.NoError(t, s.EndCoordinatedBulkLoad())
	foreign := s.AtGeneration(41)
	foreign.AddBatch([]*graph.Node{{ID: "dep::module-0000", Kind: graph.KindContract, RepoPrefix: "foreign"}, {ID: "dep::only-foreign", Kind: graph.KindContract, RepoPrefix: "foreign"}}, nil)
	count := 0
	for row := range s.DependencyModuleIdentitiesSeq() {
		require.Equal(t, "a", row.RepoPrefix)
		count++
	}
	require.Equal(t, want, count)
	count = 0
	for row := range foreign.DependencyModuleIdentitiesSeq() {
		require.Equal(t, "foreign", row.RepoPrefix)
		count++
	}
	require.Equal(t, 2, count)
	for range s.AtGeneration(42).DependencyModuleIdentitiesSeq() {
		t.Fatal("empty generation leaked a dependency")
	}

	for _, q := range []struct {
		name, sql string
		args      []any
	}{
		{"high_water", dependencyModuleHighWaterSQL, []any{graph.KindContract, 0}},
		{"first_page", dependencyModulePageSQL, []any{"", "dep::zzzz", graph.KindContract, 0, 256}},
		{"next_page", dependencyModulePageSQL, []any{"dep::module-0255", "dep::zzzz", graph.KindContract, 0, 256}},
	} {
		t.Run(q.name, func(t *testing.T) {
			rows, err := s.db.Query("EXPLAIN QUERY PLAN "+q.sql, q.args...)
			require.NoError(t, err)
			defer rows.Close()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			plan := strings.Join(details, "\n")
			t.Log(plan)
			require.Contains(t, plan, "SEARCH nodes")
			require.Contains(t, plan, "id>?")
			require.Contains(t, plan, "id<?")
			require.NotContains(t, plan, "SCAN nodes")
			require.NotContains(t, plan, "TEMP B-TREE")
		})
	}
}
