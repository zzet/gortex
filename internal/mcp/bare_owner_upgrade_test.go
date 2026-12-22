//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/testutil/bareowner"
)

func TestPublishedBareOwnerFeatureDependencies(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	seed, bare := filepath.Join(base, "seed"), filepath.Join(base, "hub")
	main, feature := filepath.Join(base, "main"), filepath.Join(base, "feature")
	require.NoError(t, os.Mkdir(seed, 0o755))
	writeSource := func(root, calls string) {
		t.Helper()
		data := "package sample\nfunc MainOnly() {}\nfunc BranchOnly() {}\nfunc UnstagedOnly() {}\nfunc Selected() { " + calls + " }\n"
		require.NoError(t, os.WriteFile(filepath.Join(root, "demo.go"), []byte(data), 0o644))
	}
	checkoutMutationGit(t, seed, "init", "--initial-branch=main")
	writeSource(seed, "MainOnly()")
	require.NoError(t, os.WriteFile(filepath.Join(seed, ".gortex.yaml"), []byte("workspace: bare-fixture\n"), 0o644))
	checkoutMutationGit(t, seed, "add", ".")
	checkoutMutationGit(t, seed, "commit", "-m", "main")
	checkoutMutationGit(t, base, "clone", "--bare", seed, bare)
	checkoutMutationGit(t, bare, "worktree", "add", main, "main")
	checkoutMutationGit(t, bare, "worktree", "add", "-b", "feature", feature)
	writeSource(feature, "BranchOnly()")
	checkoutMutationGit(t, feature, "commit", "-am", "feature")
	writeSource(feature, "BranchOnly(); UnstagedOnly()")

	store, err := store_sqlite.Open(filepath.Join(base, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	family, graphID := indexer.FamilyIDFor(bare), indexer.GraphIDFor("repo")
	bareowner.SeedPublished(t, store, bare, bare, family, graphID, "repo")
	ctx := t.Context()
	rememberCheckout := func(id, root string, mode store_sqlite.CheckoutMode) {
		t.Helper()
		// Git prints forward slashes on Windows; discovery stores the cleaned path.
		gitDir := filepath.Clean(checkoutMutationGit(t, root, "rev-parse", "--absolute-git-dir"))
		require.NoError(t, store.Catalog().UpsertCheckout(ctx, store_sqlite.Checkout{
			CheckoutID: id, Incarnation: "inc-" + id, FamilyID: family, RootPath: root,
			GitDir: gitDir, AdminName: filepath.Base(gitDir), State: store_sqlite.CheckoutStateReady,
			HeadRef: checkoutMutationGit(t, root, "symbolic-ref", "HEAD"), HeadCommit: checkoutMutationGit(t, root, "rev-parse", "HEAD"),
			HeadTree: checkoutMutationGit(t, root, "rev-parse", "HEAD^{tree}"), DesiredMode: mode, EffectiveMode: mode,
		}))
	}
	rememberCheckout("existing-main", main, store_sqlite.CheckoutModeDedicated)
	require.NoError(t, store.Catalog().UpsertTrackingIntent(ctx, store_sqlite.TrackingIntent{
		IntentID: "mapped-config", CheckoutID: "existing-main", SourceKind: store_sqlite.IntentSourceManualConfig, SourceLocator: main, Active: true,
	}))
	rememberCheckout(viewTestWorktree, feature, store_sqlite.CheckoutModeAutomatic)
	oldCommit := writeViewCommitGeneration(t, store, graphID)
	routeViewCheckout(t, store, graphID, oldCommit, writeViewDirtyGeneration(t, store, graphID, oldCommit), store_sqlite.RouteActive)

	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: bare, Name: "repo"}}}
	cfgPath := filepath.Join(base, "config.yaml")
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	searcher := search.NewNull()
	mi := indexer.NewMultiIndexer(store, reg, searcher, cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(t.Context()) })
	leases := graphview.NewLeaseManager()
	lc, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{MultiIndexer: mi, ConfigManager: cm, Graph: store, ViewLeases: leases})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lc.Close() })
	publisher, err := indexer.NewDedicatedBaseRuntime(store, leases)
	require.NoError(t, err)
	require.NoError(t, lc.SetDedicatedBaseCleanupRuntime(publisher))
	// The daemon always runs the shared committed-base publisher, and the owner transfer queues its rebuild there.
	basePublisher, err := indexer.NewInitialBasePublisher(lc)
	require.NoError(t, err)
	t.Cleanup(basePublisher.Close)
	require.NoError(t, lc.Seed(ctx))
	owner, found, err := store.Catalog().GetDedicatedGraph(ctx, graphID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "existing-main", owner.OwnerCheckoutID)
	require.True(t, lc.ActivateCheckout(viewTestWorktree, "test feature view after bare-root migration"))

	engine := query.NewEngine(store)
	engine.SetSearch(searcher)
	srv := NewServer(engine, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{MultiIndexer: mi, ConfigManager: cm})
	srv.SetMaterializer(&graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases})
	srv.lifecycle = lc
	call := func(name string, args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		tool := srv.mcpServer.GetTool(name)
		require.NotNil(t, tool)
		result, err := tool.Handler(WithSessionCWD(ctx, main), makeReq(name, args))
		require.NoError(t, err)
		require.False(t, result.IsError, toolResultText(result))
		return result
	}
	for _, view := range []map[string]any{{"kind": "worktree", "path": feature}, {"kind": "worktree", "checkout_id": viewTestWorktree}} {
		result := call("relations", map[string]any{
			"operation": "dependencies", "target": map[string]any{"symbol": "repo/demo.go::Selected"}, "view": view,
			"options": map[string]any{"require_exact": true, "require_fresh": true, "freshness_scope": "relations", "wait_deadline": time.Now().Add(20 * time.Second).UTC().Format(time.RFC3339Nano)},
		})
		freshness := resultFreshness(t, result)
		require.Equal(t, true, freshness["exact"])
		require.Equal(t, true, freshness["fresh"])
		require.Equal(t, viewTestWorktree, freshness["checkout_id"])
		require.Contains(t, toolResultText(result), "BranchOnly")
		require.Contains(t, toolResultText(result), "UnstagedOnly")
		require.NotContains(t, toolResultText(result), "MainOnly")
	}
	disk := call("read", map[string]any{"operation": "file", "target": map[string]any{"file": filepath.Join(feature, "demo.go")},
		"view": map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}, "options": map[string]any{"require_exact": true}})
	require.Equal(t, true, resultFreshness(t, disk)["exact"])
	require.Contains(t, toolResultText(disk), "BranchOnly(); UnstagedOnly()")
}
