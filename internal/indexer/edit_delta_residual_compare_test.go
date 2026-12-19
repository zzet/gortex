//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"testing"

	"github.com/zzet/gortex/internal/config"
)

// The comparison on the kind-parity chain, with the residual list
// (GX_PARITY_RESIDUALS): after every edit, nothing the list does not excuse,
// and so nothing a delta defect. It is the small twin of the large-layer
// test's use of editDeltaResidualCompare.
func TestEditDeltaResidualCompareOnTheChain(t *testing.T) {
	list := os.Getenv("GX_PARITY_RESIDUALS")
	if list == "" {
		t.Skip("set GX_PARITY_RESIDUALS to the residual list")
	}
	repoDir, store := kindParityRepo(t, "residual-compare")
	primaryStore := builderOpenStore(t, "residual-compare-primary")
	builderIndex(t, primaryStore, repoDir)
	primary := primaryOnIndexedStore(t, primaryStore, config.Default().Index)
	defer primary.Close()
	builder := builderNewBuilder(store)
	h := newDirtyChainBuilder(t, builder, store, repoDir, true)
	h.compact = false
	for i, edit := range kindParityEdits() {
		applyKindParityEdit(t, repoDir, edit)
		if _, err := primary.IncrementalReindexPaths(repoDir, edit.paths()); err != nil {
			t.Fatal(err)
		}
		_, _, chain := h.build()
		clean := builderOpenStore(t, fmt.Sprintf("residual-compare-clean-%d", i))
		builderIndex(t, clean, repoDir)
		changed := make([]string, 0, len(edit.paths()))
		for _, p := range edit.paths() {
			changed = append(changed, builderGraphPath(builderRepoPrefix, p))
		}
		if defects := editDeltaResidualCompare(t, dirtyChainComposed(t, store, chain), clean, primaryStore, changed, list, ""); len(defects) > 0 {
			t.Errorf("depth %d/%s: %d delta defects", len(chain), edit.name, len(defects))
		}
	}
}
