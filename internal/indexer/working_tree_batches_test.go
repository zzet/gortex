package indexer

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// TestLargeWorkingTreeIsImportedFileByFileAndReachesTheWorkingTree pins the
// import of a large dirty set: each cycle publishes one file as a chained
// generation (routed, but rescheduled so no refresh ticket completes on it and
// with a partial identity no freshness check accepts), the next cycle imports
// the next file over it — folding the chain by copy whenever it reaches the
// compaction depth — and the last one describes the working tree exactly: its
// chain composes to a clean index of the edited tree. Live, a 389-file working
// tree built direct never completed: every yield and every write to it
// restarted a minutes-long build from zero.
func TestLargeWorkingTreeIsImportedFileByFileAndReachesTheWorkingTree(t *testing.T) {
	tree := retentionTree()
	f := newCoordinatorFixtureWithTree(t, tree)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	if out := coordinatorReconcile(t, c); out.DirtyGenerationID == 0 {
		t.Fatalf("initial reconcile: %+v", out)
	}
	for i := 0; i < retentionUnits; i++ {
		for _, layout := range []accumulatedDirtyLayout{accumulatedDirtyIndependent, accumulatedDirtySamePackage} {
			accumulatedDirtyWriteUnit(t, f.worktree, layout, i, true, false)
		}
	}
	// Manifests import first. Leave one pending across the first fold.
	const manifests = maxDirtyChainDepth + 1
	builderWriteFile(t, f.worktree, "go.mod", tree["go.mod"]+"\nrequire example.org/lib v1.0.0\n")
	for i := 0; i < manifests-1; i++ {
		builderWriteFile(t, f.worktree, fmt.Sprintf("tsconfig.%d.json", i), "{}\n")
	}
	const dirty = 2*retentionUnits + manifests
	var last CheckoutCycle
	folds := 0
	foldedWithPendingManifest := false
	for cycle := 0; cycle < 2*dirty; cycle++ {
		out := coordinatorReconcile(t, c)
		if !out.DirtyBuilt {
			t.Fatalf("cycle %d built nothing: %+v", cycle, out)
		}
		if want := dirty - cycle - 1; out.DirtyBatchRemaining != want {
			t.Fatalf("cycle %d left %d paths, want %d: one file per cycle", cycle, out.DirtyBatchRemaining, want)
		}
		if out.DirtyBatchRemaining > 0 != out.Rescheduled {
			t.Fatalf("cycle %d: remaining %d but rescheduled %v", cycle, out.DirtyBatchRemaining, out.Rescheduled)
		}
		if out.ImportFolded {
			folds++
			if dirty-out.DirtyBatchRemaining < manifests {
				foldedWithPendingManifest = true
			}
		}
		if out.DirtyBatchRemaining > 0 {
			row, _, err := f.catalog.GetViewGeneration(context.Background(), out.DirtyGenerationID)
			if err != nil {
				t.Fatal(err)
			}
			sample, err := c.sampler.Sample(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if row.LowerViewFingerprint == sample.Fingerprint {
				t.Fatalf("cycle %d: an import link claims the working tree's fingerprint", cycle)
			}
		}
		last = out
		if out.DirtyBatchRemaining == 0 {
			break
		}
	}
	if last.DirtyBatchRemaining != 0 {
		t.Fatalf("the import did not reach the working tree: %+v", last)
	}
	if !foldedWithPendingManifest {
		t.Fatal("the import never folded with a dependency manifest pending")
	}
	if folds < 2 {
		t.Fatalf("the import folded its chain %d times, want a fold over a folded chain too", folds)
	}
	members := c.dirtyChainMembers(context.Background(), last.DirtyGenerationID)
	slices.Reverse(members)
	if result := assertCleanIndexParityChain(t, f.store, members, f.worktree, "imported", true); !result.ok() {
		t.Fatalf("the imported chain does not compose to the working tree: %v", result.Diffs)
	}
	// Settled: the next cycle builds nothing.
	if out := coordinatorReconcile(t, c); out.DirtyBuilt || out.DirtyGenerationID != last.DirtyGenerationID {
		t.Fatalf("after the last link the checkout is not settled: %+v", out)
	}
}

func TestImportWithMultipleDependencyManifests(t *testing.T) {
	old := importInteractivePaths
	importInteractivePaths = 2
	t.Cleanup(func() { importInteractivePaths = old })
	tree := map[string]string{
		"go.mod":        "module example.org/fixture\n\ngo 1.22\n",
		"tsconfig.json": "{}\n",
		"main.go":       "package fixture\n\nfunc Value() int { return 1 }\n",
	}
	for _, revert := range []bool{false, true} {
		name := "stable"
		if revert {
			name = "pending manifest reverted"
		}
		t.Run(name, func(t *testing.T) {
			f := newCoordinatorFixtureWithTree(t, tree)
			c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
			coordinatorReconcile(t, c)
			builderWriteFile(t, f.worktree, "go.mod", tree["go.mod"]+"\nrequire example.org/lib v1.0.0\n")
			builderWriteFile(t, f.worktree, "tsconfig.json", "{\"compilerOptions\":{}}\n")
			builderWriteFile(t, f.worktree, "main.go", "package fixture\n\nfunc Value() int { return 2 }\n")
			first := coordinatorReconcile(t, c)
			if first.DirtyBatchRemaining != 2 {
				t.Fatalf("first batch left %d paths, want 2", first.DirtyBatchRemaining)
			}
			if revert {
				builderWriteFile(t, f.worktree, "tsconfig.json", tree["tsconfig.json"])
			}
			second := coordinatorReconcile(t, c)
			if revert {
				if second.DirtyParentGenerationID != 0 || second.DirtyChainReason != dirtyChainFallbackDependencyManifestChanged {
					t.Fatalf("pending dependency reverted: parent %d, reason %q", second.DirtyParentGenerationID, second.DirtyChainReason)
				}
			} else if second.DirtyParentGenerationID != first.DirtyGenerationID {
				t.Fatalf("stable dependency inputs: parent %d, want %d (fallback %q)", second.DirtyParentGenerationID, first.DirtyGenerationID, second.DirtyChainReason)
			}
			if second.DirtyBatchRemaining != 1 {
				t.Fatalf("second batch left %d paths, want 1", second.DirtyBatchRemaining)
			}
			last := coordinatorReconcile(t, c)
			if last.DirtyBatchRemaining != 0 || last.DirtyParentGenerationID != second.DirtyGenerationID {
				t.Fatalf("last batch left %d paths, parent %d, want 0 and %d", last.DirtyBatchRemaining, last.DirtyParentGenerationID, second.DirtyGenerationID)
			}
			members := c.dirtyChainMembers(t.Context(), last.DirtyGenerationID)
			slices.Reverse(members)
			if result := assertCleanIndexParityChain(t, f.store, members, f.worktree, "imported-manifests", true); !result.ok() {
				t.Fatalf("imported chain differs from a clean index: %v", result.Diffs)
			}
		})
	}
}

func TestSmallDirectBuildFinishesAfterPartialParentRefusal(t *testing.T) {
	tree := map[string]string{
		"first.go":  "package fixture\nfunc First() int { return 1 }\n",
		"second.go": "package fixture\nfunc Second() int { return 2 }\n",
	}
	f := newCoordinatorFixtureWithTree(t, tree)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	base := coordinatorReconcile(t, c)
	builderWriteFile(t, f.worktree, "first.go", "package fixture\nfunc UpdatedFirst() {}\n")
	builderWriteFile(t, f.worktree, "second.go", "package fixture\nfunc UpdatedSecond() {}\n")
	sample, err := c.sampler.Sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	selection := dirtyParentSelection{continueImport: true, Reason: dirtyChainFallbackSymlinkOrSubmoduleChanged}
	var out CheckoutCycle
	id, _, err := c.buildDirtyLayerForSlot(t.Context(), f.graphID, base.CommitGenerationID, selection, sample, &out)
	if err != nil {
		t.Fatal(err)
	}
	if id == 0 || out.DirtyBatchRemaining != 0 {
		t.Fatalf("direct fallback built generation %d with %d paths remaining", id, out.DirtyBatchRemaining)
	}
	if result := assertCleanIndexParityChain(t, f.store, []int64{id}, f.worktree, "direct-fallback", true); !result.ok() {
		t.Fatalf("direct fallback differs from a clean index: %v", result.Diffs)
	}
}

func TestImportSkipsStagedManifestWithCommittedWorkingBytes(t *testing.T) {
	old := importInteractivePaths
	importInteractivePaths = 1
	t.Cleanup(func() { importInteractivePaths = old })
	tree := map[string]string{
		"go.mod":  "module example.org/fixture\n\ngo 1.22\n",
		"main.go": "package fixture\n\nfunc Value() int { return 1 }\n",
	}
	f := newCoordinatorFixtureWithTree(t, tree)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	builderWriteFile(t, f.worktree, "go.mod", tree["go.mod"]+"\nrequire example.org/staged v1.0.0\n")
	builderGit(t, f.worktree, "add", "go.mod")
	builderWriteFile(t, f.worktree, "go.mod", tree["go.mod"])
	builderWriteFile(t, f.worktree, "main.go", "package fixture\n\nfunc Value() int { return 2 }\n")
	builderWriteFile(t, f.worktree, "tsconfig.json", "{}\n")
	first := coordinatorReconcile(t, c)
	if first.DirtyBatchRemaining != 1 {
		t.Fatalf("first batch left %d paths, want one effective change", first.DirtyBatchRemaining)
	}
	last := coordinatorReconcile(t, c)
	if last.DirtyBatchRemaining != 0 || last.DirtyParentGenerationID != first.DirtyGenerationID {
		t.Fatalf("last batch left %d paths, parent %d, want 0 and %d", last.DirtyBatchRemaining, last.DirtyParentGenerationID, first.DirtyGenerationID)
	}
	members := c.dirtyChainMembers(t.Context(), last.DirtyGenerationID)
	slices.Reverse(members)
	if result := assertCleanIndexParityChain(t, f.store, members, f.worktree, "staged-manifest", true); !result.ok() {
		t.Fatalf("imported chain differs from a clean index: %v", result.Diffs)
	}
}

// TestABatchedBuildWatchesOnlyItsOwnPaths pins the narrowed movement abort: a
// write elsewhere in the dirty set does not abandon the import link in flight,
// a write to one of its paths does.
func TestABatchedBuildWatchesOnlyItsOwnPaths(t *testing.T) {
	root := t.TempDir()
	c := &CheckoutCoordinator{root: root}
	fired := false
	y := &backgroundLaneYield{cancel: func() { fired = true }, withdraw: func() {}, stop: make(chan struct{})}
	c.motion.abort = &treeMoveAbort{
		y:     y,
		dirty: map[string]struct{}{"a/one.go": {}, "b/two.go": {}, "docs/ledger.md": {}},
		dirs:  map[string]struct{}{"a": {}, "b": {}, "docs": {}},
	}
	c.narrowTreeMoveAbort([]string{"a/one.go"})
	c.noteFilesystemChange([]string{root + "/docs/ledger.md"})
	if fired {
		t.Fatal("a write outside the batch abandoned it")
	}
	c.noteFilesystemChange([]string{root + "/a/one.go"})
	if !fired {
		t.Fatal("a write to a path the batch builds did not abandon it")
	}
}

// TestAWorkingTreeBatchIsNotTruncatedAtTheOneEditCap pins the closure cap of a
// many-change working-tree build: sized by its change set (as a committed
// base is), so a batch of a large working tree does not truncate at the
// one-edit default — a truncated generation is refused as a chain parent, and
// the next batch would fall back to the direct build of the whole dirty set.
// A one-file edit keeps the default; an operator's cap always wins.
func TestAWorkingTreeBatchIsNotTruncatedAtTheOneEditCap(t *testing.T) {
	b := &SparseGenerationBuilder{}
	changes := func(n int) []LayerPathChange {
		out := make([]LayerPathChange, n)
		for i := range out {
			out[i] = LayerPathChange{Path: "f.go", Kind: LayerPathModified}
		}
		return out
	}
	dirty := GenerationIdentity{GenerationKind: DirtyLayerGenerationKind}
	if got, source := b.builderClosureCap(BuildRequest{Identity: dirty, Changes: changes(1)}); got != defaultAffectedByMax || source != ClosureCapFromDefault {
		t.Fatalf("one-file edit cap = %d (%s), want the default %d", got, source, defaultAffectedByMax)
	}
	if got, source := b.builderClosureCap(BuildRequest{Identity: dirty, Changes: changes(99)}); got != 99*builderCommittedBaseClosurePerChange || source != ClosureCapFromChangeSized {
		t.Fatalf("99-change batch cap = %d (%s), want %d change-sized", got, source, 99*builderCommittedBaseClosurePerChange)
	}
	b.Config.AffectedByReresolveMax = 50
	if got, source := b.builderClosureCap(BuildRequest{Identity: dirty, Changes: changes(99)}); got != 50 || source != ClosureCapFromOperator {
		t.Fatalf("operator cap = %d (%s), want 50", got, source)
	}
}
