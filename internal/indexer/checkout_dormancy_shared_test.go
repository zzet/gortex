package indexer

import (
	"context"
	"time"

	"github.com/stretchr/testify/require"
)

// activateAndWait activates one checkout and blocks until its coordinator is
// registered — the point at which SignalCheckout will find it, which is the
// precondition the tests that go on to signal or read the checkout rely on. A
// coordinator whose build loop has merely started is not yet in the registry,
// so the poll waits on registry membership rather than on a live loop.
// Activation is fire-and-forget, so the build lands on the lifecycle's own
// goroutine; the poll is what lets a test read the result deterministically
// without reaching into the activation's internals.
func (f *lifecycleFixture) activateAndWait(checkoutID string) {
	f.t.Helper()
	if !f.lc.ActivateCheckout(checkoutID, "test activation") {
		f.t.Fatalf("activation of %s was rejected", checkoutID)
	}
	deadline := time.Now().Add(15 * time.Second)
	for !f.lc.coordinatorRegistered(checkoutID) {
		if time.Now().After(deadline) {
			f.t.Fatalf("coordinator for %s never came up after activation", checkoutID)
		}
		time.Sleep(time.Millisecond)
	}
	// The activation's start-time racily clean index refresh takes the
	// checkout's index lock; the test's own git commands come after it.
	f.lc.coordMu.Lock()
	coordinator := f.lc.coordinators[checkoutID]
	f.lc.coordMu.Unlock()
	if !coordinator.awaitRacyIndexHeal(30 * time.Second) {
		f.t.Fatalf("the racily clean index refresh of %s never finished", checkoutID)
	}
}

// automaticCheckoutID returns the family's checkout administered under one
// worktree's name. Git spells a worktree by its directory's base name, which is
// the name passed to worktreeOf, so the admin name is the stable handle a test
// can name a specific automatic checkout by.
func (f *lifecycleFixture) automaticCheckoutID(familyID, adminName string) string {
	f.t.Helper()
	checkouts, err := f.catalog.ListCheckouts(context.Background(), familyID)
	require.NoError(f.t, err)
	for i := range checkouts {
		if checkouts[i].AdminName == adminName {
			return checkouts[i].CheckoutID
		}
	}
	f.t.Fatalf("family %s holds no checkout administered as %q", familyID, adminName)
	return ""
}
