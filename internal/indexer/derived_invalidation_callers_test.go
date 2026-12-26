//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// A file whose references are only bound again kept its derived rows, so it
// does not decide whether the captured rows suffice. It does as soon as a save
// or a retry that joins names it for another reason.
func TestPlanLeavesOutReboundCallers(t *testing.T) {
	const both = DerivedInvalidatesDeclarations | DerivedInvalidatesRuntime
	prior := &capabilityPrior{files: map[string]struct{}{"saved": {}}}
	newPlan := func() DerivedInvalidationPlan {
		plan := DerivedInvalidationPlan{Files: []string{"saved"}, structuralFiles: []string{"saved"}, HierarchyUnchanged: []string{"saved"}}
		plan.joinCallers([]string{"caller", "saved"})
		return plan
	}
	plan := newPlan()
	require.Equal(t, []string{"caller", "saved"}, plan.Files)
	require.Equal(t, []string{"saved"}, plan.changedFiles())
	require.True(t, plan.hierarchyUnchanged())
	require.Zero(t, plan.rederiveUncovered(graph.New(), prior).Flags)
	require.Equal(t, plan, cloneDerivedInvalidationPlan(plan))
	require.Empty(t, pruneDerivedFiles(plan, []string{"caller"}).callerFiles)

	unchanged := DerivedInvalidationPlan{Files: []string{"caller"}, structuralFiles: []string{"caller"}, HierarchyUnchanged: []string{"caller"}}
	require.Equal(t, []string{"caller", "saved"}, hierarchyUnchangedByBoth(plan, unchanged))

	alone := DerivedInvalidationPlan{structuralFiles: []string{"saved"}}
	alone.joinCallers([]string{"caller"})
	require.False(t, alone.hierarchyUnchanged())
	require.False(t, prior.covers(alone.changedFiles()))

	for name, join := range map[string]func(*IndexResult){
		"read again by a joined save": func(r *IndexResult) {
			r.DerivedInvalidation.Merge(DerivedInvalidationPlan{Files: []string{"caller"}, structuralFiles: []string{"caller"}})
		},
		"deleted before": func(r *IndexResult) {
			deleted := DerivedInvalidationPlan{Files: []string{"caller"}}
			deleted.Merge(r.DerivedInvalidation)
			r.DerivedInvalidation = deleted
		},
		"retried": func(r *IndexResult) { r.joinRetryFiles([]string{"caller"}) },
	} {
		t.Run(name, func(t *testing.T) {
			result := &IndexResult{DerivedInvalidation: newPlan(), capabilityPrior: prior}
			join(result)
			joined := result.DerivedInvalidation
			require.Equal(t, []string{"caller", "saved"}, joined.changedFiles())
			require.False(t, joined.hierarchyUnchanged())
			require.Equal(t, both, joined.rederiveUncovered(graph.New(), result.capabilityPrior).Flags&both)
		})
	}
}

// A changed signature only has the call bound again. Through a changed export
// a name in the caller can mean another declaration.
func TestCallersOfAChangedExportCountAsChanged(t *testing.T) {
	const caller = builderRepoPrefix + "/web/page.ts"
	for name, tc := range map[string]struct {
		module  string
		callers []string
	}{
		"signature": {"export function alpha(n: number) { return 1 }\n", []string{caller}},
		"export":    {"function beta() { return 2 }\nexport { beta as alpha }\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			dir := builderTempDir(t, "repo")
			builderWriteTree(t, dir, perSaveRestoreTree())
			idx := perSaveRestoreIndexer(t, builderOpenStore(t, "updated"), zap.NewNop())
			_, err := idx.Index(dir)
			require.NoError(t, err)
			path := filepath.Join(dir, "web", "api.ts")
			bumpMtime(t, path, tc.module)
			result, err := idx.IncrementalReindexPaths(dir, []string{path})
			require.NoError(t, err)
			require.Contains(t, result.DerivedInvalidation.Files, caller)
			require.ElementsMatch(t, tc.callers, result.DerivedInvalidation.callerFiles)
		})
	}
}
