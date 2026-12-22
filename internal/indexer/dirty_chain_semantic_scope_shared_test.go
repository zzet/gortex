package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/semantic"
)

// scopeAssertCounter requires a handle-rooted load of exactly packages(H).
func scopeAssertCounter(t *testing.T, f *coordinatorFixture, label string, out CheckoutCycle) []string {
	t.Helper()
	w := out.DirtyWork
	if w == nil || !goTypesRan(w) {
		t.Fatalf("%s: the build ran no go/types pass: %+v", label, out)
	}
	cc := w.CompilerContext
	packages := semanticGenerationPackages(t, f, out.DirtyGenerationID)
	t.Logf("%s: parent=%d depth=%d parser_inputs=%d withheld=%d retained=%d scope=%s reason=%q loads=%d packages=%d files=%d load_ms=%d index_ms=%d index_cached=%v handle_packages=%v",
		label, out.DirtyParentGenerationID, out.DirtyChainDepth, w.ParserInputs, w.ContextWithheldFiles, w.ContextRetainedFiles,
		cc.Scope, cc.ScopeReason, cc.Loads, cc.Packages, cc.Files, cc.LoadMs, cc.IndexMs, cc.IndexCached, packages)
	if !cc.Measured || cc.Scope != semantic.CompilerScopeHandleRoots || cc.ScopeReason != "" || cc.Loads != 1 {
		t.Errorf("%s: compiler context %+v, want one handle-rooted load with no fallback", label, cc)
	}
	if cc.Packages != len(packages) {
		t.Errorf("%s: %d packages loaded, want |packages(handle)| = %d (%v)", label, cc.Packages, len(packages), packages)
	}
	return packages
}
