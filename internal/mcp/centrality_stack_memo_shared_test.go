package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// adjacencyMemoRepoFiles is a small call graph whose symbols share the
// "Widget" token, so one symbol search returns a candidate set whose bounded
// neighbourhood spans several files and both edge kinds the build keeps.
func adjacencyMemoRepoFiles() map[string]string {
	files := map[string]string{
		"edit.go": "package repo\n\nfunc New() {}\n",
	}
	for i := 0; i < 8; i++ {
		var b strings.Builder
		fmt.Fprintf(&b, "package repo\n\ntype Widget%d struct{ next *Widget%d }\n\n", i, (i+1)%8)
		fmt.Fprintf(&b, "func BuildWidget%d() *Widget%d {\n", i, i)
		fmt.Fprintf(&b, "\tw := &Widget%d{}\n", i)
		fmt.Fprintf(&b, "\tRenderWidget%d(w)\n", (i+1)%8)
		fmt.Fprintf(&b, "\tRenderWidget%d(nil)\n", (i+3)%8)
		b.WriteString("\tNew()\n\tmissingHelper()\n\treturn w\n}\n\n")
		fmt.Fprintf(&b, "func RenderWidget%d(w *Widget%d) {\n", i, i)
		fmt.Fprintf(&b, "\tif w != nil {\n\t\tBuildWidget%d()\n\t}\n}\n", (i+2)%8)
		files[fmt.Sprintf("widget%d.go", i)] = b.String()
	}
	return files
}

// newAdjacencyMemoFixture is the real checkout-mutation fixture over a repo
// with a call graph: a primary with its commit, a linked worktree routed
// through the lifecycle, and a server whose materializer composes the stack.
func newAdjacencyMemoFixture(t *testing.T) (*realCheckoutMutationFixture, string) {
	return newAdjacencyMemoFixtureWithFiles(t, nil)
}

