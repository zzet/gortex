//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"testing"

	"github.com/zzet/gortex/internal/semantic"
)

// Semantic enrichment on a working-tree chain. A chained child carries a
// handful of nodes, so the admission floor judged against the child alone
// never admits a compiler pass: its edited file would be published without
// the type-resolved facts a direct build of the same state carries. The floor
// is judged against the whole working-tree state instead (the chain's census
// plus the child's own), and these tests hold the result against a clean
// semantic index of the same checkout.

func TestDirtyChainChildRunsSemanticEnrichment(t *testing.T) {
	// Every unit binds a named type, so the binding half of the oracle
	// compares real rows: a generation that writes the whole repository's
	// rows instead of its own files' duplicates every unmasked file's rows in
	// the file-keyed composition.
	f, c, mgr := semanticGoChainFixture(t, semanticBindingTree(), false)
	coordinatorReconcile(t, c)

	// The whole-module load of this checkout: 20 one-file packages and one
	// 20-file package.
	const modulePackages, moduleFiles = retentionUnits + 1, 2 * retentionUnits
	assertCounter := func(label string, w *GenerationWorkCounters) {
		t.Helper()
		cc := w.CompilerContext
		if !cc.Measured || cc.Scope != semantic.CompilerScopeFull || cc.ScopeReason != semantic.CompilerScopeReasonDisabled ||
			cc.Loads != 1 || cc.Packages != modulePackages || cc.Files != moduleFiles {
			t.Errorf("%s: compiler context %+v, want measured, scope %s (%s), 1 load of %d packages / %d files",
				label, cc, semantic.CompilerScopeFull, semantic.CompilerScopeReasonDisabled, modulePackages, moduleFiles)
		}
	}

	// The chain root dirties enough units for the working-tree state to
	// clear the admission floor on its own: its direct build runs the pass.
	for i := 0; i < 8; i++ {
		semanticWriteUnit(t, f.worktree, accumulatedDirtyIndependent, i, true)
	}
	root := coordinatorReconcile(t, c)
	if root.DirtyParentGenerationID != 0 || !goTypesRan(root.DirtyWork) {
		t.Fatalf("the chain root = %+v (compiler context %+v), want a direct build that ran go/types",
			root, root.DirtyWork.CompilerContext)
	}
	assertCounter("root", root.DirtyWork)
	assertGoSemanticParity(t, f, mgr, "root")

	// Chained single-file edits: each child is a handful of nodes, and still
	// runs the pass, because the working-tree state it describes clears the
	// floor.
	for k, edit := range []struct {
		layout accumulatedDirtyLayout
		unit   int
	}{
		{accumulatedDirtyIndependent, 9}, {accumulatedDirtySamePackage, 3}, {accumulatedDirtyIndependent, 12},
	} {
		semanticWriteUnit(t, f.worktree, edit.layout, edit.unit, true)
		out := coordinatorReconcile(t, c)
		if out.DirtyParentGenerationID == 0 {
			t.Fatalf("edit %d = %+v, want a chained build", k, out)
		}
		w := out.DirtyWork
		if !goTypesRan(w) {
			t.Fatalf("chained edit %d ran no go/types pass: compiler context %+v", k, w.CompilerContext)
		}
		t.Logf("chained edit %d: parent=%d depth=%d parser_inputs=%d context=%d withheld=%d retained=%d go/types=%v packages=%d files=%d scope=%s",
			k, out.DirtyParentGenerationID, out.DirtyChainDepth, w.ParserInputs, w.PlanContext, w.ContextWithheldFiles,
			w.ContextRetainedFiles, w.CompilerContext.Ran, w.CompilerContext.Packages, w.CompilerContext.Files, w.CompilerContext.Scope)
		assertCounter(fmt.Sprintf("chained-%d", k), w)
		if n := semanticGenerationBindingRows(t, f, out.DirtyGenerationID); n == 0 {
			t.Errorf("chained edit %d: the generation wrote no binding rows; the oracle's binding half is vacuous", k)
		}
		assertGoSemanticParity(t, f, mgr, fmt.Sprintf("chained-%d", k))
	}
}
