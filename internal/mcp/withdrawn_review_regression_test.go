//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func TestMCPOutlineCacheInvalidatesOnRepoWithdrawal(t *testing.T) {
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "mcp-outline-withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "app/main.go", Name: "main.go", Kind: graph.KindFile, FilePath: "app/main.go", RepoPrefix: "app", Language: "go", WorkspaceID: "ws"},
		{ID: "app/main.go::AppFn", Name: "AppFn", Kind: graph.KindFunction, FilePath: "app/main.go", RepoPrefix: "app", Language: "go", WorkspaceID: "ws", StartLine: 1, EndLine: 5},
		{ID: "live/main.go", Name: "main.go", Kind: graph.KindFile, FilePath: "live/main.go", RepoPrefix: "live", Language: "go", WorkspaceID: "ws"},
		{ID: "live/main.go::LiveFn", Name: "LiveFn", Kind: graph.KindFunction, FilePath: "live/main.go", RepoPrefix: "live", Language: "go", WorkspaceID: "ws", StartLine: 1, EndLine: 5},
	}, nil))

	eng := query.NewEngine(store)
	s := NewServer(eng, store, nil, nil, nil, nil)
	t.Cleanup(s.DrainBackground)
	s.RunAnalysis()
	ctx := outlineBoundContext(s, "outline-withdrawn", "ws", map[string]bool{"app": true, "live": true})

	// Warm get_repo_outline cache BEFORE withdrawal.
	res1, err := s.handleGetRepoOutline(ctx, makeReq("get_repo_outline", map[string]any{"format": "json"}))
	require.NoError(t, err)
	json1 := resultJSON(t, res1)
	summary1, ok := json1["summary"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, float64(4), summary1["total_nodes"], "pre-withdrawal outline should count both repos")
	require.NotEmpty(t, s.outlineResponses.keys, "outline response cache should be populated")

	// Withdraw "app" without mutating SQLite rows yet.
	release := store.WithdrawRepoPrefix("app")
	defer release()

	res2, err := s.handleGetRepoOutline(ctx, makeReq("get_repo_outline", map[string]any{"format": "json"}))
	require.NoError(t, err)
	json2 := resultJSON(t, res2)
	summary2, ok := json2["summary"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, float64(2), summary2["total_nodes"], "cached get_repo_outline must invalidate on withdrawal and omit withdrawn repo")
	body2, err := json.Marshal(json2)
	require.NoError(t, err)
	assert.NotContains(t, string(body2), "app/main.go")
}

func TestMCPAnalyzeErrorSurfaceAndUntestedExcludeWithdrawn(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "mcp-analyze-withdrawn.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "app/err.go::AppThrower", Name: "AppThrower", Kind: graph.KindFunction, FilePath: "app/err.go", RepoPrefix: "app", Language: "go", StartLine: 1, EndLine: 20},
		{ID: "app/err.go::AppErr", Name: "AppErr", Kind: graph.KindType, FilePath: "app/err.go", RepoPrefix: "app", Language: "go"},
		{ID: "app/err.go::AppMsg", Name: "app boom", Kind: graph.KindString, FilePath: "app/err.go", RepoPrefix: "app", Language: "go", Meta: map[string]any{"context": "error_msg"}},
		{ID: "live/err.go::LiveThrower", Name: "LiveThrower", Kind: graph.KindFunction, FilePath: "live/err.go", RepoPrefix: "live", Language: "go", StartLine: 1, EndLine: 20},
		{ID: "live/err.go::LiveErr", Name: "LiveErr", Kind: graph.KindType, FilePath: "live/err.go", RepoPrefix: "live", Language: "go"},
		{ID: "live/err.go::LiveMsg", Name: "live boom", Kind: graph.KindString, FilePath: "live/err.go", RepoPrefix: "live", Language: "go", Meta: map[string]any{"context": "error_msg"}},
	}, []*graph.Edge{
		{From: "app/err.go::AppThrower", To: "app/err.go::AppErr", Kind: graph.EdgeThrows, FilePath: "app/err.go", Line: 5},
		{From: "app/err.go::AppThrower", To: "app/err.go::AppMsg", Kind: graph.EdgeEmits, FilePath: "app/err.go", Line: 5},
		{From: "live/err.go::LiveThrower", To: "live/err.go::LiveErr", Kind: graph.EdgeThrows, FilePath: "live/err.go", Line: 5},
		{From: "live/err.go::LiveThrower", To: "live/err.go::LiveMsg", Kind: graph.EdgeEmits, FilePath: "live/err.go", Line: 5},
	}))

	eng := query.NewEngine(store)
	s := NewServer(eng, store, nil, nil, nil, nil)
	t.Cleanup(s.DrainBackground)

	release := store.WithdrawRepoPrefix("app")
	defer release()

	// analyze kind=error_surface must omit AppThrower / AppErr / app boom.
	errSurf, err := s.handleAnalyze(context.Background(), makeReq("analyze", map[string]any{"kind": "error_surface", "format": "json"}))
	require.NoError(t, err)
	errSurfText, err := json.Marshal(resultJSON(t, errSurf))
	require.NoError(t, err)
	assert.NotContains(t, string(errSurfText), "AppThrower")
	assert.NotContains(t, string(errSurfText), "app boom")
	assert.Contains(t, string(errSurfText), "LiveThrower")

	// get_untested_symbols reaches NodesByKindInScope(prefixes=nil); must omit AppThrower.
	untested, err := s.handleGetUntestedSymbols(context.Background(), makeReq("get_untested_symbols", map[string]any{}))
	require.NoError(t, err)
	untestedText, err := json.Marshal(resultJSON(t, untested))
	require.NoError(t, err)
	assert.NotContains(t, string(untestedText), "AppThrower")
	assert.Contains(t, string(untestedText), "LiveThrower")
}

