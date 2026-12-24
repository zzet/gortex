//go:build !gortex_indexer_sharded || gortex_indexer_shard2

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
			old, key := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), 0, "old", 1024, 4)
			c.retainCommit(t.Context(), key, old)
			c.rememberRoutedCommit(old)
			f.now = f.now.Add(time.Hour) // age of the route is not age of displacement
			active := f.keepCommit(c, 0, "active", 2)
			f.setRoute(c.checkoutID, active, 0, store_sqlite.RouteActive)
			if source == "coordinator" {
				c.rememberRoutedCommit(active)
			}
			price := f.indexedBytes(old)
			limit := price * 4 / 5 // four rows cost a multiple of 5, so price fits exactly at the ceiling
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

func TestRetainedBudgetRouteFlappingRespectsAggregateGrace(t *testing.T) {
	for _, end := range []string{"expiry", "one byte less", "partial"} {
		t.Run(end, func(t *testing.T) {
			f, l, first := newCheckoutCostFixture(t)
			f.ensureRowCounters()
			t.Cleanup(func() { viewmetrics.SetGauge(viewmetrics.RetainedLayerGraceBytes, 0) })
			second := f.newCoordinator("second", l.buildGate(), func() time.Time { return f.now })
			second.familyID = f.familyID
			l.coordinators[second.checkoutID] = second
			coords := []*CheckoutCoordinator{first, second}
			// Each branch has two independent consumers of one uncached
			// parent. Only the displaced branch belongs to the byte budget.
			var parents [2]int64
			var tips [2][2]retainedCommitLayer
			for branch, name := range []string{"A", "B"} {
				parents[branch], _ = f.publishLayerWithRows(first.checkoutID, CommitLayerGenerationKind, commitLayerID(first.checkoutID), 0, "base-"+name, 1024, 4)
				for i, c := range coords {
					id, key := f.publishLayerWithRows(c.checkoutID, CommitLayerGenerationKind, commitLayerID(c.checkoutID), parents[branch], c.checkoutID+name, 1024, 4)
					c.retainCommit(t.Context(), key, id)
					tips[branch][i] = retainedCommitLayer{generationID: id, key: key}
				}
			}
			for i, c := range coords {
				f.routeTraceCommit(c, tips[0][i].generationID)
			}
			cost := f.indexedBytes(parents[0], tips[0][0].generationID, tips[0][1].generationID)
			limit := cost * 4 / 5
			isolateRetainedBudgetEnv(t, "0", "0", fmt.Sprint(limit))
			sweep := func() {
				t.Helper()
				require.True(t, l.evictRetainedCoordinatorLayers(t.Context(), coords))
			}
			grace := func() int64 { return viewmetrics.Read().Gauges[viewmetrics.RetainedLayerGraceBytes] }
			cycles := 2
			if end == "expiry" {
				cycles = 100
			}
			for turn := range 2 * cycles {
				var cold int64
				f.now = f.now.Add(15 * time.Second)
				old, active := turn%2, 1-turn%2
				for i, c := range coords {
					next := tips[active][i]
					id, hit := c.cachedCommit(t.Context(), next.key)
					require.True(t, hit, "rebuild at switch %d", turn)
					require.Equal(t, next.generationID, id)
					f.routeTraceCommit(c, id)
				}
				if turn == cycles {
					// A more recently built but never routed layer must
					// not displace a hot branch or enlarge its allowance.
					cold = f.keepCommit(first, 0, "cold", 1)
				}
				sweep()
				if cold != 0 {
					require.Contains(t, l.owed, cold)
				}
				held := l.coordinatorRetainedSet(coords)
				for _, tip := range tips[active] {
					delete(held, tip.generationID)
				}
				require.Len(t, held, 2)
				ids := []int64{parents[old]}
				for id := range held {
					ids = append(ids, id)
				}
				actual := f.indexedBytes(ids...)
				require.Equal(t, limit+limit/4, actual, "switch %d", turn)
				require.Equal(t, actual-limit, grace())
			}
			// A is routed again. Both B tips are individually below the
			// target, so checking each in isolation would miss the excess.
			var unknown int64
			switch end {
			case "expiry":
				f.now = f.now.Add(59 * time.Second)
				sweep()
				require.Equal(t, cost-limit, grace())
				f.now = f.now.Add(time.Second)
			case "one byte less":
				limit--
				t.Setenv("GORTEX_RETAINED_LAYERS_MAX_BYTES", fmt.Sprint(limit))
			case "partial":
				unknown = f.keepCommit(first, 0, "unknown", 1)
				execRetainedTestSQL(t, f.store, "UPDATE generation_row_counts SET nodes=-1 WHERE view_gen=?", unknown)
			}
			sweep()
			if unknown != 0 {
				require.True(t, first.holdsRetainedOrRouted(unknown))
			}
			require.Zero(t, grace())
			require.False(t, first.holdsRetainedOrRouted(tips[1][0].generationID))
			require.True(t, second.holdsRetainedOrRouted(tips[1][1].generationID))
			require.LessOrEqual(t, f.indexedBytes(parents[1], tips[1][1].generationID), limit)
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
