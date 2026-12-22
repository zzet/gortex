package indexer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// installStartupPublisherRuntime mounts the publisher runtime the way
// NewSharedServer does: over the lifecycle's own lease manager, before any
// owner is registered.
func installStartupPublisherRuntime(t *testing.T, f *lifecycleFixture) *DedicatedBaseRuntime {
	t.Helper()
	runtime, err := NewDedicatedBaseRuntime(f.store, f.lc.ViewLeases())
	require.NoError(t, err)
	require.NoError(t, f.lc.SetDedicatedBaseCleanupRuntime(runtime))
	return runtime
}

func startupPublisher(t *testing.T, f *lifecycleFixture) *InitialBasePublisher {
	t.Helper()
	publisher, err := NewInitialBasePublisher(f.lc)
	require.NoError(t, err)
	t.Cleanup(publisher.Close)
	return publisher
}

// allocateDependentCheckout writes one DEPENDENT checkout row into a family:
// a non-owner identity in the automatic mode, which is exactly what
// dedicatedBaseConsumers counts and what applyCoordinators would give a
// coordinator to.
//
// It writes the row directly rather than adding a worktree and sweeping,
// because a sweep also STARTS that checkout's coordinator, and a running
// coordinator asks for the committed base on its own schedule
// (CheckoutCoordinator.demandCommittedBase). A test about the CENSUS would
// then be racing a second, asynchronous demand for the same publication. The
// coordinator's own ask has its own test — see
// TestADependentCoordinatorAsksTheDaemonForTheCommittedBase, which drives the
// whole production chain and asserts on its outcome rather than on a count.
func allocateDependentCheckout(t *testing.T, f *lifecycleFixture, familyID, adminName string) string {
	t.Helper()
	owner, err := f.catalog.ListCheckouts(context.Background(), familyID)
	require.NoError(t, err)
	require.NotEmpty(t, owner, "the family holds no checkout to take a head from")
	checkout := store_sqlite.Checkout{
		CheckoutID:     "checkout-" + adminName,
		Incarnation:    "incarnation-" + adminName,
		FamilyID:       familyID,
		RootPath:       filepath.Join(f.dir, adminName),
		GitDir:         filepath.Join(owner[0].RootPath, ".git", "worktrees", adminName),
		AdminName:      adminName,
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeAutomatic,
		EffectiveMode:  store_sqlite.CheckoutModeAutomatic,
		HeadRef:        "refs/heads/" + adminName,
		HeadCommit:     owner[0].HeadCommit,
		HeadTree:       owner[0].HeadTree,
		LastAccessible: time.Now().Unix(),
		LastSeen:       time.Now().Unix(),
	}
	require.NoError(t, f.catalog.AllocateCheckout(context.Background(), checkout))
	return checkout.CheckoutID
}

// dedicatedGenerations lists every committed generation one graph holds.
func dedicatedGenerations(t *testing.T, f *lifecycleFixture, graphID string) []store_sqlite.ViewGeneration {
	t.Helper()
	rows, err := f.catalog.ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{})
	require.NoError(t, err)
	out := make([]store_sqlite.ViewGeneration, 0, len(rows))
	for _, row := range rows {
		if row.GraphID == graphID && row.GenerationKind == "dedicated" {
			out = append(out, row)
		}
	}
	return out
}
