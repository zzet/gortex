package store_sqlite

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestRepoPrefixesUsePayloadFreeCoveringIndex(t *testing.T) {
	s := openCatalogStore(t)
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	require.NoError(t, s.AddBatchChecked([]*graph.Node{
		{ID: "same", Kind: graph.KindFunction, RepoPrefix: "repo", Meta: map[string]any{"evidence": strings.Repeat("x", 1<<20)}},
		{ID: "duplicate", Kind: graph.KindType, RepoPrefix: "repo"},
		{ID: "unicode", Kind: graph.KindFunction, RepoPrefix: "é/日本"},
		{ID: "solo", Kind: graph.KindFunction},
	}, nil))
	require.NoError(t, s.AtGeneration(7).AddBatchChecked([]*graph.Node{
		{ID: "same", Kind: graph.KindFunction, RepoPrefix: "other"},
		{ID: "also", Kind: graph.KindType, RepoPrefix: "other"},
		{ID: "positive-empty", Kind: graph.KindFunction},
	}, nil))
	// Every statement the reader issues is recorded, whatever its text, so a
	// differently shaped prefix read cannot escape the plan check below.
	var mu sync.Mutex
	var queries []string
	prefixes := func(h *Store) []string {
		readStatementObserver = func(q string) {
			mu.Lock()
			queries = append(queries, q)
			mu.Unlock()
		}
		defer func() { readStatementObserver = nil }()
		return h.RepoPrefixes()
	}
	t.Cleanup(func() { readStatementObserver = nil })
	check := func() {
		require.Equal(t, []string{"repo", "é/日本"}, prefixes(s), "prefixes come back in index order")
		require.Equal(t, []string{"other"}, prefixes(s.AtGeneration(7)))
		require.Empty(t, prefixes(s.AtGeneration(8)))
	}
	for _, state := range keyListStatsStates(func(t *testing.T, s *Store) {
		_, err := s.writerDB.Exec("ANALYZE")
		require.NoError(t, err)
	}) {
		t.Run(state.name, func(t *testing.T) { state.apply(t, s); check() })
	}
	require.NoError(t, s.AtGeneration(7).AddBatchChecked([]*graph.Node{{ID: "new", Kind: graph.KindFunction, RepoPrefix: "later"}}, nil))
	require.Equal(t, []string{"later", "other"}, prefixes(s.AtGeneration(7)))
	require.Equal(t, []string{"repo", "é/日本"}, prefixes(s))
	mu.Lock()
	used := append([]string(nil), queries...)
	mu.Unlock()
	require.NotEmpty(t, used, "inspect the statement used by the real Reader API")
	for _, q := range used {
		plan := planOfUnbound(t, s, q)
		reads := 0
		for _, step := range strings.Split(plan, " | ") {
			if !strings.Contains(step, " nodes ") && !strings.HasSuffix(step, " nodes") {
				continue
			}
			reads++
			require.Contains(t, step, "USING COVERING INDEX nodes_by_repo_kind", "prefix reads must not fetch payload B-trees: %s", plan)
			require.NotContains(t, step, "SCAN nodes", "prefix reads seek the index, never walk all of it: %s", plan)
		}
		require.NotZero(t, reads, "the plan reads nodes: %s", plan)
	}
	require.Equal(t, strings.Repeat("x", 1<<20), s.GetNode("same").Meta["evidence"], "projection leaves the node payload unchanged")
}

func TestRepoPrefixesCoveringIndexRemainsLiveDuringColdBulk(t *testing.T) {
	s, err := openPristine(t, filepath.Join(t.TempDir(), "prefixes.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	require.True(t, s.BeginCoordinatedBulkLoad())
	var live, dropped int
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='nodes_by_repo_kind'").Scan(&live))
	require.Equal(t, 1, live)
	require.NoError(t, s.db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='nodes_by_repo'").Scan(&dropped))
	require.Zero(t, dropped, "the mandatory index must not be one of the deferred indexes")
	require.Empty(t, s.RepoPrefixes())
	nodes := []*graph.Node{}
	for i, prefix := range []string{"repo", "repo", "é/日本", ""} {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprint(i), Kind: graph.KindFunction, RepoPrefix: prefix})
	}
	require.NoError(t, s.AddBatchChecked(nodes, nil))
	require.ElementsMatch(t, []string{"repo", "é/日本"}, s.RepoPrefixes())
	require.NoError(t, s.EndCoordinatedBulkLoad())
	require.ElementsMatch(t, []string{"repo", "é/日本"}, s.RepoPrefixes())
}
