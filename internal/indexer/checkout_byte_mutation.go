package indexer

import (
	"context"
	"fmt"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// ErrCheckoutMutationRouteRetired reports that the selected checkout's catalog
// route is retired and has no live coordinator to admit physical edits.
var ErrCheckoutMutationRouteRetired = fmt.Errorf("%w: checkout route is retired", ErrCheckoutMutationStale)

func physicalCheckoutEligible(checkout store_sqlite.Checkout, root, incarnation string) bool {
	return checkout.Incarnation == incarnation &&
		checkout.State == store_sqlite.CheckoutStateReady &&
		checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic &&
		checkout.DesiredMode == store_sqlite.CheckoutModeAutomatic &&
		checkout.ActiveIntentTransitionID == "" &&
		checkout.UnavailableSince == 0 &&
		checkout.RemovalDetectedAt == 0 &&
		sameMutationRoot(checkout.RootPath, root)
}

// BeginCheckoutPhysicalMutation establishes physical write authority for a
// single-file byte edit (edit_file / write_file) on a live automatic checkout.
// It serializes against the checkout coordinator (fast-path TryLock when idle,
// otherwise preempting any uncommitted build attempt and holding cycleMu) and
// validates checkout identity and root availability, without requiring a
// published route, matching HEAD/base, or a whole-worktree dirty snapshot.
func (l *CheckoutLifecycle) BeginCheckoutPhysicalMutation(
	ctx context.Context, checkoutID, root, incarnation string,
) (*CheckoutMutation, error) {
	return l.beginCheckoutPhysicalMutation(ctx, checkoutID, root, incarnation, false, false)
}

func (l *CheckoutLifecycle) beginCheckoutPhysicalMutation(ctx context.Context, checkoutID, root, incarnation string, batch, recovery bool) (*CheckoutMutation, error) {
	if l == nil || l.catalog == nil || checkoutID == "" || root == "" || incarnation == "" {
		return nil, fmt.Errorf("%w: exact checkout identity and root are required", ErrCheckoutMutationStale)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	initialCheckout, present, err := l.catalog.GetCheckout(ctx, checkoutID)
	if err != nil {
		return nil, err
	}
	if !present || !physicalCheckoutEligible(initialCheckout, root, incarnation) {
		return nil, fmt.Errorf("%w: checkout identity or availability changed", ErrCheckoutMutationStale)
	}
	initialRoute, found, err := l.catalog.GetCheckoutRoute(ctx, checkoutID)
	if err != nil {
		return nil, err
	}
	if found && initialRoute.State == store_sqlite.RouteRetired {
		return nil, ErrCheckoutMutationRouteRetired
	}
	rootInfo, err := checkoutRootFileInfo(initialCheckout.RootPath)
	if err != nil || !rootInfo.IsDir() {
		return nil, fmt.Errorf("%w: checkout root is unavailable", ErrCheckoutMutationStale)
	}
	stored, hasEvidence, err := l.catalog.GetCheckoutPathEvidence(ctx, checkoutID)
	if err != nil {
		return nil, err
	}
	if hasEvidence && stored.RootPathIdentity != "" {
		ev := gitstate.SamplePathEvidence(initialCheckout.RootPath)
		if !ev.RootExists || (ev.RootIdentity != "" && ev.RootIdentity != stored.RootPathIdentity) {
			return nil, fmt.Errorf("%w: checkout root was replaced", ErrCheckoutMutationStale)
		}
	}

	var c *CheckoutCoordinator
	if batch {
		// A continuation must not wait for a coordinator that is still starting.
		// A new batch does, like a single-file edit: it can be the first use of
		// a dormant checkout.
		if !recovery {
			if ready, closing := l.awaitMutationCoordinator(ctx, checkoutID); ready == nil && !closing {
				return nil, fmt.Errorf("%w: checkout coordinator is not available; retry after activation", ErrCheckoutMutationBusy)
			}
		}
		c, err = l.checkoutRefreshCoordinator(checkoutID, root)
		if err != nil {
			return nil, err
		}
	} else {
		var closing bool
		c, closing = l.awaitMutationCoordinator(ctx, checkoutID)
		if c == nil || closing || !sameMutationRoot(c.root, root) {
			return nil, fmt.Errorf("%w: checkout coordinator is not available; retry after activation", ErrCheckoutMutationStale)
		}
	}
	if !c.admitSourceMutation() {
		if batch {
			return nil, ErrCheckoutRefreshStopped
		}
		return nil, fmt.Errorf("%w: checkout coordinator is closing", ErrCheckoutMutationStale)
	}
	admitted := true
	var receipt *OutputMutationReceipt
	defer func() {
		if admitted {
			if receipt != nil {
				receipt.Abandon()
			}
			c.releaseSourceMutation()
		}
	}()

	waitCtx, cancel := checkoutMutationContext(ctx, c.lifetimeContext())
	defer cancel()

	idle, attemptDone := c.acquirePhysicalDemand()
	demandHeld := !idle
	cycleOwned := idle
	defer func() {
		var remaining int
		if demandHeld {
			remaining = c.decrementByteDemand()
		}
		if cycleOwned {
			c.cycleMu.Unlock()
		}
		if demandHeld && remaining == 0 {
			c.wakeAfterPhysicalDemand(false)
		}
	}()
	if !idle {
		if attemptDone != nil {
			var overdue <-chan struct{}
			if !batch { // the recovery of a refused batch would end as a conflict
				overdue = c.overdueCommitBuild()
			}
			select {
			case <-attemptDone:
			case <-overdue:
				err := fmt.Errorf("%w: checkout HEAD changed; its commit is still being indexed", ErrCheckoutMutationStale)
				return nil, l.captureMutationRefusalError(
					&checkoutMutationObservedRouteError{err: err, route: initialRoute},
					l.mutationRefusalWitness(initialCheckout, initialRoute.RouteEpoch))
			case <-waitCtx.Done():
				return nil, checkoutMutationAdmissionError(waitCtx, "physical mutation attempt drain", waitCtx.Err())
			}
		}
		if err := acquireCycleLock(waitCtx, c); err != nil {
			return nil, checkoutMutationAdmissionError(waitCtx, "checkout cycle lock", err)
		}
		cycleOwned = true
	}
	StampPublicationPhase(ctx, PublicationMutationLocked)

	checkout, present, err := c.catalog.GetCheckout(waitCtx, checkoutID)
	if err != nil {
		return nil, err
	}
	if !present || checkout.Incarnation != incarnation || !sameMutationRoot(checkout.RootPath, root) {
		return nil, fmt.Errorf("%w: checkout identity changed", ErrCheckoutMutationStale)
	}
	m := &CheckoutMutation{
		coordinator:    c,
		checkout:       checkout,
		rootInfo:       rootInfo,
		physicalOnly:   true,
		byteDemandHeld: demandHeld,
	}
	if err := m.validateCheckout(waitCtx); err != nil {
		return nil, err
	}
	route, found, err := c.catalog.GetCheckoutRoute(waitCtx, checkoutID)
	if err != nil {
		return nil, err
	}
	if found && route.State == store_sqlite.RouteRetired {
		return nil, ErrCheckoutMutationRouteRetired
	}
	if found && route.State == store_sqlite.RouteActive && route.DirtyGenerationID > 0 {
		m.route = route
		receipt, err = lifecycleOutputAuthority(l).Begin(waitCtx, OutputEntryCheckoutSourceMutation, OutputMutationTarget{
			Kind:        OutputGenerationCheckout,
			OwnerKey:    "checkout:" + checkoutID,
			CheckoutID:  checkoutID,
			Incarnation: incarnation,
			Generation:  route.DirtyGenerationID,
		})
		if err != nil {
			return nil, err
		}
		m.receipt = receipt
	}

	StampPublicationPhase(ctx, PublicationMutationAdmitted)
	l.clearMutationRefusalOnAdmission(l.mutationRefusalWitness(checkout, m.route.RouteEpoch), m)
	admitted, demandHeld, cycleOwned = false, false, false
	return m, nil
}
