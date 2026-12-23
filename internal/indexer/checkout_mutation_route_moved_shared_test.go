package indexer

import (
	"os"
	"path/filepath"
	"testing"
)

// A reftable directory prevents the stat-based HEAD proof. Git still uses
// this fixture's configured files ref store, so its full sample stays valid.
func forceSampledMutationAdmission(t *testing.T, f *coordinatorFixture, c *CheckoutCoordinator) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(f.primary, ".git", "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if c.sampler.CaptureHeadEvidence().Usable() {
		t.Fatal("fixture did not disable the stat-based HEAD proof")
	}
	if _, err := c.sampler.Sample(t.Context()); err != nil {
		t.Fatalf("the fallback git sample must remain usable: %v", err)
	}
}
