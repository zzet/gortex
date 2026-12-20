//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestCoordinatorCommitReaderComposesAncestryAndReleases(t *testing.T) {
	f := newCoordinatorAncestryFixture(t)
	kept, old, deleted, tombstoned := f.node("Oldest", "oldest.go"), f.node("Old", "replace.go"), f.node("Deleted", "deleted.go"), f.node("Tombstoned", "tombstone.go")
	legacy := f.node("DirtyOnly", "legacy.go")
	f.c.store.AddBatch([]*graph.Node{legacy}, nil)
	root := f.generation(t, 0, "dedicated", []*graph.Node{kept, old, deleted, tombstoned}, nil, nil)
	replacement := f.node("Replacement", "replace.go")
	middle := f.generation(t, root, "dedicated", []*graph.Node{replacement}, []store_sqlite.FileMask{
		{RepoPrefix: f.request.RepoPrefix, FilePath: old.FilePath, Mode: store_sqlite.OwnershipReplace},
		{RepoPrefix: f.request.RepoPrefix, FilePath: deleted.FilePath, Mode: store_sqlite.OwnershipDelete},
	}, []string{tombstoned.ID})
	newest := f.node("Newest", "newest.go")
	top := f.generation(t, middle, "commit", []*graph.Node{newest}, []store_sqlite.FileMask{
		{RepoPrefix: f.request.RepoPrefix, FilePath: newest.FilePath, Mode: store_sqlite.OwnershipReplace},
	}, nil)
	if f.c.store.AtGeneration(top).GetNode(newest.ID) == nil {
		t.Fatal("newest generation payload missing before composition")
	}
	reader, release, err := f.c.commitLayerReader(context.Background(), top)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	for _, node := range []*graph.Node{kept, replacement, newest} {
		if reader.GetNode(node.ID) == nil {
			t.Errorf("missing ancestor payload %s", node.ID)
		}
	}
	for _, node := range []*graph.Node{old, deleted, tombstoned, legacy} {
		if reader.GetNode(node.ID) != nil {
			t.Errorf("masked or unrelated payload leaked: %s", node.ID)
		}
	}
	for _, id := range []int64{root, middle, top} {
		if !f.c.leases.InUse(id) {
			t.Errorf("generation %d not leased while reader is live", id)
		}
	}
	release()
	release() // The callback retains RepoView.Close's idempotence.
	for _, id := range []int64{root, middle, top} {
		if f.c.leases.InUse(id) {
			t.Errorf("generation %d lease leaked after release", id)
		}
	}
}

func TestCoordinatorCommitReaderPreservesLegacyBaseZero(t *testing.T) {
	f := newCoordinatorAncestryFixture(t)
	legacy, current := f.node("Legacy", "legacy.go"), f.node("Current", "current.go")
	f.c.store.AddBatch([]*graph.Node{legacy}, nil)
	top := f.generation(t, 0, "commit", []*graph.Node{current}, []store_sqlite.FileMask{
		{RepoPrefix: f.request.RepoPrefix, FilePath: current.FilePath, Mode: store_sqlite.OwnershipReplace},
	}, nil)
	if f.c.store.AtGeneration(top).GetNode(current.ID) == nil {
		t.Fatal("current generation payload missing before composition")
	}
	reader, release, err := f.c.commitLayerReader(context.Background(), top)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, node := range []*graph.Node{legacy, current} {
		if reader.GetNode(node.ID) == nil {
			t.Errorf("legacy composition lost %s", node.ID)
		}
	}
}

func TestCoordinatorCommitReaderRejectsUnavailableAncestry(t *testing.T) {
	f := newCoordinatorAncestryFixture(t)
	root := f.generation(t, 0, "dedicated", []*graph.Node{f.node("Root", "root.go")}, nil, nil)
	top := f.generation(t, root, "commit", nil, nil, nil)
	if err := f.c.catalog.SetViewGenerationState(context.Background(), root, store_sqlite.ViewGenerationRetiring); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{top, top + 1000} {
		reader, release, err := f.c.commitLayerReader(context.Background(), id)
		if release != nil {
			release()
		}
		if err == nil || reader != nil {
			t.Errorf("unavailable generation %d accepted: reader=%v err=%v", id, reader, err)
		}
	}
	for _, id := range []int64{root, top} {
		if f.c.leases.InUse(id) {
			t.Errorf("error path leaked generation %d lease", id)
		}
	}
}

