//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestCheckoutSearcherPublishesBoundedRebuildReasons(t *testing.T) {
	const (
		built       = "views_checkout_searcher_built_total"
		invalidated = "views_checkout_searcher_invalidated_total"
		rebuild     = "views_checkout_searcher_rebuild_total"
		firstUse    = rebuild + "{reason=first_use}"
	)
	f, c := textChainCoordinator(t)
	lifecycle := &CheckoutLifecycle{
		store:        f.store,
		catalog:      f.catalog,
		leases:       f.leases,
		coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c},
	}
	ctx := t.Context()
	counters := func() map[string]int64 {
		t.Helper()
		health, err := lifecycle.ViewsHealth(ctx)
		if err != nil {
			t.Fatalf("read the daemon view-health counters: %v", err)
		}
		return health.Counters
	}
	search := func(query string) {
		t.Helper()
		matches, served, err := lifecycle.GrepCheckout(ctx, CheckoutTextQuery{
			CheckoutID: f.checkoutID, Query: query,
		})
		if err != nil || !served || len(matches) != 1 || matches[0].Path != "island.go" {
			t.Fatalf("search %q: served=%v matches=%v err=%v", query, served, grepPaths(matches), err)
		}
	}
	checkDelta := func(step string, before, after map[string]int64, wantBuilt, wantInvalidated, wantFirstUse int64) {
		t.Helper()
		for key, want := range map[string]int64{
			built: wantBuilt, invalidated: wantInvalidated, firstUse: wantFirstUse,
		} {
			if got := after[key] - before[key]; got != want {
				t.Errorf("%s: %s changed by %d, want %d", step, key, got, want)
			}
		}
		for key, count := range after {
			if strings.HasPrefix(key, rebuild+"{") && key != firstUse && count != before[key] {
				t.Errorf("%s: unexpected rebuild counter change for %s", step, key)
			}
		}
	}

	worktreeWrite(t, f.worktree, "island.go", "package fixture\n\nfunc Island() {} // initial-rebuild-marker\n")
	if cycle := coordinatorReconcile(t, c); !cycle.DirtyBuilt {
		t.Fatalf("initial edit published no dirty layer: %+v", cycle)
	}
	before := counters()
	search("initial-rebuild-marker")
	cold := counters()
	checkDelta("first build", before, cold, 1, 0, 1)

	search("initial-rebuild-marker")
	warm := counters()
	checkDelta("cache hit", cold, warm, 0, 0, 0)

	worktreeWrite(t, f.worktree, "island.go", "package fixture\n\nfunc Island() {} // incremental-patch-marker\n")
	if cycle := coordinatorReconcile(t, c); !cycle.DirtyBuilt {
		t.Fatalf("second edit published no dirty layer: %+v", cycle)
	}
	search("incremental-patch-marker")
	if stats := c.textSearchStats(); stats.Last != "patch" || stats.Patches != 1 {
		t.Fatalf("second edit did not patch the searcher: %+v", stats)
	}
	checkDelta("patch", warm, counters(), 0, 1, 0)

	labels := viewmetrics.LabelVocabularies(rebuild)
	reasons := labels["reason"]
	slices.Sort(reasons)
	wantReasons := []string{"commit_moved", "commit_moved_alias", "commit_moved_large", "first_use", "no_manifest"}
	if len(labels) != 1 || !slices.Equal(reasons, wantReasons) {
		t.Errorf("rebuild labels = %v, want only reason with values %v", labels, wantReasons)
	}
	registry := viewmetrics.New()
	registry.Count(rebuild, "unexpected_reason")
	otherKey := rebuild + "{reason=other}"
	if got := registry.Snapshot().Flat(); len(got) != 1 || got[otherKey] != 1 {
		t.Errorf("unexpected reason exported %v, want one bounded %s", got, otherKey)
	}
}
