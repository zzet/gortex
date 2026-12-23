//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// These tests use only what the lifecycle exposed before durable last use and
// parking existed, so they can run against an older build and fail there.

// gitSpawns is the process's git spawn count, every class summed.
func gitSpawns() int64 {
	var total int64
	for key, value := range viewmetrics.Read().Flat() {
		if key == viewmetrics.GitSpawnTotal || strings.HasPrefix(key, viewmetrics.GitSpawnTotal+"{") {
			total += value
		}
	}
	return total
}

// An idle scan over automatic checkouts that hold nothing — a pending route,
// no coordinator — asks git nothing: there is nothing to give back, so their
// working trees are irrelevant.
func TestIdleScanSkipsPendingRoutesWithoutGit(t *testing.T) {
	f := newCoordinatorFixture(t)
	ctx := context.Background()
	for i := range 50 {
		id := f.siblingCheckout("idle-" + string(rune('a'+i/26)) + string(rune('a'+i%26)))
		checkout, found, err := f.catalog.GetCheckout(ctx, id)
		if err != nil || !found {
			t.Fatalf("sibling %s: found=%v err=%v", id, found, err)
		}
		// A real directory, so a scan that did sample would reach git.
		if err := os.MkdirAll(checkout.RootPath, 0o755); err != nil {
			t.Fatal(err)
		}
		err = f.catalog.UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
			CheckoutID: id, GraphID: f.graphID, State: store_sqlite.RoutePending,
		})
		if err != nil {
			t.Fatalf("pending route of %s: %v", id, err)
		}
	}
	l := idleRestartedLifecycle(f, time.Now().Add(-8*24*time.Hour))
	before := gitSpawns()
	released, err := l.ReleaseIdleCheckouts(ctx)
	if err != nil || len(released) != 0 {
		t.Fatalf("released %v (%v), want nothing", released, err)
	}
	if spawned := gitSpawns() - before; spawned != 0 {
		t.Fatalf("the idle scan spawned %d git processes over checkouts holding nothing, want 0", spawned)
	}
}

// A checkout whose only change is a deleted file, idle past the interval, is
// released: the deletion is dated by the directory that held the file and the
// index, never by the moment a scan happens to notice it.
func TestIdleDeletionSentinelNotNow(t *testing.T) {
	f := newCoordinatorFixture(t)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	if err := os.Remove(filepath.Join(f.worktree, "island.go")); err != nil {
		t.Fatal(err)
	}
	cycle := coordinatorReconcile(t, c)
	if cycle.CommitGenerationID <= 0 {
		t.Fatalf("fixture: no commit layer: %+v", cycle)
	}
	old := time.Now().Add(-9 * 24 * time.Hour)
	backdateCheckoutGenerations(t, f, time.Now().Add(-8*24*time.Hour))
	checkout, _, err := f.catalog.GetCheckout(context.Background(), f.checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{f.worktree, filepath.Join(checkout.GitDir, "index")} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("backdate %s: %v", path, err)
		}
	}
	l := idleRestartedLifecycle(f, time.Now().Add(-8*24*time.Hour))
	l.coordinators = map[string]*CheckoutCoordinator{f.checkoutID: c}
	released, err := l.ReleaseIdleCheckouts(context.Background())
	if err != nil || !slices.Equal(released, []string{f.checkoutID}) {
		t.Fatalf("released %v (%v), want the checkout whose only change is an old deletion", released, err)
	}
	if route := f.route(); route.State != store_sqlite.RoutePending {
		t.Fatalf("route %+v, want pending after the release", route)
	}
}
