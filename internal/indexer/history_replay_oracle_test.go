//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"crypto/sha256"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// The history-replay parity oracle.
//
// A checkout is taken through a sequence of working-tree states — a body
// edit, a signature change, an added declaration, a rename across a package, an
// added file, a removed file, an import change, a partial undo and a full undo
// — one state at a time, each published through the checkout coordinator
// exactly as a save would be. After every step the view the coordinator serves
// for the checkout is compared, row by row (every node and every edge, all
// fields but the view-only ones builderRenderNode / builderRenderEdge drop),
// with a fresh whole index of the same working tree. A step passes when the two
// row sets are identical; the only rows a step may differ by are those an
// entry of replayAllowList names, and that list is empty: a whole index of a
// tree is row-for-row reproducible (two whole indexes of the real repository in
// separate processes differ by 0 rows; the order-independence pins are
// TestExternalCallCollisionSurvivorIsIndependentOfOrder,
// TestReceiverMutationBindsTheMethodsOwnPackageField,
// TestContractNodeIsTheFirstRecordWhateverTheListingOrder and
// TestSharedSyntheticNodeKeepsTheSmallestFileWhateverTheOrder), so every
// differing row is attributable to the edit path.
//
// The fixture arm runs in the normal suite with chaining off and on.
// The optional real-repository oracle is in history_replay_acceptance_test.go.

// --- the edit vocabulary -------------------------------------------------

// --- the comparison ------------------------------------------------------

// --- the driver ----------------------------------------------------------

// --- the fixture arm -----------------------------------------------------

func replayFixtureSteps(o *replayOriginals) []replayStep {
	return []replayStep{
		replayBodyEdit(o, "a/a.go", "replay-body"),
		replaySignatureChange(o, "b/b.go"),
		replayAddDeclaration(o, "b/b.go"),
		replayRenameInPackage(o, "a/a.go"),
		replayAddFile(o, "e/e.go", `package e

import (
	"example.com/replay/b"
	"example.com/replay/d"
)

func E() string {
	_ = b.ReplayProbe()
	return d.D()
}
`),
		replayRemoveFile(o, "d/d.go"),
		replayImportEdit(o, "c/c.go", replayModule+"/b", "func CB() int { return b.B(3) }"),
		replayUndo(o, "a/a.go"),
		replayUndoAll(o),
	}
}

// TestHistoryReplayMatchesAWholeIndexAfterEveryStep is the fixture arm of the
// oracle: every step through the coordinator, in three arms — chained deltas
// compacted at the depth bound, a chain folded by copy after every edit, and
// every multi-file change imported file by file.
//
// The three arms walk the same steps over the same tree, so each step's
// working tree is byte-identical in all of them, and a whole index of a tree
// is row-for-row reproducible wherever the tree sits on disk. The whole index
// of each distinct working tree is therefore built once and compared against
// every arm that reaches it, rather than rebuilt per arm.
func TestHistoryReplayMatchesAWholeIndexAfterEveryStep(t *testing.T) {
	cleanByTree := map[[sha256.Size]byte]graph.Reader{}
	parent := t
	arms := []struct {
		name        string
		foldPaths   int
		importPaths int
	}{{"chained", 0, 0}, {"fold-every-edit", 1, 0}, {"import-file-by-file", 0, 1}}
	for _, arm := range arms {
		t.Run(arm.name, func(t *testing.T) {
			if arm.foldPaths > 0 {
				old := dirtyChainFoldPaths
				dirtyChainFoldPaths = arm.foldPaths - 1
				t.Cleanup(func() { dirtyChainFoldPaths = old })
			}
			if arm.importPaths > 0 {
				old := importInteractivePaths
				importInteractivePaths = arm.importPaths
				t.Cleanup(func() { importInteractivePaths = old })
			}
			f := newCoordinatorFixtureWithTree(t, replayTree())
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
			c.compaction.quiet = -1
			coordinatorReconcile(t, c)
			h := &replayHarness{f: f, c: c, sampleLimit: 40, clean: func(t *testing.T, label string) (graph.Reader, func()) {
				key := replayTreeDigest(t, f.worktree)
				if clean, ok := cleanByTree[key]; ok {
					return clean, nil
				}
				// Opened on the parent, so later arms can still read it.
				store := builderOpenStore(parent, label)
				builderIndex(t, store, f.worktree)
				cleanByTree[key] = store
				return store, nil
			}}
			records := h.run(t, replayFixtureSteps(newReplayOriginals(f.worktree)))
			if len(records) != 9 {
				t.Fatalf("ran %d steps, want 9", len(records))
			}
			built := 0
			for _, rec := range records {
				if rec.DirtyBuilt {
					built++
				}
			}
			if built < len(records)-1 {
				t.Fatalf("only %d of %d steps built a working-tree layer", built, len(records))
			}
		})
	}
}

// TestHistoryReplayOracleSeesAnEditPathDifference is the oracle's own
// sensitivity check: a served view missing one edge the whole index holds is a
// failing step, not a pass.
func TestHistoryReplayOracleSeesAnEditPathDifference(t *testing.T) {
	repo := builderTempDir(t, "repo")
	builderWriteTree(t, repo, replayTree())
	a := builderOpenStore(t, "a")
	builderIndex(t, a, repo)
	b := builderOpenStore(t, "b")
	builderIndex(t, b, repo)
	if rec := replayCompare(a, b, 5); rec.differing() != 0 {
		t.Fatalf("two whole indexes of one tree differ: %+v", rec)
	}
	var victim *graph.Edge
	for _, e := range b.AllEdges() {
		if e.Kind == graph.EdgeCalls {
			victim = e
			break
		}
	}
	if victim == nil {
		t.Fatal("the fixture has no call edge")
	}
	if !b.RemoveEdge(victim.From, victim.To, victim.Kind) {
		t.Fatalf("remove %v", victim)
	}
	rec := replayCompare(b, a, 5)
	if rec.CleanOnlyEdges == 0 || rec.differing() == 0 {
		t.Fatalf("a served view missing %s -> %s compares clean: %+v", victim.From, victim.To, rec)
	}
}

// --- the real-repository arm ---------------------------------------------
