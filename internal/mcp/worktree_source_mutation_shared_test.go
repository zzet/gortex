package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// Handler tests use the published view fixture and an observable mutation
// lease. The coordinator integration below exercises the actual publication
// path; these cases pin that every primitive honors its lease at the disk seam.
type primitiveCheckoutMutation struct {
	prepared   int
	refreshed  int
	prepareErr error
	refreshErr error
	cycle      indexer.CheckoutCycle
}

func (m *primitiveCheckoutMutation) Prepare(context.Context) error {
	m.prepared++
	return m.prepareErr
}

func (m *primitiveCheckoutMutation) Refresh(context.Context) (indexer.CheckoutCycle, error) {
	m.refreshed++
	return m.cycle, m.refreshErr
}

const primitiveWorktreeSource = "package repo\n\nfunc New() {}\n"

// realCheckoutMutationFixture uses production registration, activation,
// publication, middleware and handlers. Only its Git family and store are
// temporary: it never connects to the installed daemon.
type realCheckoutMutationFixture struct {
	srv        *Server
	store      *store_sqlite.Store
	primary    string
	worktree   string
	checkoutID string
}

func checkoutMutationGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Gortex Test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Gortex Test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		"GIT_TERMINAL_PROMPT=0")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, output)
	return strings.TrimSpace(string(output))
}

func newRealCheckoutMutationFixture(t testing.TB) *realCheckoutMutationFixture {
	return newRealCheckoutMutationFixtureWithRegistry(t, nil)
}

func newRealCheckoutMutationFixtureWithRegistry(t testing.TB, configure func(*parser.Registry)) *realCheckoutMutationFixture {
	t.Helper()
	return newRealCheckoutMutationFixtureWithSetup(t, configure, nil)
}

func newRealCheckoutMutationFixtureWithSetup(t testing.TB, configure func(*parser.Registry), beforeRegister func(*indexer.CheckoutLifecycle, string)) *realCheckoutMutationFixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	primary := filepath.Join(base, "repo")
	worktree := filepath.Join(base, "wt")
	require.NoError(t, os.Mkdir(primary, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(primary, "edit.go"), []byte("package repo\n\nfunc Old() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(primary, ".gortex.yaml"), []byte("workspace: checkout-mutations\n"), 0o644))
	checkoutMutationGit(t, primary, "init", "--initial-branch=main")
	checkoutMutationGit(t, primary, "add", "-A")
	checkoutMutationGit(t, primary, "commit", "-m", "base")
	checkoutMutationGit(t, primary, "worktree", "add", "-b", "feature", worktree)
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "edit.go"), []byte(primitiveWorktreeSource), 0o644))

	return openRealCheckoutMutationFixture(t, base, configure, beforeRegister)
}

// A subprocess crash leaves the real checkout and catalog on disk. Reopen
// them without recreating the Git worktree or rewriting any of its files.
func openRealCheckoutMutationFixture(t testing.TB, base string, configure func(*parser.Registry), beforeRegister func(*indexer.CheckoutLifecycle, string)) *realCheckoutMutationFixture {
	t.Helper()
	primary, worktree := filepath.Join(base, "repo"), filepath.Join(base, "wt")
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
	if configure != nil {
		configure(registry)
	}
	bm := search.NewNull()
	mi := indexer.NewMultiIndexer(store, registry, bm, cm, zap.NewNop())
	leases := graphview.NewLeaseManager()
	lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		MultiIndexer: mi, ConfigManager: cm, Graph: store,
		Logger: zap.NewNop(), ViewLeases: leases,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lifecycle.Close() })
	if beforeRegister != nil {
		beforeRegister(lifecycle, worktree)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Pin the fixture's workspace explicitly: repo-local claims alone cannot
	// grant a second tracked repository membership in this checkout's scope.
	registered, err := lifecycle.Register(ctx, config.RepoEntry{Path: primary, Name: "repo", Workspace: "checkout-mutations"}, indexer.TrackSourceCLI)
	require.NoError(t, err)
	require.NoError(t, registered.CatalogErr)
	overview, err := lifecycle.FamiliesOverview(ctx, registered.FamilyID)
	require.NoError(t, err)
	checkoutID := ""
	for _, family := range overview.Families {
		for _, checkout := range family.Checkouts {
			// Git emits slash-separated worktree roots on Windows, while
			// filepath.Join uses native separators. Compare path identities.
			if pathkey.EqualPaths(checkout.RootPath, worktree) {
				checkoutID = checkout.CheckoutID
			}
		}
	}
	require.NotEmpty(t, checkoutID, "linked worktree %q must be discovered through registration: %+v", worktree, overview.Families)
	require.True(t, lifecycle.ActivateCheckout(checkoutID, "mutation-test"))
	require.Eventually(t, func() bool {
		route, found, routeErr := store.Catalog().GetCheckoutRoute(ctx, checkoutID)
		return routeErr == nil && found && route.State == store_sqlite.RouteActive &&
			route.CommitGenerationID > 0 && route.DirtyGenerationID > 0
	}, 20*time.Second, 20*time.Millisecond, "automatic worktree did not publish its initial route")

	engine := query.NewEngine(store)
	engine.SetSearch(bm)
	srv := NewServer(engine, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer: mi, ConfigManager: cm,
	})
	srv.SetMaterializer(&graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases})
	srv.lifecycle = lifecycle
	return &realCheckoutMutationFixture{
		srv: srv, store: store,
		primary: primary, worktree: worktree, checkoutID: checkoutID,
	}
}

func (f *realCheckoutMutationFixture) edit(t testing.TB, cwd string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_file"
	req.Params.Arguments = args
	ctx := WithSessionCWD(WithSessionID(context.Background(), "real-checkout-mutation"), cwd)
	result, err := f.srv.wrapToolHandler(f.srv.handleEditFile)(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}
