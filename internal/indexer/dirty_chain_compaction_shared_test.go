package indexer

import (
	"context"
	"fmt"
	"testing"

	"github.com/zzet/gortex/internal/graphview"
)

// chainEditIsland writes the k-th distinct body of island.go over a working
// tree that also carries two steady edits (helper.go, caller.go): every call is
// a new working-tree state whose delta over the previous one is that one file,
// while the dirty set stays larger than the delta.
func chainEditIsland(t *testing.T, f *coordinatorFixture, k int) {
	t.Helper()
	builderWriteFile(t, f.worktree, "helper.go", chainHelperEdit)
	builderWriteFile(t, f.worktree, "caller.go", chainCallerEdit)
	builderWriteFile(t, f.worktree, "island.go",
		fmt.Sprintf("package fixture\n\nfunc Island() {\n\t// working-tree edit %d\n}\n", k))
}

// reopenStore closes the fixture's store and opens the same file again with a
// fresh lease manager: what a daemon restart leaves a coordinator to find.
func (f *coordinatorFixture) reopenStore(t *testing.T) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatalf("close the store for a restart: %v", err)
	}
	store := builderOpenStoreAt(t, f.storePath)
	t.Cleanup(func() { _ = store.Close() })
	f.store, f.catalog, f.leases = store, store.Catalog(), graphview.NewLeaseManager()
	f.registerRosterOwner(t)
}

// requireFullManifest asserts a generation carries a complete, full input
// manifest — what a compaction and a direct build write.
func requireFullManifest(t *testing.T, f *coordinatorFixture, generationID int64) {
	t.Helper()
	meta, _, found, err := f.store.AtGeneration(generationID).InputManifest(context.Background())
	if err != nil || !found || !meta.IsFull {
		t.Fatalf("generation %d manifest: found=%v full=%v err=%v", generationID, found, meta.IsFull, err)
	}
}
