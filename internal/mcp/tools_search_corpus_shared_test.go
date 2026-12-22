package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// newFTSServer indexes dir into a real sqlite store and returns a Server whose
// search reads that store's native symbol FTS — the corpus production actually
// serves. Everything the daemon's search_symbols path touches (the engine, the
// retrieval channels, the rerank) then sees the same documents and the same
// ranking it would see in a live workspace.
//
// The SymbolFTSCount gate is load-bearing: an empty corpus answers every
// "must not be returned" assertion correctly and leaves the "must be returned"
// ones as the only thing between the fixture and a silent pass.
func newFTSServer(t *testing.T, dir string, cfg config.IndexConfig) *Server {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "fts.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	idx := indexer.New(store, testRegistry(), cfg, zap.NewNop())
	_, err = idx.Index(dir)
	require.NoError(t, err)
	requireSymbolFTS(t, store)

	eng := query.NewEngine(store)
	eng.SetSearchProvider(idx.Search)
	return NewServer(eng, store, idx, nil, zap.NewNop(), nil)
}

// requireSymbolFTS fails unless the store's symbol corpus holds something.
func requireSymbolFTS(t *testing.T, store *store_sqlite.Store) {
	t.Helper()
	count, err := store.SymbolFTSCount()
	require.NoError(t, err)
	require.Greater(t, count, 0, "fixture left the symbol FTS empty — search assertions would be vacuous")
}

func corpusSearch(t *testing.T, srv *Server, args map[string]any) []map[string]any {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	req.Params.Arguments = args
	res, err := srv.handleSearchSymbols(context.Background(), req)
	require.NoError(t, err)
	require.Falsef(t, res.IsError, "search errored: %v", res.Content)
	var resp map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &resp))
	var out []map[string]any
	if results, ok := resp["results"].([]any); ok {
		for _, r := range results {
			out = append(out, r.(map[string]any))
		}
	}
	return out
}
