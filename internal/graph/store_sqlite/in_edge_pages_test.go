package store_sqlite

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func inEdgePagesFixture(t *testing.T) (s *Store, target string) {
	t.Helper()
	s, _ = openTempStore(t)
	target = graph.UnresolvedMarker + "Close"
	var edges []*graph.Edge
	for i := range 23 {
		kind := []graph.EdgeKind{graph.EdgeReferences, graph.EdgeCalls, graph.EdgeReads}[i%3]
		from := fmt.Sprintf("pkg/f%02d.go::F", i)
		edges = append(edges,
			&graph.Edge{From: from, To: target, Kind: kind, FilePath: "pkg/f.go", Line: i + 1, Meta: map[string]any{"n": fmt.Sprint(i)}},
			&graph.Edge{From: from, To: target + "d", Kind: kind, FilePath: "pkg/f.go", Line: i + 1})
	}
	s.AddBatch(nil, edges)
	return s, target
}

func readInEdgePages(t *testing.T, s *Store, target string, limit int, between func([]*graph.Edge)) (all []*graph.Edge) {
	t.Helper()
	var cursor graph.InEdgeCursor
	for page, more := 0, true; more; page++ {
		require.Less(t, page, 100, "the pages do not end")
		var edges []*graph.Edge
		var err error
		edges, cursor, more, err = s.InEdgesPage(target, cursor, limit)
		require.NoError(t, err)
		require.LessOrEqual(t, len(edges), limit)
		all = append(all, edges...)
		if between != nil {
			between(edges)
		}
	}
	return all
}

func TestInEdgesPagesCoverTheWholeList(t *testing.T) {
	s, target := inEdgePagesFixture(t)
	want := s.GetInEdges(target)
	require.Len(t, want, 23)
	for _, limit := range []int{1, 4, 8, 23, 100} {
		require.ElementsMatch(t, want, readInEdgePages(t, s, target, limit, nil), "limit %d", limit)
	}
	edges, _, more, err := s.InEdgesPage("pkg/none.go::None", graph.InEdgeCursor{}, 4)
	require.NoError(t, err)
	require.Empty(t, edges)
	require.False(t, more)
}

// Binding the edges of a page takes them off the list. The next page must still
// start where that one ended.
func TestInEdgesPagesWhileTheirEdgesAreBound(t *testing.T) {
	s, target := inEdgePagesFixture(t)
	read := readInEdgePages(t, s, target, 4, func(edges []*graph.Edge) {
		var batch []graph.EdgeReindex
		for _, edge := range edges {
			edge.To = "pkg/close.go::Close"
			batch = append(batch, graph.EdgeReindex{Edge: edge, OldTo: target})
		}
		s.ReindexEdges(batch)
	})
	require.Len(t, read, 23)
	require.Empty(t, s.GetInEdges(target))
	require.Len(t, s.GetInEdges("pkg/close.go::Close"), 23)
}

func TestInEdgesPagesWithoutTheIndex(t *testing.T) {
	s, target := inEdgePagesFixture(t)
	want := s.GetInEdges(target)
	_, err := s.writerDB.Exec(`DROP INDEX edges_by_to`)
	require.NoError(t, err)
	require.ElementsMatch(t, want, readInEdgePages(t, s, target, 4, nil))
}

func TestInEdgePagesOfAClosedStoreFail(t *testing.T) {
	s, target := inEdgePagesFixture(t)
	require.NoError(t, s.Close())
	_, _, more, err := s.InEdgesPage(target, graph.InEdgeCursor{}, 4)
	require.Error(t, err)
	require.True(t, more, "a failed read looks like the last page")
	_, err = s.RestubbedInEdges([]string{target}, 4)
	require.Error(t, err)
}

func TestRestubbedInEdges(t *testing.T) {
	s, target := inEdgePagesFixture(t)
	var batch []graph.EdgeReindex
	for _, edge := range s.GetInEdges(target)[3:8] {
		edge.To = "pkg/close.go::Close"
		graph.StashRestubProvenance(edge)
		edge.To = target
		batch = append(batch, graph.EdgeReindex{Edge: edge, OldTo: target})
	}
	s.ReindexEdges(batch)
	keys := []string{target + "d", target, target, ""}
	edges, err := s.RestubbedInEdges(keys, 100)
	require.NoError(t, err)
	require.Len(t, edges, 5)
	for _, edge := range edges {
		require.Equal(t, target, edge.To)
		require.True(t, graph.HasRestubProvenance(edge))
	}
	edges, err = s.RestubbedInEdges(keys, 2)
	require.NoError(t, err)
	require.Len(t, edges, 2)
	edges, err = s.RestubbedInEdges([]string{target + "d"}, 100)
	require.NoError(t, err)
	require.Empty(t, edges)
}

func TestInEdgesPagePlans(t *testing.T) {
	s, _ := inEdgePagesFixture(t)
	for query, seek := range map[string]string{
		inEdgesPageSQL:     "edges_by_to (view_gen=? AND to_key=? AND kind=? AND rowid>?)",
		inEdgesNextKindSQL: "edges_by_to (view_gen=? AND to_key=? AND kind>?)",
		edgesOfSQL(lookupEdgeCols, edgesOfTarget, 3) + restubbedSQL: "edges_by_to (view_gen=? AND to_key=?)",
	} {
		plan := strings.Join(explainQueryPlan(t, s, s.newEdgeReader().sql(query), strings.Count(query, "?")), "\n")
		require.Contains(t, plan, seek)
		require.NotContains(t, plan, "SCAN edges")
		require.NotContains(t, plan, "TEMP B-TREE")
	}
}