func newAdjacencyMemoFixtureWithFiles(t *testing.T, extra map[string]string) (*realCheckoutMutationFixture, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	primary := filepath.Join(base, "repo")
	worktree := filepath.Join(base, "wt")
	require.NoError(t, os.Mkdir(primary, 0o755))
	files := adjacencyMemoRepoFiles()
	for name, content := range extra {
		files[name] = content
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(primary, name), []byte(content), 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(primary, ".gortex.yaml"), []byte("workspace: adjacency-memo\n"), 0o644))
	checkoutMutationGit(t, primary, "init", "--initial-branch=main")
	checkoutMutationGit(t, primary, "add", "-A")
	checkoutMutationGit(t, primary, "commit", "-m", "base")
	checkoutMutationGit(t, primary, "worktree", "add", "-b", "feature", worktree)
	// The feature branch commits a change of its own, so the checkout's
	// commit layer carries content over the dedicated root below it.
	branchFile := filepath.Join(worktree, "widget1.go")
	branchSource, err := os.ReadFile(branchFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(branchFile, []byte(strings.Replace(string(branchSource), "\tRenderWidget2(w)\n", "\tRenderWidget5(w)\n\tBuildWidget7()\n", 1)), 0o644))
	checkoutMutationGit(t, worktree, "commit", "-am", "feature change")
	// A second worktree commits a different change: its stack has other
	// generations at the same depths as the first one's.
	second := filepath.Join(base, "wt2")
	checkoutMutationGit(t, primary, "worktree", "add", "-b", "feature2", second)
	secondFile := filepath.Join(second, "widget6.go")
	secondSource, err := os.ReadFile(secondFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(secondFile, []byte(strings.Replace(string(secondSource), "\tNew()\n", "\tNew()\n\tRenderWidget0(nil)\n\tBuildWidget2()\n", 1)), 0o644))
	checkoutMutationGit(t, second, "commit", "-am", "second feature change")

	store, err := store_sqlite.Open(filepath.Join(base, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	cfgPath := filepath.Join(base, "config.yaml")
	global := &config.GlobalConfig{}
	global.SetConfigPath(cfgPath)
	require.NoError(t, global.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	bm := search.NewNull()
	mi := indexer.NewMultiIndexer(store, registry, bm, cm, zap.NewNop())
	leases := graphview.NewLeaseManager()
	lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		MultiIndexer: mi, ConfigManager: cm, Graph: store,
		Logger: zap.NewNop(), ViewLeases: leases,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lifecycle.Close() })
	runtime, err := indexer.NewDedicatedBaseRuntime(store, lifecycle.ViewLeases())
	require.NoError(t, err)
	require.NoError(t, lifecycle.SetDedicatedBaseCleanupRuntime(runtime))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	registered, err := lifecycle.Register(ctx, config.RepoEntry{Path: primary, Name: "repo"}, indexer.TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, registered.CatalogErr)
	overview, err := lifecycle.FamiliesOverview(ctx, registered.FamilyID)
	require.NoError(t, err)
	checkoutID, primaryID := "", ""
	for _, family := range overview.Families {
		for _, checkout := range family.Checkouts {
			if pathkey.EqualPaths(checkout.RootPath, worktree) {
				checkoutID = checkout.CheckoutID
			}
			if pathkey.EqualPaths(checkout.RootPath, second) {
				primaryID = checkout.CheckoutID
			}
		}
	}
	require.NotEmpty(t, checkoutID)
	require.True(t, lifecycle.ActivateCheckout(checkoutID, "adjacency-memo-test"))
	require.Eventually(t, func() bool {
		route, found, routeErr := store.Catalog().GetCheckoutRoute(ctx, checkoutID)
		return routeErr == nil && found && route.State == store_sqlite.RouteActive &&
			route.CommitGenerationID > 0 && route.DirtyGenerationID > 0
	}, 40*time.Second, 20*time.Millisecond, "the worktree did not publish its initial route")
	publisher, err := indexer.NewInitialBasePublisher(lifecycle)
	require.NoError(t, err)
	t.Cleanup(publisher.Close)

	engine := query.NewEngine(store)
	engine.SetSearch(bm)
	srv := NewServer(engine, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer: mi, ConfigManager: cm,
	})
	srv.SetMaterializer(&graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases})
	srv.lifecycle = lifecycle
	// Publications prewarm the route they flip to, masks and the newest
	// generation's rows, as the daemon wires it.
	srv.wireRoutePrewarm()
	f := &realCheckoutMutationFixture{
		srv: srv, store: store,
		primary: primary, worktree: worktree, checkoutID: checkoutID,
	}
	// Publish the family's committed base, as the daemon does after warm-up,
	// and let one edit recompose the route over it: the stack is then the
	// dedicated root with the working tree on top, the live daemon's shape.
	out := publisher.PublishRepo(ctx, registered.Prefix)
	require.NoError(t, out.Err)
	require.Empty(t, out.Skipped, "the committed base was not published: %s", out.Skipped)
	written := f.edit(t, worktree, map[string]any{
		"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func New() {}\n\nfunc Extra() { New() }",
	})
	require.False(t, written.IsError, viewResultText(t, written))
	f.awaitMutation(t, worktree, written)
	return f, primaryID
}

// Independent searches mint independent continuation sequences. Keep cursor
// validity, page/version, ordered rows and all other response fields in parity.
func symbolSearchComparableReply(t *testing.T, text string) map[string]any {
	t.Helper()
	var answer map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &answer))
	if raw, exists := answer["next_cursor"]; exists {
		encoded, ok := raw.(string)
		require.True(t, ok)
		cursor, valid := parseSymbolCursor(encoded)
		require.True(t, valid, "a continuation must remain a valid sequence cursor")
		require.NotEmpty(t, cursor.Sequence)
		require.Equal(t, 1, cursor.Page)
		cursor.Sequence = "independent-search"
		answer["next_cursor"] = cursor
	}
	return answer
}
