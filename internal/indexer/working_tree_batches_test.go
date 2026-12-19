//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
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

func TestImportKeepsAliasEvidenceAfterAnExcludedJSDeletion(t *testing.T) {
	old := importInteractivePaths
	importInteractivePaths = 1
	t.Cleanup(func() { importInteractivePaths = old })
	const excluded = "node_modules/fixture.js"
	tree := map[string]string{
		"tsconfig.json": `{"compilerOptions":{"paths":{"~/*":["src/*"]}}}`,
		excluded:        "export const unused = 1\n",
		"x.go":          "package fixture\nfunc X() int { return 1 }\n",
		"y.go":          "package fixture\nfunc Y() int { return 2 }\n",
	}
	f := newCoordinatorFixtureWithTree(t, tree)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	if found, err := f.store.MayHaveTSAliasCallers(t.Context(), builderRepoPrefix); err != nil || found {
		t.Fatalf("expected no indexed JS callers: found %v, err %v", found, err)
	}
	if err := os.Remove(filepath.Join(f.worktree, excluded)); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "x.go", "package fixture\nfunc UpdatedX() {}\n")
	builderWriteFile(t, f.worktree, "y.go", "package fixture\nfunc UpdatedY() {}\n")
	var last CheckoutCycle
	var walks int64
	for remaining := 2; remaining >= 0; remaining-- {
		last = coordinatorReconcile(t, c)
		if !last.DirtyBuilt || last.DirtyBatchRemaining != remaining {
			t.Fatalf("expected one batch with %d paths left, got %+v", remaining, last)
		}
		if remaining == 2 {
			walks = resolutionDiscoveryWalkCount(f.worktree)
		}
	}
	if got := resolutionDiscoveryWalkCount(f.worktree); got != walks {
		t.Fatalf("stable aliases triggered %d additional discovery walks", got-walks)
	}
	chain := c.dirtyChainMembers(t.Context(), last.DirtyGenerationID)
	slices.Reverse(chain)
	if result := assertCleanIndexParityChain(t, f.store, chain, f.worktree, "excluded-js", true); !result.ok() {
		t.Fatalf("import differs from clean index: %v", result.Diffs)
	}
}

func TestImportRestartsWhenAPendingInheritedAliasConfigReverts(t *testing.T) {
	old := importInteractivePaths
	importInteractivePaths = 1
	t.Cleanup(func() { importInteractivePaths = old })
	const configPath = "zconfig/base.json"
	tree := map[string]string{
		"tsconfig.json":     `{"extends":"./zconfig/base.json"}`,
		configPath:          `{"compilerOptions":{"paths":{"~/*":["../old/*"]}}}`,
		"old/auth.ts":       "export function useRedirect() { return 1 }\n",
		"new/auth.ts":       "export function useRedirect() { return 2 }\n",
		"consumer/index.ts": "export function run() { return 0 }\n",
	}
	f := newCoordinatorFixtureWithTree(t, tree)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	builderWriteFile(t, f.worktree, "consumer/index.ts", "import { useRedirect } from '~/auth'\nexport function run() { return useRedirect() }\n")
	builderWriteFile(t, f.worktree, configPath, `{"compilerOptions":{"paths":{"~/*":["../new/*"]}}}`)
	builderWriteFile(t, f.worktree, "zz.ts", "export const extra = 1\n")

	checkTarget := func(id int64, want string) []int64 {
		t.Helper()
		chain := c.dirtyChainMembers(t.Context(), id)
		slices.Reverse(chain)
		reader := dirtyChainComposed(t, f.store, chain)
		var targets []string
		for _, edge := range reader.GetOutEdges(builderRepoPrefix + "/consumer/index.ts::run") {
			if edge.Kind == graph.EdgeCalls {
				targets = append(targets, edge.To)
			}
		}
		if !slices.Equal(targets, []string{builderRepoPrefix + "/" + want}) {
			t.Fatalf("call targets %v, want %s", targets, want)
		}
		return chain
	}
	first := coordinatorReconcile(t, c)
	if first.DirtyBatchRemaining != 2 {
		t.Fatalf("first batch left %d paths, want 2", first.DirtyBatchRemaining)
	}
	checkTarget(first.DirtyGenerationID, "new/auth.ts::useRedirect")

	builderWriteFile(t, f.worktree, configPath, tree[configPath])
	restart := coordinatorReconcile(t, c)
	if restart.DirtyParentGenerationID != 0 || restart.DirtyChainReason != dirtyChainFallbackDependencyManifestChanged || restart.DirtyBatchRemaining != 1 {
		t.Fatalf("reverted alias input did not restart the import: %+v", restart)
	}
	last := coordinatorReconcile(t, c)
	if last.DirtyBatchRemaining != 0 {
		t.Fatalf("last batch left %d paths", last.DirtyBatchRemaining)
	}
	chain := checkTarget(last.DirtyGenerationID, "old/auth.ts::useRedirect")
	if result := assertCleanIndexParityChain(t, f.store, chain, f.worktree, "inherited-alias", true); !result.ok() {
		t.Fatalf("import differs from the clean index: %v", result.Diffs)
	}
}

func TestLargeImportRefusesARepeatedBatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reason  string
		batches int
	}{
		{"pending symlink", dirtyChainFallbackSymlinkOrSubmoduleChanged, 1},
		{"truncated first batch", dirtyChainFallbackClosureTruncatedParent, 1},
		{"truncated second batch", dirtyChainFallbackClosureTruncatedParent, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := map[string]string{
				"go.mod":       "module example.org/fixture\n\ngo 1.22\n",
				"package.json": "{}\n",
			}
			batchSize := 1
			total := importInteractivePaths + 1
			if tc.reason == dirtyChainFallbackSymlinkOrSubmoduleChanged {
				if tc.batches == 1 {
					tree["package-lock.json"] = "{}\n"
				}
			} else {
				batchSize = 2
				total = 34 // > importInteractivePaths (32), divisible by batchSize (2)
				oldBatch := importBatchFiles
				importBatchFiles = batchSize
				t.Cleanup(func() { importBatchFiles = oldBatch })
				tree["helper1.go"] = "package fixture\n\nfunc Helper1() int { return 1 }\n"
				tree["helper2.go"] = "package fixture\n\nfunc Helper2() int { return 2 }\n"
				tree["helper3.go"] = "package fixture\n\nfunc Helper3() int { return 3 }\n"
			}
			f := newCoordinatorFixtureWithTree(t, tree)
			cfg := CheckoutCoordinatorConfig{}
			if tc.reason == dirtyChainFallbackClosureTruncatedParent {
				cfg.Builder = builderNewBuilder(f.store)
				cfg.Builder.Config.AffectedByReresolveMax = 1
				cfg.snapshotConfig = func(_ config.IndexConfig, repo, workspace, project string) (config.IndexConfig, string, error) {
					return snapshotDedicatedBaseConfig(cfg.Builder.Config, repo, workspace, project)
				}
			}
			c := chainCoordinatorOn(t, f, cfg)
			coordinatorReconcile(t, c)
			builderWriteFile(t, f.worktree, "go.mod", tree["go.mod"]+"\nrequire example.org/lib v1.0.0\n")
			link := filepath.Join(f.worktree, "tsconfig.json")
			if tc.reason == dirtyChainFallbackSymlinkOrSubmoduleChanged {
				if err := os.Symlink("package.json", link); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < importInteractivePaths-1; i++ {
					builderWriteFile(t, f.worktree, fmt.Sprintf("value%d.go", i), fmt.Sprintf("package fixture\nfunc Value%d() int { return 1 }\n", i))
				}
			} else {
				builderWriteFile(t, f.worktree, "a_caller.go", "package fixture\n\nfunc ACaller() int { return Helper1() + Helper2() + Helper3() }\n")
				valueFiles := total - 2 // go.mod + a_caller.go
				if tc.batches == 2 {
					builderWriteFile(t, f.worktree, "package.json", "{\"name\":\"fixture\"}\n")
					builderWriteFile(t, f.worktree, "tsconfig.json", "{}\n")
					valueFiles = total - 4 // go.mod + package.json + tsconfig.json + a_caller.go
				}
				for i := 0; i < valueFiles; i++ {
					builderWriteFile(t, f.worktree, fmt.Sprintf("value%d.go", i), fmt.Sprintf("package fixture\nfunc Value%d() int { return 1 }\n", i))
				}
			}

			for i := 0; i < tc.batches; i++ {
				out := coordinatorReconcile(t, c)
				wantRemaining := total - (i+1)*batchSize
				if !out.DirtyBuilt || out.DirtyBatchRemaining != wantRemaining {
					t.Fatalf("batch %d left %d paths, want %d", i+1, out.DirtyBatchRemaining, wantRemaining)
				}
			}
			route := f.route()
			for range 2 {
				out := c.reconcile(t.Context())
				if out.Err == nil || retryableCheckoutRefreshError(out.Err) || !strings.Contains(out.Err.Error(), tc.reason) {
					t.Fatalf("expected a non-retryable %s refusal, got %v", tc.reason, out.Err)
				}
				if out.Rescheduled || out.DirtyBuilt || f.route().RouteEpoch != route.RouteEpoch {
					t.Fatalf("the unchanged checkout scheduled or published another batch: %+v", out)
				}
			}

			if tc.batches > 1 {
				builderWriteFile(t, f.worktree, "value0.go", "package fixture\nfunc Value0() int { return 3 }\n")
				retry := coordinatorReconcile(t, c)
				wantRetryRemaining := total - batchSize
				if !retry.DirtyBuilt || retry.DirtyBatchRemaining != wantRetryRemaining {
					t.Fatalf("changed source did not allow a new import: %+v (want remaining %d)", retry, wantRetryRemaining)
				}
			}

			if tc.reason == dirtyChainFallbackSymlinkOrSubmoduleChanged {
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
				builderWriteFile(t, f.worktree, "tsconfig.json", "{}\n")
			} else {
				c = chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
			}
			var last CheckoutCycle
			for remaining := total - batchSize; remaining >= 0; remaining -= batchSize {
				last = coordinatorReconcile(t, c)
				if !last.DirtyBuilt || last.DirtyBatchRemaining != remaining {
					t.Fatalf("repaired checkout: built %v with %d paths pending, want %d", last.DirtyBuilt, last.DirtyBatchRemaining, remaining)
				}
			}
			members := c.dirtyChainMembers(t.Context(), last.DirtyGenerationID)
			slices.Reverse(members)
			if result := assertCleanIndexParityChain(t, f.store, members, f.worktree, "repaired-manifests", true); !result.ok() {
				t.Fatalf("repaired import differs from a clean index: %v", result.Diffs)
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
	selection := dirtyParentSelection{partialFingerprint: "partial:prior", Reason: dirtyChainFallbackSymlinkOrSubmoduleChanged}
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
