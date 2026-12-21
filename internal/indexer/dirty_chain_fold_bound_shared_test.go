package indexer

import "testing"

// mcpChainAtTheCap drives edits until the routed chain is at the physical cap.
func mcpChainAtTheCap(t *testing.T, f *coordinatorFixture, l *CheckoutLifecycle) {
	t.Helper()
	var out CheckoutCycle
	for i := 0; i < maxChainWalkDepth; i++ {
		out = mcpEdit(t, l, f, func() { chainBurstEdit(t, f, i) })
	}
	if out.DirtyChainDepth != maxChainWalkDepth {
		t.Fatalf("depth %d after %d edits (%s), want the cap", out.DirtyChainDepth, maxChainWalkDepth, out.DirtyChainReason)
	}
}
