//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// The committed-base advancement fan-out.
//
// A dependent worktree's layers are keyed on the base they were built over
// (CheckoutCoordinator.commitIdentity carries the base's committed tree as the
// layer's lower_view_fingerprint). When the primary publishes a new committed
// base, nothing in the daemon told the dependents: ensureCoordinator signals on
// the DEPENDENT's own HEAD moving, which a base advance is not, so the news
// arrived on the 15-second poll at best. These tests drive the real path — a
// real lifecycle over a real store, a real publication through the catalog's own
// protocol — and assert what the dependents are told and when.

// TestBaseAdvanceIsNotedOnEveryDependentExactlyOnce is the production trace: a
// committed base adopted through the catalog reaches the coordinators the
// lifecycle is running, without any poll: every dependent notes it once and
// applies it on its next use, and nothing is woken — neither the dependents,
// nor the base's own owner, nor a checkout in another family.
func TestBaseAdvanceIsNotedOnEveryDependentExactlyOnce(t *testing.T) {
	f := newFanoutFixture(t)

	first := f.dependent("checkout-one", "one")
	second := f.dependent("checkout-two", "two")
	one := newFanoutCoordinator(t, first.CheckoutID, f.familyID)
	two := newFanoutCoordinator(t, second.CheckoutID, f.familyID)
	// The owner is the checkout the base is published FOR; its route is not
	// composed over itself. A checkout in another family shares nothing with
	// this publication at all.
	owner := newFanoutCoordinator(t, f.ownerID, f.familyID)
	stranger := newFanoutCoordinator(t, "checkout-stranger", "family-other")
	for _, c := range []*fanoutCoordinator{one, two, owner, stranger} {
		require.True(t, f.lifecycle.installCoordinatorAtHead(store_sqlite.Checkout{
			CheckoutID: c.coordinator.checkoutID, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
		}, c.coordinator))
	}
	one.requireQuiet(t, "a dependent before any publication")

	adoption := f.publish(t, "tree-a", "commit-a", 1000, 0)
	require.True(t, adoption.GenerationID > 0)

	one.waitForNote(t, "the first dependent", 1)
	two.waitForNote(t, "the second dependent", 1)
	for _, c := range []*fanoutCoordinator{one, two, owner, stranger} {
		c.requireQuiet(t, c.coordinator.checkoutID+" after the base advance")
	}
	require.Equal(t, 1, one.coordinator.PropagationStats().Noted, "one advance is one note")
	require.Equal(t, 1, two.coordinator.PropagationStats().Noted, "one advance is one note")
	require.Zero(t, owner.coordinator.PropagationStats().Noted, "the base's own owner noted its own publication")
	require.Zero(t, stranger.coordinator.PropagationStats().Noted, "a checkout in another family noted the advance")

	// The head the dependents key on moved with the adoption, in the adoption's
	// own transaction — not an hour later when the janitor next samples.
	owned := f.owner(t)
	require.Equal(t, "tree-a", owned.HeadTree, "the adoption did not advance the owner's committed tree")
	require.Equal(t, "commit-a", owned.HeadCommit)
	require.True(t, adoption.HeadAdvanced)
}

// TestBaseReplayNotesNothing keeps the fan-out honest about what it is
// announcing. Re-adopting the pointer that is already installed changes nothing
// a dependent could observe, and a note for it would be a rebase — and, on a
// checkout whose identity has moved, a build — bought with nothing.
func TestBaseReplayNotesNothing(t *testing.T) {
	f := newFanoutFixture(t)
	dependent := f.dependent("checkout-one", "one")
	one := newFanoutCoordinator(t, dependent.CheckoutID, f.familyID)
	require.True(t, f.lifecycle.installCoordinatorAtHead(store_sqlite.Checkout{
		CheckoutID: dependent.CheckoutID, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}, one.coordinator))

	f.publish(t, "tree-a", "commit-a", 1000, 0)
	one.waitForNote(t, "the dependent", 1)

	ctx := context.Background()
	publication, found, err := f.catalog.DedicatedBasePublication(ctx, f.graphID)
	require.NoError(t, err)
	require.True(t, found)
	replay, err := f.catalog.AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: publication.Claim})
	require.NoError(t, err)
	require.True(t, replay.AlreadyAdopted)
	one.requireQuiet(t, "the dependent, on a replayed adoption")
	require.Equal(t, 1, one.coordinator.PropagationStats().Noted, "a replayed adoption was noted again")
}

// TestClosedLifecycleStopsHearingAdoptions pins the release half. A lifecycle
// that has shut down still shares the store with whatever publishes next — a
// one-shot server in the same process, another fixture — and an announcement
// that reached its torn-down registry would reach coordinators it has joined.
func TestClosedLifecycleStopsHearingAdoptions(t *testing.T) {
	f := newFanoutFixture(t)
	dependent := f.dependent("checkout-one", "one")
	one := newFanoutCoordinator(t, dependent.CheckoutID, f.familyID)
	require.True(t, f.lifecycle.installCoordinatorAtHead(store_sqlite.Checkout{
		CheckoutID: dependent.CheckoutID, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}, one.coordinator))

	require.NoError(t, f.lifecycle.Close())
	// Closing the lifecycle closes the coordinators it holds, so this one is
	// re-armed as a fresh loop the closed registry knows nothing about.
	fresh := newFanoutCoordinator(t, dependent.CheckoutID, f.familyID)
	f.lifecycle.coordMu.Lock()
	f.lifecycle.coordinators[dependent.CheckoutID] = fresh.coordinator
	f.lifecycle.coordMu.Unlock()

	f.publish(t, "tree-a", "commit-a", 1000, 0)
	fresh.requireQuiet(t, "a coordinator held by a closed lifecycle")
	require.Zero(t, fresh.coordinator.PropagationStats().Noted, "a closed lifecycle announced the adoption")
}
