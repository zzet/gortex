package indexer

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/semantic"
)

// checkoutEnrichSpy records the roots it was asked to enrich. Two checkouts of
// one family share a repo prefix, so the root is the only thing that tells one
// pass from the other.
type checkoutEnrichSpy struct {
	mu    sync.Mutex
	roots []string
	// partial makes every pass report itself cut short, which is the other way
	// a generation loses its claim to a whole lsp capability.
	partial bool
	// unresponsive makes every pass report a language server that answered
	// nothing, with this as its degraded reason.
	unresponsive string
}

func (s *checkoutEnrichSpy) Name() string        { return "checkout-spy" }
func (s *checkoutEnrichSpy) Languages() []string { return []string{"go"} }
func (s *checkoutEnrichSpy) Available() bool     { return true }
func (s *checkoutEnrichSpy) Close() error        { return nil }

func (s *checkoutEnrichSpy) Enrich(_ graph.Store, repoRoot string) (*semantic.EnrichResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roots = append(s.roots, repoRoot)
	result := &semantic.EnrichResult{
		Provider: "checkout-spy", Language: "go", Partial: s.partial, CoveragePercent: 88,
	}
	if s.unresponsive != "" {
		result.Degraded, result.Unresponsive, result.DegradedReason = true, true, s.unresponsive
	}
	return result, nil
}

func (s *checkoutEnrichSpy) EnrichFile(graph.Store, string, string) (*semantic.EnrichResult, error) {
	return nil, nil
}

func (s *checkoutEnrichSpy) enriched() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.roots...)
}

// enrichmentManager builds the manager a checkout build enriches through, with
// the workspace cap the test wants.
func enrichmentManager(t *testing.T, cap int, spy *checkoutEnrichSpy) *semantic.Manager {
	t.Helper()
	mgr := semantic.NewManager(semantic.Config{
		Enabled:                  true,
		CheckoutLSPMaxWorkspaces: cap,
		Providers: []semantic.ProviderConfig{
			{Name: "checkout-spy", Languages: []string{"go"}, Priority: 1, Enabled: true},
		},
	}, zap.NewNop())
	mgr.RegisterProvider(spy)
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

// enrichingCoordinator is the fixture's coordinator with the enrichment
// manager wired into its builder — the production wiring, which the checkout
// lifecycle does from the daemon's one manager.
func (f *coordinatorFixture) enrichingCoordinator(
	t *testing.T, mgr *semantic.Manager,
) *CheckoutCoordinator {
	t.Helper()
	builder := builderNewBuilder(f.store)
	builder.Semantic = mgr
	return f.inertCoordinator(t, CheckoutCoordinatorConfig{Builder: builder})
}

// secondWorktree adds a second real automatic checkout to the family and
// returns a coordinator over it. Two checkouts of one family is the case the
// whole scoping exists for: they share the repo prefix and the base corpus,
// and nothing else.
func (f *coordinatorFixture) secondWorktree(
	t *testing.T, adminName string, mgr *semantic.Manager,
) (*CheckoutCoordinator, string) {
	t.Helper()
	root := filepath.Join(filepath.Dir(f.worktree), adminName)
	builderGit(t, f.primary, "worktree", "add", "-b", adminName, root)

	now := time.Now().Unix()
	checkout := store_sqlite.Checkout{
		CheckoutID:     "checkout-" + adminName,
		Incarnation:    "incarnation-" + adminName,
		FamilyID:       f.familyID,
		RootPath:       root,
		GitDir:         filepath.Join(f.primary, ".git", "worktrees", adminName),
		AdminName:      adminName,
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeAutomatic,
		EffectiveMode:  store_sqlite.CheckoutModeAutomatic,
		HeadRef:        "refs/heads/" + adminName,
		HeadTree:       f.treeA,
		LastAccessible: now,
		LastSeen:       now,
	}
	if err := f.catalog.AllocateCheckout(context.Background(), checkout); err != nil {
		t.Fatalf("allocate %s: %v", adminName, err)
	}

	builder := builderNewBuilder(f.store)
	builder.Semantic = mgr
	coordinator, err := NewCheckoutCoordinator(CheckoutCoordinatorConfig{
		CheckoutID:   checkout.CheckoutID,
		CheckoutRoot: root,
		FamilyID:     f.familyID,
		RepoPrefix:   builderRepoPrefix,
		WorkspaceID:  builderRepoPrefix,
		ProjectID:    builderRepoPrefix,
		Store:        f.store,
		Builder:      builder,
		Leases:       f.leases,
		Logger:       zap.NewNop(),
		PollInterval: -1,
	})
	if err != nil {
		t.Fatalf("NewCheckoutCoordinator for %s: %v", adminName, err)
	}
	t.Cleanup(func() { _ = coordinator.Close() })
	if err := coordinator.Close(); err != nil {
		t.Fatalf("stop the %s coordinator loop: %v", adminName, err)
	}
	return coordinator, root
}
