package indexer

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A checkout's route and the commit layer or primary base under it publish
// separately: right after startup the base can land a few hundred
// milliseconds after the route. An edit selected in that gap is refused as a
// moved route, and an immediate reselection (or a refresh that ran before
// the base landed) still sees the gap. checkoutRouteSettleWait bounds how long
// the edit's last retry waits for a coherent route instead.
const (
	checkoutRouteSettleWait = 2 * time.Second
	checkoutRouteSettlePoll = 25 * time.Millisecond
)

// AwaitCheckoutRouteSettled waits, bounded by ctx and checkoutRouteSettleWait,
// until the checkout's active route would pass admission's catalog checks:
// both layers servable and the commit layer built over the current primary
// base. It reports whether that happened. It takes no lock and admits
// nothing; the caller selects its view again and admits as usual.
func (l *CheckoutLifecycle) AwaitCheckoutRouteSettled(ctx context.Context, checkoutID string) bool {
	if l == nil || checkoutID == "" {
		return false
	}
	l.coordMu.Lock()
	c := l.coordinators[checkoutID]
	l.coordMu.Unlock()
	if c == nil || c.catalog == nil {
		return false
	}
	return awaitRouteSettled(ctx, checkoutRouteSettleWait, checkoutRouteSettlePoll, c.routeAdmissible)
}

// awaitRouteSettled polls settled until it holds, the bound passes or ctx
// ends. It checks once before the first tick.
func awaitRouteSettled(ctx context.Context, bound, poll time.Duration, settled func(context.Context) bool) bool {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if settled(ctx) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// routeAdmissible is admission's catalog half without the cycle lock: the
// active route names both layers and checkRouteLayers accepts them.
func (c *CheckoutCoordinator) routeAdmissible(ctx context.Context) bool {
	route, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil || !found || route.State != store_sqlite.RouteActive || route.CommitGenerationID <= 0 || route.DirtyGenerationID <= 0 {
		return false
	}
	_, err = c.checkRouteLayers(ctx, route)
	return err == nil
}
