//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// An edit lease withdraws the routed working tree before it writes. The
// withdrawn generation stays the last published working tree until the
// edit's build republishes, so Prepare records it with the route it left,
// and the record stops matching the moment the route flips again.
func TestCheckoutMutationPrepareRecordsWithdrawnWorkingTree(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	ctx := t.Context()
	before := f.route()
	checkout, found, err := f.catalog.GetCheckout(ctx, f.checkoutID)
	if err != nil || !found {
		t.Fatalf("GetCheckout: found=%v err=%v", found, err)
	}
	if record, found := l.WithdrawnWorkingTree(f.checkoutID); found {
		t.Fatalf("a checkout nothing has edited reports a withdrawn working tree: %+v", record)
	}

	m, err := l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, before.RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	pending := f.route()
	if pending.State != store_sqlite.RoutePending || pending.DirtyGenerationID != 0 ||
		pending.CommitGenerationID != before.CommitGenerationID || pending.RouteEpoch != before.RouteEpoch+1 {
		t.Fatalf("Prepare left route %+v, want the commit generation of %+v alone, pending, one epoch on", pending, before)
	}
	want := WithdrawnWorkingTree{
		CheckoutID:        f.checkoutID,
		Incarnation:       checkout.Incarnation,
		Route:             pending,
		DirtyGenerationID: before.DirtyGenerationID,
	}
	if got, found := l.WithdrawnWorkingTree(f.checkoutID); !found || got != want {
		t.Fatalf("withdrawn working tree = %+v (found=%v), want %+v", got, found, want)
	}

	// Prepare is idempotent until the refresh. A second call on the pending
	// route withdraws nothing, so it must not replace the record.
	if err := m.Prepare(ctx); err != nil {
		t.Fatalf("second Prepare: %v", err)
	}
	if got, found := l.WithdrawnWorkingTree(f.checkoutID); !found || got != want {
		t.Fatalf("a second Prepare changed the record to %+v (found=%v), want %+v", got, found, want)
	}

	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc WithdrawnEdit() {}\n")
	ticket, err := m.EnqueueRefresh(ctx, filepath.Join(f.worktree, "helper.go"))
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	// The queued refresh has not run yet: the route and the record agree.
	if route := f.route(); route != pending {
		t.Fatalf("the route moved before the refresh ran: %+v, want %+v", route, pending)
	}
	if got, found := l.WithdrawnWorkingTree(f.checkoutID); !found || got != want {
		t.Fatalf("closing the lease changed the record to %+v (found=%v), want %+v", got, found, want)
	}

	c.cycle(ctx)
	if result := awaitCheckoutRefresh(t, ticket); result.Err != nil || !result.Reindexed {
		t.Fatalf("the edit's refresh = %+v", result)
	}
	published := f.route()
	if published.State != store_sqlite.RouteActive || published.DirtyGenerationID <= 0 {
		t.Fatalf("the refresh left route %+v, want an active route", published)
	}
	got, found := l.WithdrawnWorkingTree(f.checkoutID)
	if found && (got.Route == published || got.Route.RouteEpoch == published.RouteEpoch) {
		t.Fatalf("the record %+v still matches the republished route %+v", got, published)
	}
}
