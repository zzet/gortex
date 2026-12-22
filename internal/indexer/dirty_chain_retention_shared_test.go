package indexer

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// chainCoordinatorOn is an inert chained coordinator over f. Its
// compactions start without waiting for a quiet interval: the harness runs
// them between edits, when nothing else runs.
func chainCoordinatorOn(t *testing.T, f *coordinatorFixture, cfg CheckoutCoordinatorConfig) *CheckoutCoordinator {
	t.Helper()
	c := f.inertCoordinator(t, cfg)
	c.compaction.quiet = -1
	return c
}

// chainDirtyGenerations lists every working-tree generation the catalog holds
// for the fixture's checkout, whatever its state.
func chainDirtyGenerations(t *testing.T, f *coordinatorFixture) []store_sqlite.ViewGeneration {
	t.Helper()
	rows, err := f.catalog.ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{CheckoutID: f.checkoutID})
	if err != nil {
		t.Fatalf("list generations: %v", err)
	}
	var out []store_sqlite.ViewGeneration
	for _, row := range rows {
		if row.GenerationKind == DirtyLayerGenerationKind {
			out = append(out, row)
		}
	}
	return out
}

// retentionTree is 20 one-file packages and 20 files of one package, plus the
// module file: independent and same-package edits in one checkout.
func retentionTree() map[string]string {
	tree := map[string]string{"go.mod": "module " + accumulatedDirtyModule + "\n\ngo 1.22\n"}
	for i := 0; i < retentionUnits; i++ {
		for _, layout := range []accumulatedDirtyLayout{accumulatedDirtyIndependent, accumulatedDirtySamePackage} {
			tree[accumulatedDirtyUnitPath(layout, i)] = accumulatedDirtyUnitSource(layout, i, false, false)
		}
	}
	return tree
}

const retentionUnits = 20
