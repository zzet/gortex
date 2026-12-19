//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"errors"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestCheckoutMutationAcceptsRoutedPinnedBaseAfterPrimaryAdvance(t *testing.T) {
	fixture := newPinnedBaseMutationFixture(t)
	mutation, err := fixture.lifecycle.BeginCheckoutMutation(
		t.Context(), fixture.family.checkoutID, fixture.family.worktree, fixture.route.RouteEpoch,
	)
	if err != nil {
		t.Fatalf("admit mutation over routed pinned base: %v", err)
	}
	defer mutation.Close()
	if err := mutation.Prepare(t.Context()); err != nil {
		t.Fatalf("prepare mutation over routed pinned base: %v", err)
	}
}

func TestCheckoutMutationRejectsReleasedOrUnservablePinnedBase(t *testing.T) {
	t.Run("released", func(t *testing.T) {
		fixture := newPinnedBaseMutationFixture(t)
		if !fixture.coordinator.RequestBaseRelease(fixture.baseGeneration, "test release") {
			t.Fatal("release request was not accepted")
		}
		mutation, err := fixture.lifecycle.BeginCheckoutMutation(
			t.Context(), fixture.family.checkoutID, fixture.family.worktree, fixture.route.RouteEpoch,
		)
		if mutation != nil {
			mutation.Close()
		}
		if !errors.Is(err, ErrCheckoutMutationStale) {
			t.Fatalf("released pin admission error = %v, want ErrCheckoutMutationStale", err)
		}
	})

	t.Run("unservable", func(t *testing.T) {
		fixture := newPinnedBaseMutationFixture(t)
		undo := doctorGenerationColumn(
			t, fixture.family.storePath, fixture.baseGeneration,
			"state", string(store_sqlite.ViewGenerationFailed),
		)
		defer undo()
		mutation, err := fixture.lifecycle.BeginCheckoutMutation(
			t.Context(), fixture.family.checkoutID, fixture.family.worktree, fixture.route.RouteEpoch,
		)
		if mutation != nil {
			mutation.Close()
		}
		if !errors.Is(err, ErrCheckoutMutationStale) {
			t.Fatalf("unservable pin admission error = %v, want ErrCheckoutMutationStale", err)
		}
	})
}
