package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// secondWorktreeCoordinator adds a second linked worktree of the fixture's
// family, detached at commit, registers it as an automatic checkout and
// returns a stopped coordinator for it.
func (f *coordinatorFixture) secondWorktreeCoordinator(t *testing.T, commit string) (*CheckoutCoordinator, string) {
	t.Helper()
	const admin = "second"
	root := filepath.Join(filepath.Dir(f.worktree), admin)
	builderGit(t, f.primary, "worktree", "add", "--detach", root, commit)
	checkout := store_sqlite.Checkout{
		CheckoutID:    "checkout-second",
		Incarnation:   "incarnation-second",
		FamilyID:      f.familyID,
		RootPath:      root,
		GitDir:        filepath.Join(f.primary, ".git", "worktrees", admin),
		AdminName:     admin,
		State:         store_sqlite.CheckoutStateReady,
		DesiredMode:   store_sqlite.CheckoutModeAutomatic,
		EffectiveMode: store_sqlite.CheckoutModeAutomatic,
		HeadTree:      builderGit(t, root, "rev-parse", "HEAD^{tree}"),
	}
	if err := f.catalog.AllocateCheckout(context.Background(), checkout); err != nil {
		t.Fatalf("allocate the second checkout: %v", err)
	}
	coordinator, err := NewCheckoutCoordinator(CheckoutCoordinatorConfig{
		CheckoutID: checkout.CheckoutID, CheckoutRoot: root, FamilyID: f.familyID,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		Store: f.store, Builder: builderNewBuilder(f.store), Leases: f.leases,
		Config: config.Default().Index, ConfigSections: dedicatedBaseConfigSections(config.Default()),
		Logger: zap.NewNop(), PollInterval: -1,
	})
	if err != nil {
		t.Fatalf("NewCheckoutCoordinator: %v", err)
	}
	if err := coordinator.Close(); err != nil {
		t.Fatalf("stop the coordinator loop: %v", err)
	}
	return coordinator, checkout.CheckoutID
}
