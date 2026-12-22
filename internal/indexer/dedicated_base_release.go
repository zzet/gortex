package indexer

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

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
	if scan.requested.Swap(false) {
		// A new removal can lie behind the cursor, including the same graph
		// just reactivated and released again.
		scan.after = ""
		scan.next = time.Time{}
	} else if !synchronous && time.Now().Before(scan.next) {
		return nil, nil
	}
	if l.store == nil || l.DedicatedBasePublisherRuntime() == nil {
		return nil, nil
	}
	catalog := l.store.WithReadContext(graph.WithBackgroundReadPool(ctx)).Catalog()
	candidate, found, err := catalog.NextUnusedDedicatedBase(ctx, scan.after)
	if err != nil {
		return nil, err
	}
	if !found {
		scan.after = ""
		scan.next = time.Now().Add(30 * time.Second)
		return nil, nil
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
	l.retirementSweepMu.Lock()
	defer l.retirementSweepMu.Unlock()
	candidate, err := l.nextDedicatedRelease(ctx, true)
	if err != nil || candidate == nil {
		return err
	}
	return l.releaseDedicatedBase(ctx, *candidate)
}

// Called under retirementSweepMu and, for the daemon, the retirement permit.
// A publisher drops the observation gate while building, but it stays admitted
// on the owner for the entire attempt. Exclude both phases without closing the
// owner (a returning consumer must be able to publish immediately).
func (l *CheckoutLifecycle) releaseDedicatedBase(ctx context.Context, candidate store_sqlite.DedicatedBaseRelease) error {
	g := candidate.Graph
	l.baseRelease.after = g.GraphID
	l.baseRelease.next = time.Time{}
	r, ok := l.DedicatedBasePublisherRuntime().(*DedicatedBaseRuntime)
	if !ok || r == nil || r.dedicatedBaseRuntime == nil || r.store != l.store || l.store.PayloadBuildFlightActive(g.ActiveGenerationID) {
		return nil
	}
	leave, state, err := r.admitOwnerState(ctx, g.GraphID, candidate.Publication.Desire.Authority.Owner, nil)
	if errors.Is(err, errDedicatedBaseRuntimeClosed) {
		return nil
	}
	if err != nil {
		return err
	}
	defer leave()
	unlock, err := r.acquireObservation(ctx, g.GraphID, state)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	released, err := l.catalog.ReleaseUnusedDedicatedBase(ctx, candidate)
	if err != nil || !released {
		return err
	}
	if g.IsPrimaryBase {
		l.buildGate().ResetFamilyReadiness(g.FamilyID)
	}
	viewmetrics.Count(viewmetrics.GenerationSupersededTotal, viewmetrics.OwnerCheckout)
	l.oweRetirement(g.ActiveGenerationID)
	return nil
}