// TestMCPPinnedReaderSeesWithdrawnRepoAcrossMultiStepToolWhileNewReaderExcludesIt
// verifies the maintainer-decided pinned-reader contract: an MCP request
// admitted before withdrawal starts gets an AllowingWithdrawn view via its
// RepositoryReadLease so multi-step tools stay consistent until the request
// ends, while a new request admitted after withdrawal excludes the repo.
func TestMCPPinnedReaderSeesWithdrawnRepoAcrossMultiStepToolWhileNewReaderExcludesIt(t *testing.T) {
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "mcp-pinned-reader.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.AddBatchChecked([]*graph.Node{
		{ID: "app/main.go::PinnedFn", Name: "PinnedFn", QualName: "app.PinnedFn", Kind: graph.KindFunction, FilePath: "app/main.go", RepoPrefix: "app", Language: "go", StartLine: 1, EndLine: 5},
		{ID: "live/main.go::CallerFn", Name: "CallerFn", QualName: "live.CallerFn", Kind: graph.KindFunction, FilePath: "live/main.go", RepoPrefix: "live", Language: "go", StartLine: 1, EndLine: 5},
	}, []*graph.Edge{
		{From: "live/main.go::CallerFn", To: "app/main.go::PinnedFn", Kind: graph.EdgeCalls, FilePath: "live/main.go", Line: 3, CrossRepo: true},
	}))
	require.NoError(t, store.BulkUpsertSymbolFTS("app", []graph.SymbolFTSItem{
		{NodeID: "app/main.go::PinnedFn", Tokens: "PinnedFn app"},
	}))
	require.NoError(t, store.BulkUpsertSymbolFTS("live", []graph.SymbolFTSItem{
		{NodeID: "live/main.go::CallerFn", Tokens: "CallerFn live"},
	}))

	eng := query.NewEngine(store)
	eng.SetSearch(search.NewSymbolSearcherBackend(store))
	s := NewServer(eng, store, nil, nil, nil, nil)
	t.Cleanup(s.DrainBackground)

	leases := graphview.NewLeaseManager()
	regApp, err := leases.RegisterRepositoryOwnerHandle(graphview.RepositoryOwner{
		GraphID: "g-app", CheckoutID: "c-app", Incarnation: "i-app", RepoPrefix: "app",
	}, nil)
	require.NoError(t, err)
	require.NoError(t, leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID: "g-live", CheckoutID: "c-live", Incarnation: "i-live", RepoPrefix: "live",
	}))

	// 1. Admit Request A BEFORE withdrawal begins.
	leaseA := leases.AcquireServingRepositoryRead()
	defer leaseA.Release()
	ctxA := withRequestRepositoryScope(context.Background(), leaseA)

	// Step 1 of Request A finds PinnedFn before withdrawal.
	require.NotNil(t, s.engineFor(ctxA).GetSymbol("app/main.go::PinnedFn"))

	// 2. Removal starts: withdraw "app" and close its admission in leases.
	releaseWithdrawal := store.WithdrawRepoPrefix("app")
	defer releaseWithdrawal()
	_, err = leases.CloseRepositoryRegistration(regApp)
	require.NoError(t, err)

	// 3. Step 2 of Request A (already running) STILL sees PinnedFn via readerFor,
	// engineFor (GetSymbol, SearchSymbols, FindUsages), and does not fail halfway.
	assert.NotNil(t, s.readerFor(ctxA).GetNode("app/main.go::PinnedFn"), "pinned readerFor must still see withdrawn repo")
	engA := s.engineFor(ctxA)
	assert.NotNil(t, engA.GetSymbol("app/main.go::PinnedFn"), "pinned engineFor.GetSymbol must still see withdrawn repo")
	hitsA := engA.SearchSymbols("PinnedFn", 10)
	require.Len(t, hitsA, 1, "pinned engineFor.SearchSymbols must still see withdrawn repo")
	assert.Equal(t, "app/main.go::PinnedFn", hitsA[0].ID)
	usagesA := engA.FindUsages("app/main.go::PinnedFn")
	assert.NotEmpty(t, usagesA.Edges, "pinned engineFor.FindUsages must still see edges to withdrawn repo")
	assert.False(t, s.isRepoWithdrawnForCtx(ctxA, "app"))

	// 4. Request B admitted AFTER withdrawal does NOT see "app".
	leaseB := leases.AcquireServingRepositoryRead()
	defer leaseB.Release()
	ctxB := withRequestRepositoryScope(context.Background(), leaseB)

	assert.Nil(t, s.readerFor(ctxB).GetNode("app/main.go::PinnedFn"), "new readerFor admitted after withdrawal must hide app")
	engB := s.engineFor(ctxB)
	assert.Nil(t, engB.GetSymbol("app/main.go::PinnedFn"))
	assert.Empty(t, engB.SearchSymbols("PinnedFn", 10))
	assert.Empty(t, engB.FindUsages("app/main.go::PinnedFn").Edges)
	assert.True(t, s.isRepoWithdrawnForCtx(ctxB, "app"))
}
