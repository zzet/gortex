package indexer

import "testing"

// Fast detachment depends on a real kernel change-stamp proof. Unsupported
// filesystems keep the conservative, yieldable lane path; only that explicit
// platform verdict is a prerequisite skip for physical-detachment fixtures.
func requireImportReadSetProof(t *testing.T, c *CheckoutCoordinator) {
	t.Helper()
	requireTrustedChangeStamps(t, c.sampler)
}