func TestCoordinatorCommitReaderRejectsMismatchedDedicatedOwner(t *testing.T) {
	f := newCoordinatorAncestryFixture(t)
	ctx := context.Background()
	id, _, err := f.c.store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
		OwnerKind: checkoutLayerOwnerKind, GraphID: f.request.Identity.GraphID,
		CheckoutID: f.otherCheckoutID, GenerationKind: "dedicated", TreeOID: f.request.Identity.TreeOID,
	})
	if err != nil {
		t.Fatalf("malformed ownership fixture allocation: %v", err)
	}
	if err := f.c.store.PublishPayloadGeneration(ctx, id, 100); err != nil {
		t.Fatal(err)
	}
	reader, release, err := f.c.commitLayerReader(ctx, id)
	if release != nil {
		release()
	}
	if err == nil || reader != nil {
		t.Errorf("dedicated root owned by a different checkout accepted: reader=%v err=%v", reader, err)
	}
	if f.c.leases.InUse(id) {
		t.Errorf("malformed dedicated root leaked lease %d", id)
	}
}

func BenchmarkCoordinatorCommitLayerReader(b *testing.B) {
	for _, depth := range []int{1, 3} {
		b.Run(fmt.Sprintf("depth_%d", depth), func(b *testing.B) {
			f := newCoordinatorAncestryFixture(b)
			kept := f.node("Oldest", "oldest.go")
			top := f.generation(b, 0, "dedicated", []*graph.Node{kept}, nil, nil)
			for level := 1; level < depth; level++ {
				top = f.generation(b, top, "dedicated", nil, nil, nil)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				reader, release, err := f.c.commitLayerReader(context.Background(), top)
				if err != nil {
					b.Fatal(err)
				}
				found := reader.GetNode(kept.ID) != nil
				release()
				if !found {
					b.Fatal("oldest ancestor missing")
				}
			}
		})
	}
}

func TestCoordinatorCommitBuildUsesOldestAncestorClosure(t *testing.T) {
	f, c, ids, tree := coordinatorParsedAncestry(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	base, err := c.primaryBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base.generationID, base.treeOID = ids[len(ids)-1], tree
	callerID := builderRepoPrefix + "/ancestry_caller.go::AncestryCaller"
	if f.store.AtGeneration(base.generationID).GetNode(callerID) != nil {
		t.Fatal("top delta unexpectedly repeats caller; closure oracle is ineffective")
	}
	builderWriteFile(t, f.worktree, "ancestry_target.go", "package fixture\n\nfunc AncestryReplacement() {}\n")
	builderGit(t, f.worktree, "add", "-A")
	builderGit(t, f.worktree, "commit", "-m", "remove oldest callee")
	targetTree := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")
	id, _, err := c.resolveCommitLayer(ctx, base, targetTree)
	if err != nil || id <= 0 {
		t.Fatalf("real commit build: id=%d err=%v", id, err)
	}
	if f.store.AtGeneration(id).GetNode(callerID) == nil {
		t.Error("actual commit payload omitted the incoming caller held only in the oldest ancestor")
	}
	if f.store.AtGeneration(id).GetNode(builderRepoPrefix+"/ancestry_target.go::AncestryReplacement") == nil {
		t.Error("actual commit payload did not parse the changed target")
	}
	for _, ancestor := range ids {
		if f.leases.InUse(ancestor) {
			t.Errorf("commit build leaked lower lease %d", ancestor)
		}
	}
}

func TestCoordinatorDirtyRetriesRetainAndReleaseWholeAncestry(t *testing.T) {
	// The barrier tears the build with a file it never read; the full
	// re-sample is the fence that retries on it.
	t.Setenv(prepublishFullResampleEnv, "1")
	f, c, ids, tree := coordinatorParsedAncestry(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	base, err := c.primaryBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base.generationID, base.treeOID = ids[len(ids)-1], tree
	commit, _, err := c.resolveCommitLayer(ctx, base, tree)
	if err != nil {
		t.Fatal(err)
	}
	ids = append(ids, commit)
	route, err := c.ensureRoute(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	builds := 0
	c.dirtyBarrier = func() {
		builds++
		for _, id := range ids {
			if !f.leases.InUse(id) {
				t.Errorf("attempt %d did not retain ancestor %d", builds, id)
			}
		}
		// The existing producer barrier is before its final snapshot check.
		// Change the real untracked input on every attempt, forcing both retries.
		body := fmt.Sprintf("package fixture\n\nfunc DirtyAttempt%d() {}\n", builds)
		if err := os.WriteFile(filepath.Join(f.worktree, "ancestry_dirty.go"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var cycle CheckoutCycle
	if err := c.reconcileDirtySlot(ctx, commit, tree, &route, &cycle); err != nil {
		t.Fatal(err)
	}
	if builds != 2 || cycle.DirtyGenerationID != 0 {
		t.Errorf("retry result: attempts=%d cycle=%+v", builds, cycle)
	}
	for _, id := range ids {
		if f.leases.InUse(id) {
			t.Errorf("dirty retries leaked ancestor %d", id)
		}
	}
}
