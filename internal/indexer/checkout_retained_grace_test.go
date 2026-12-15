package indexer

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestRetainedBudgetGraceExpiresAfterDisplacement(t *testing.T) {
	for _, source := range []string{"coordinator", "catalog"} {
		t.Run(source, func(t *testing.T) {
			f, l, c := newCheckoutCostFixture(t)
			f.ensureRowCounters()
			t.Cleanup(func() { viewmetrics.SetGauge(viewmetrics.RetainedLayerGraceBytes, 0) })
			old, key := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), 0, "old", 1024, 2)
			c.retainCommit(t.Context(), key, old)
			c.rememberRoutedCommit(old)
			f.now = f.now.Add(time.Hour) // age of the route is not age of displacement
			active := f.keepCommit(c, 0, "active", 2)
			f.setRoute(c.checkoutID, active, 0, store_sqlite.RouteActive)
			if source == "coordinator" {
				c.rememberRoutedCommit(active)
			}
			price := f.indexedBytes(old)
			limit := price * 4 / 5 // price fits exactly at the ceiling
			isolateRetainedBudgetEnv(t, "0", "0", fmt.Sprint(limit))
			coords := l.registeredCoordinators()
			sweep := func() {
				t.Helper()
				require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
			}
			sweep()
			require.Empty(t, l.owed)
			require.Equal(t, price-limit, viewmetrics.Read().Gauges[viewmetrics.RetainedLayerGraceBytes])
			f.now = f.now.Add(59 * time.Second)
			_, hit := c.cachedCommit(t.Context(), key)
			require.True(t, hit)
			sweep()
			require.Empty(t, l.owed)
			// A cache probe is not a switch. Expiry must also bypass the
			// normal sweep throttle, even one second after the last pass.
			f.now = f.now.Add(time.Second)
			sweep()
			require.Equal(t, map[int64]struct{}{old: {}}, l.owed)
			require.Zero(t, viewmetrics.Read().Gauges[viewmetrics.RetainedLayerGraceBytes])
			require.False(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
		})
	}
}

func TestRetainedBudgetGraceDoesNotOverrideOtherLimits(t *testing.T) {
	for _, mode := range []string{"cold_first", "hard_ceiling", "count", "ttl", "partial", "lookup_error"} {
		t.Run(mode, func(t *testing.T) {
			f, l, c := newCheckoutCostFixture(t)
			f.ensureRowCounters()
			t.Cleanup(func() { viewmetrics.SetGauge(viewmetrics.RetainedLayerGraceBytes, 0) })
			hot := f.keepCommit(c, 0, "displaced", 2)
			c.rememberRoutedCommit(hot)
			f.now = f.now.Add(time.Second)
			active := f.keepCommit(c, 0, "active", 2)
			f.setRoute(c.checkoutID, active, 0, store_sqlite.RouteActive)
			c.rememberRoutedCommit(active)
			price := f.indexedBytes(hot)
			limit := price - 1
			count, ttl := "0", "0"
			want := hot
			switch mode {
			case "hard_ceiling":
				limit = price*4/5 - 1
			case "ttl":
				ttl = "2s"
				f.now = f.now.Add(2 * time.Second)
			default:
				cold := f.keepCommit(c, 0, "never-routed", 1)
				switch mode {
				case "cold_first":
					want = cold // despite its more recent publication
				case "count":
					count = "1" // old LRU order, no grace
				case "partial":
					execRetainedTestSQL(t, f.store, "UPDATE generation_row_counts SET nodes=-1 WHERE view_gen=?", cold)
				case "lookup_error":
					count = "1"
					execRetainedTestSQL(t, f.store, "UPDATE generation_row_counts SET nodes='bad' WHERE view_gen=?", cold)
				}
			}
			isolateRetainedBudgetEnv(t, ttl, count, fmt.Sprint(limit))
			require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), l.registeredCoordinators()))
			require.Equal(t, map[int64]struct{}{want: {}}, l.owed)
			if mode == "cold_first" {
				require.EqualValues(t, 1, viewmetrics.Read().Gauges[viewmetrics.RetainedLayerGraceBytes])
			} else {
				require.Zero(t, viewmetrics.Read().Gauges[viewmetrics.RetainedLayerGraceBytes])
			}
		})
	}
}

func TestRetainedBudgetDirtyRouteGraceChargesPhysicalParent(t *testing.T) {
	f, l, c := newCheckoutCostFixture(t)
	f.ensureRowCounters()
	t.Cleanup(func() { viewmetrics.SetGauge(viewmetrics.RetainedLayerGraceBytes, 0) })
	root := f.keepCommit(c, 0, "root", 2)
	parent, _ := f.publishLayerWithRows(c.checkoutID, DirtyLayerGenerationKind, dirtyLayerID(c.checkoutID), root, "parent", 1024, 2)
	old, key := f.publishLayerWithRows(c.checkoutID, DirtyLayerGenerationKind, dirtyLayerID(c.checkoutID), parent, "old", 1024, 2)
	c.retainDirty(t.Context(), key, old)
	c.rememberRoutedDirty(old)
	active, _ := f.publishLayerWithRows(c.checkoutID, DirtyLayerGenerationKind, dirtyLayerID(c.checkoutID), root, "active", 1024, 2)
	f.setRoute(c.checkoutID, root, active, store_sqlite.RouteActive)
	c.rememberRoutedDirty(active)
	price := f.indexedBytes(parent, old)
	isolateRetainedBudgetEnv(t, "0", "0", fmt.Sprint(price-1))
	coords := l.registeredCoordinators()
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.Empty(t, l.owed)
	require.EqualValues(t, 1, viewmetrics.Read().Gauges[viewmetrics.RetainedLayerGraceBytes])
	t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", fmt.Sprint(price*4/5-1))
	require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
	require.Equal(t, map[int64]struct{}{old: {}}, l.owed)
}
