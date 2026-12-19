package indexer

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// useCheckout marks c used with a base advance pending — what a selection
// after the lifecycle noted the advance does — so its next cycle applies the
// advance instead of deferring it to the next use (checkout_propagation.go).
func useCheckout(c *CheckoutCoordinator) {
	c.NoteBaseAdvance(0, "advanced", "the family's base advanced")
	c.wantRebase("selected", false)
}

// advancePrimaryBase commits one new file on the primary checkout and records
// its tree as the family's committed base, which is what every dependent's
// graphBase reads. It returns the new base tree and the file's name.
//
// One file, deliberately: the dependent's recomposed delta is the difference
// between this tree and the dependent's own, so a one-file advance makes the
// bound observable — a delta that claimed more than that path would not be a
// delta.
func advancePrimaryBase(t *testing.T, f *coordinatorFixture) (tree, file string) {
	t.Helper()
	return advancePrimaryBaseWith(t, f, "advanced.go", "Advanced")
}

// advancePrimaryBaseWith is advancePrimaryBase with the file it adds named by
// the caller, so a test that has to advance the base twice adds a different
// path each time — committing the same bytes again is not a commit at all.
func advancePrimaryBaseWith(t *testing.T, f *coordinatorFixture, file, symbol string) (tree, name string) {
	t.Helper()
	contents := "package fixture\n\nfunc " + symbol + "() {\n\tHelper()\n}\n"
	if err := os.WriteFile(filepath.Join(f.primary, file), []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s in the primary: %v", file, err)
	}
	builderGit(t, f.primary, "add", "-A")
	builderGit(t, f.primary, "commit", "-m", "advance the base")
	tree = builderGit(t, f.primary, "rev-parse", "HEAD^{tree}")
	f.movePrimaryHead(t, tree)
	return tree, file
}

// claimedPaths lists the graph paths one generation's layer claims — the
// payload's own ownership masks, read through the same layer contract the
// composed reader applies.
//
// A path the generation declared read-only CONTEXT is deliberately not here:
// the generation states no claim over it and the layer below answers for it
// (graphview.GenerationLayer.FilePaths / ContextPaths). closurePaths is the
// other half, for a caller asking what the pass reached rather than what it
// speaks for.
func claimedPaths(t *testing.T, store *store_sqlite.Store, generationID int64) []string {
	t.Helper()
	return generationLayerPaths(t, store, generationID, false)
}

// closurePaths lists every path one generation's pass reached: the ones it
// claims plus the ones it declared read-only context. It is what "the closure
// did not leave this file out" has to be asked about — whether a file the
// closure pulled in ends up claimed or context is the ownership split's
// decision, and the closure's own question is whether the pass saw it at all.
func closurePaths(t *testing.T, store *store_sqlite.Store, generationID int64) []string {
	t.Helper()
	return generationLayerPaths(t, store, generationID, true)
}

func generationLayerPaths(t *testing.T, store *store_sqlite.Store, generationID int64, withContext bool) []string {
	t.Helper()
	layer, err := graphview.NewGenerationLayer(store.AtGeneration(generationID))
	if err != nil {
		t.Fatalf("open generation %d as a layer: %v", generationID, err)
	}
	out := layer.FilePaths()
	if withContext {
		out = append(out, layer.ContextPaths()...)
		sort.Strings(out)
	}
	return out
}

// buildSeconds reads how many builds one slot has observed. The duration
// series' COUNT is the committed-base build counter: resolveCommitLayer
// observes one sample per commit-layer build and buildDirtyLayerOver one
// per working-tree build attempt, so a delta of 1 is one build.
func buildSeconds(s viewmetrics.Snapshot, slot string) int64 {
	return s.Durations[viewmetrics.CoordinatorBuildSeconds+"{"+viewmetrics.LabelSlot+"="+slot+"}"].Count
}

// generationCensus counts the store's generations by kind.
func generationCensus(f *coordinatorFixture) map[string]int {
	out := map[string]int{}
	for _, row := range f.generations() {
		out[row.GenerationKind]++
	}
	return out
}
