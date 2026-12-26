package indexer

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

const dedicatedReleaseRetry = 30 * time.Second

// A release is metadata work, not a payload ID. Scan on a removal hint and
// periodically for lost notifications, not on every quantum of a long drain.
type dedicatedBaseReleaseScan struct {
	requested atomic.Bool
	// Protected by retirementSweepMu. Rotate past busy graphs between turns.
	after string
	next  time.Time
}

func (l *CheckoutLifecycle) requestDedicatedReleaseScan() {
	if !l.baseRelease.requested.Swap(true) {
		notifyDeferredRetirementWork()
	}
}

func (l *CheckoutLifecycle) nextDedicatedRelease(ctx context.Context, synchronous bool) (*store_sqlite.DedicatedBaseRelease, error) {
	scan := &l.baseRelease
	now := l.clock()
	// A deadline more than one retry ahead belongs to a clock that moved
	// backwards. Let discovery rebase the persisted idle start as well.
	wait := scan.next.Sub(now)
	if !scan.requested.Swap(false) && !synchronous && wait > 0 && wait <= dedicatedReleaseRetry {
		return nil, nil
	}
	if l.store == nil || l.DedicatedBasePublisherRuntime() == nil {
		return nil, nil
	}
	grace := l.idleSettings().baseReleaseAfter()
	if grace <= 0 {
		return nil, nil
	}
	catalog := l.store.WithReadContext(graph.WithBackgroundReadPool(ctx)).Catalog()
	candidate, found, err := catalog.NextUnusedDedicatedBase(ctx, scan.after, now, grace)
	if err == nil && !found && scan.after != "" {
		// A new removal can lie behind the cursor. Wrap once, not on every
		// notification: a busy graph must not hide another eligible graph.
		scan.after = ""
		candidate, found, err = catalog.NextUnusedDedicatedBase(ctx, "", now, grace)
	}
	if err != nil || !found {
		scan.next = now.Add(dedicatedReleaseRetry)
		return nil, err
	}
	// Never detach on the startup sweep that precedes family reconciliation.
	l.admitMu.Lock()
	inventoried := l.initialInventoryTaken[candidate.Graph.FamilyID]
	l.admitMu.Unlock()
	if !inventoried {
		scan.after = candidate.Graph.GraphID
		return nil, nil
	}
	return &candidate, nil
}

func (l *CheckoutLifecycle) sweepUnusedDedicatedBase(ctx context.Context) error {
	l.lockExplicitRetirementSweep()
	defer l.retirementSweepMu.Unlock()
	candidate, err := l.nextDedicatedRelease(ctx, true)
	if err != nil || candidate == nil {
		return err
	}
	_, err = l.releaseDedicatedBase(ctx, *candidate)
	return err
}

// A malformed chain must not stop unrelated payload deletion or put the
// worker on exponential backoff. Rotate past it and retry on the next scan.
func (l *CheckoutLifecycle) noteDedicatedReleaseError(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	l.baseRelease.next = l.clock().Add(dedicatedReleaseRetry)
	l.logger.Warn("checkout lifecycle: dedicated base release deferred",
		zap.String("after_graph", l.baseRelease.after), zap.Error(err))
}

// Only a committed timer or detachment warrants another prompt discovery.
// A busy publisher, a lost guard or a release error is not retirement debt.
func (l *CheckoutLifecycle) tryDedicatedRelease(ctx context.Context, candidate store_sqlite.DedicatedBaseRelease) bool {
	changed, err := l.releaseDedicatedBase(ctx, candidate)
	l.noteDedicatedReleaseError(ctx, err)
	return changed
}

// Called under retirementSweepMu and, for the daemon, the retirement permit.
// A publisher drops the observation gate while building, but it stays admitted
// on the owner for the entire attempt. Exclude both phases without closing the
// owner (a returning consumer must be able to publish immediately).
func (l *CheckoutLifecycle) releaseDedicatedBase(ctx context.Context, candidate store_sqlite.DedicatedBaseRelease) (bool, error) {
	g := candidate.Graph
	l.baseRelease.after = g.GraphID
	l.baseRelease.next = l.clock().Add(dedicatedReleaseRetry)
	r, ok := l.DedicatedBasePublisherRuntime().(*DedicatedBaseRuntime)
	if !ok || r == nil || r.dedicatedBaseRuntime == nil || r.store != l.store {
		return false, nil
	}
	leave, state, err := r.admitOwnerState(ctx, g.GraphID, candidate.Publication.Desire.Authority.Owner, nil)
	if errors.Is(err, errDedicatedBaseRuntimeClosed) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer leave()
	unlock, err := r.acquireObservation(ctx, g.GraphID, state)
	if err != nil || unlock == nil {
		return false, err
	}
	defer unlock()
	claim := candidate.Publication.Claim
	if l.store.PayloadBuildFlightActive(g.ActiveGenerationID) || l.store.PayloadBuildFlightActive(claim.GenerationID) {
		return false, nil
	}
	outcome, err := l.catalog.ReleaseUnusedDedicatedBase(ctx, candidate)
	if err != nil || outcome == store_sqlite.DedicatedBaseUnchanged {
		return false, err
	}
	l.baseRelease.next = time.Time{}
	if outcome == store_sqlite.DedicatedBaseIdleStarted {
		return true, nil
	}
	if g.ActiveGenerationID > 0 {
		if g.IsPrimaryBase {
			l.buildGate().ResetFamilyReadiness(g.FamilyID)
		}
		viewmetrics.Count(viewmetrics.GenerationSupersededTotal, viewmetrics.OwnerCheckout)
		l.oweRetirement(g.ActiveGenerationID)
	}
	if candidate.Publication.AttemptState == "building" || candidate.Publication.AttemptState == "ready" {
		l.oweRetirement(claim.GenerationID)
	}
	return true, nil
}
