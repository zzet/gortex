package store_sqlite

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// The same corpus must be readable before and after sealing. Fixtures exercise
// the projections called by full resolve, dataflow and the test-edge pass.
func TestColdBulkReadCompatibility(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s.BeginBulkLoad()
	require.Equal(t, "cold", s.BulkLoadWindow())
	s.AddBatch([]*graph.Node{
		{ID: "repo/types.go::Server", Name: "Server", Kind: graph.KindType, Language: "go", FilePath: "repo/types.go", RepoPrefix: "repo"},
		{ID: "repo/methods.go::Server.Run", Name: "Run", Kind: graph.KindMethod, Language: "go", FilePath: "repo/methods.go", RepoPrefix: "repo"},
		{ID: "repo/caller", Name: "caller", Kind: graph.KindFunction, Language: "java", FilePath: "repo/test.java", RepoPrefix: "repo"},
	}, []*graph.Edge{
		{From: "repo/methods.go::Server.Run", To: "repo/methods.go::Server", Kind: graph.EdgeMemberOf, FilePath: "repo/methods.go"},
		{From: "repo/caller", To: "unresolved::work", Kind: graph.EdgeCalls, FilePath: "repo/test.java", Line: 3, Meta: map[string]any{"via": "test"}},
	})
	changed, err := s.RebindGoMethodReceivers("")
	require.NoError(t, err)
	require.Equal(t, 1, changed)
	scopes := []graph.ResolverNameScope{{RepoPrefix: "repo", Languages: []string{"go"}, Names: []string{"Server", "Run"}}, {AllRepos: true, Names: []string{"caller"}}}
	names, err := s.FindNodesByResolverNameScopes(scopes)
	require.NoError(t, err)
	require.NotEmpty(t, names[0])
	census := slices.Collect(s.FrameworkCensusEdgesSeq(graph.EdgeCalls, graph.EdgeMemberOf))
	require.Len(t, census, 2)
	calls := s.GetDataflowCallEdgesByCallerIDs([]string{"repo/caller"})
	require.Len(t, calls["repo/caller"], 1)
	var tests []graph.TestEdgeProjection
	s.ScanTestCallProjections([]string{"repo/caller"}, 1, 1, func(rows []graph.TestEdgeProjection) bool { tests = append(tests, rows...); return true })
	require.Len(t, tests, 1)
	var overrides []graph.OverrideDispatchCall
	s.ScanOverrideDispatchCalls([]string{"repo"}, 1, func(rows []graph.OverrideDispatchCall) bool { overrides = append(overrides, rows...); return true })
	require.Len(t, overrides, 1)
	scoped := slices.Collect(s.EdgesInScopeSeq([]string{"repo"}, []string{"repo/test.java"}, graph.EdgeCalls))
	require.Len(t, scoped, 1)
	require.NoError(t, s.FlushBulk())
	warmNames, err := s.FindNodesByResolverNameScopes(scopes)
	require.NoError(t, err)
	require.Equal(t, names, warmNames)
	require.Equal(t, census, slices.Collect(s.FrameworkCensusEdgesSeq(graph.EdgeCalls, graph.EdgeMemberOf)))
	require.Equal(t, calls, s.GetDataflowCallEdgesByCallerIDs([]string{"repo/caller"}))
	var warmTests []graph.TestEdgeProjection
	s.ScanTestCallProjections([]string{"repo/caller"}, 1, 1, func(rows []graph.TestEdgeProjection) bool { warmTests = append(warmTests, rows...); return true })
	require.Equal(t, tests, warmTests)
	var warmOverrides []graph.OverrideDispatchCall
	s.ScanOverrideDispatchCalls([]string{"repo"}, 1, func(rows []graph.OverrideDispatchCall) bool {
		warmOverrides = append(warmOverrides, rows...)
		return true
	})
	require.Equal(t, overrides, warmOverrides)
	require.Equal(t, scoped, slices.Collect(s.EdgesInScopeSeq([]string{"repo"}, []string{"repo/test.java"}, graph.EdgeCalls)))
	// An unrelated failure cannot become an authoritative empty lookup.
	require.NoError(t, s.Close())
	_, err = s.FindNodesByResolverNameScopes(scopes)
	require.Error(t, err)
}
