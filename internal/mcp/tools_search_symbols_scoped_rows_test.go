//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// A repo-scoped symbol search ranks inside the scoped repository's run of the
// symbol index, so every other repository defining the same Close methods
// changes neither the hits, nor the rows the index search returns, nor the
// graph rows read to hydrate them.
func TestSearchSymbolsScopedNeverScansAndRowsStayFlat(t *testing.T) {
	store := openContractCoreCapStore(t)
	addSearchRowsRepo(t, store, "a")
	counter := newScopedReadCounter(store)
	eng := query.NewEngine(counter)
	// The daemon searches the store itself rather than the request reader;
	// the counter is that store with its index reads counted.
	eng.SetSearch(search.NewSwappable(search.NewHybrid(search.NewSymbolSearcherBackend(counter), nil, nil)))
	eng.SetRerank(nil)
	srv := NewServer(eng, counter, nil, nil, zap.NewNop(), nil)
	off := false
	srv.SetSearchConfig(config.SearchConfig{RerankEmbedder: &off})
	installContractCoreKindTestRuntime(t, srv)
	find := func() string {
		hits := scopedRowCall(t, srv, srv.handleSearchSymbols, t.Context(), "search_symbols", map[string]any{"query": "Close", "repo": "a", "limit": 5, "expand": "none", "assist": "never", "format": "json"})
		narrow := scopedRowCall(t, srv, srv.handleSearchSymbols, t.Context(), "search_symbols", map[string]any{"query": "Close", "repo": "a", "path": "net", "limit": 5, "expand": "none", "assist": "never", "format": "json"})
		return "[" + hits + "," + narrow + "]"
	}
	var payload []map[string]any
	require.NoError(t, json.Unmarshal([]byte(find()), &payload))
	require.Len(t, respIDs(payload[0]), 3, "each of the scoped repository's Close methods is found")
	for id := range respIDs(payload[0]) {
		require.Regexp(t, `^a/`, id)
	}
	require.Len(t, respIDs(payload[1]), 1)
	for _, args := range []map[string]any{
		{"query": "Close", "path": "n?t/*.go"},
		{"query": "Close", "path": "net/*.go"},
		{"query": "Close path:**/conn.go"},
	} {
		args["repo"], args["format"] = "a", "json"
		out := resultJSON(t, callTool(t, srv, "search_symbols", args))
		require.Equal(t, []string{"a/net/conn.go::Conn.Close"}, resultIDs(out))
		require.Nil(t, out["filters_relaxed"])
	}
	miss := resultJSON(t, callTool(t, srv, "search_symbols", map[string]any{
		"query": "Close", "kind": "method", "repo": "a", "path": "net/*_test.go", "format": "json",
	}))
	require.Empty(t, resultIDs(miss), "relaxing field clauses must not discard the path filter")
	for _, tc := range []struct {
		clause string
		want   int
	}{
		{"path:net/*.go", 1}, // glob survives the language retry
		{"path:net", 3},      // a sole inline literal can be relaxed
	} {
		out := resultJSON(t, callTool(t, srv, "search_symbols", map[string]any{
			"query": "Close lang:py " + tc.clause, "repo": "a", "format": "json",
		}))
		require.Equal(t, true, out["filters_relaxed"], tc.clause)
		require.Len(t, resultIDs(out), tc.want, tc.clause)
		require.Contains(t, resultIDs(out), "a/net/conn.go::Conn.Close")
	}
	requireScopedReadsStayFlat(t, counter, func() {
		for i := range 5 {
			addSearchRowsRepo(t, store, fmt.Sprintf("unrelated%d", i))
		}
	}, find)
	reads := counter.rows()
	require.Positive(t, reads["SearchSymbolBundlesRepoScopedContext"], "the repository-scoped index search is counted")
	require.Positive(t, reads["SearchSymbolBundlesPathScopedContext"], "the path-scoped index search is counted")
}
