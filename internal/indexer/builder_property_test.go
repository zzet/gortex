//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// The sparse-generation equivalence properties.
//
// builder_acceptance_test.go pins one hand-built fixture against a flat index
// of the tree it describes. These two tests generalise that single case into a
// property over generated mutation scripts: whatever a script did to the
// repository, a reader must not be able to tell the composed layer stack from
// a plain whole index of the state the stack claims to describe.
//
// The oracle is the acceptance fixture's own differential, reused rather than
// re-derived — same node and edge rendering, same probe set built from the
// union of both graphs, same reader surface — with the answers RETURNED
// instead of asserted, so a failing case can name the category of read that
// diverged first rather than dumping both graphs.
//
// There is no shrinker. A failure logs the seed, the whole script, and the
// first divergence, which is what it takes to replay the case by hand: the
// generator is a pure function of the seed.

// --- the generated repository -------------------------------------------

// --- the differential, as findings rather than assertions ----------------

// --- shared build plumbing ----------------------------------------------

// --- property 1: the commit layer ---------------------------------------

// TestBuildEquivalenceProperty is the commit-layer oracle. For every seed:
// commit the generated corpus, index that state as the base, run a generated
// mutation script, commit it, build the layer spanning the two trees, and
// require the composition to answer every read the way a plain whole index of
// the second tree does.
func TestBuildEquivalenceProperty(t *testing.T) {
	for _, seed := range propSeedCorpus(t) {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			propRunCommitCase(t, seed)
		})
	}
}

func propRunCommitCase(t *testing.T, seed int64) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	repo := propNewRepo(t, rng)
	baseTree := builderGit(t, repo.dir, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "base")
	propIndex(t, store, repo.dir)

	script, _ := propApplyScript(t, repo, rng)
	builderGit(t, repo.dir, "add", "-A")
	builderGit(t, repo.dir, "commit", "-m", "B")
	targetTree := builderGit(t, repo.dir, "rev-parse", "HEAD^{tree}")
	commitOID := builderGit(t, repo.dir, "rev-parse", "HEAD")
	if targetTree == baseTree {
		t.Fatalf("seed %d: script %s left the tree where it was", seed, script)
	}

	generationID, report := propBuildCommitLayer(t, store, repo, baseTree, targetTree, commitOID)
	t.Logf("seed %d: %s\n  closure=%v indexed=%v nodes=%d edges=%d",
		seed, script, report.ClosurePaths, report.IndexedPaths, report.NodeCount, report.EdgeCount)

	flat := builderOpenStore(t, "flat")
	propIndex(t, flat, repo.dir)
	composed := builderComposed(t, store, generationID)
	if corpus := builderNodeIDs(store.AtGeneration(0)); slices.Equal(corpus, builderNodeIDs(composed)) {
		t.Fatalf("seed %d: the composed view carries the corpus's identities verbatim — the layer changed nothing",
			seed)
	}
	propReportDivergence(t, seed, []propScript{script}, []BuildReport{report}, propCompare(composed, flat))
	builderAssertMasksValidate(t, store, generationID)
	propAssertRedundantPathlessPruned(t, store, generationID, store.AtGeneration(0))
}

// --- property 2: the working-tree layer over the commit layer ------------
