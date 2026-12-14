package indexer

import (
	"context"
	"os"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search/trigram"
)

type checkoutTextOwner struct {
	incarnation  string
	primary      graphview.RepositoryOwner
	primaryEpoch int64
	root         os.FileInfo
}

func (o checkoutTextOwner) matches(other checkoutTextOwner) bool {
	return o.incarnation != "" && o.incarnation == other.incarnation &&
		o.primary == other.primary && o.primaryEpoch == other.primaryEpoch &&
		o.root != nil && other.root != nil && os.SameFile(o.root, other.root)
}

// Only completed serving data crosses the coordinator boundary.
type checkoutTextSnapshot struct {
	index       *trigram.Searcher
	key         string
	route       store_sqlite.CheckoutRoute
	corpus      textCorpusSet
	manifest    resolvedManifest
	hasManifest bool
	configHash  string
	// usedAt is the searcher's last search when its coordinator stopped
	// (unix nanoseconds), so the searcher limits can age a parked snapshot.
	usedAt int64
}

// The lifecycle binds this slot while the exact actor is registered. Its
// exiting loop can record a snapshot before done closes. The lifecycle clears
// actor under coordMu only after joining that same actor, making it claimable.
type checkoutTextRestart struct {
	owner    checkoutTextOwner
	actor    *CheckoutCoordinator
	snapshot atomic.Pointer[checkoutTextSnapshot]
}

// installCheckoutTextRestartLocked attaches capture eligibility before the
// coordinator becomes selectable. A starting actor that cannot own this
// checkout leaves the ordinary cold path available.
func (l *CheckoutLifecycle) installCheckoutTextRestartLocked(id string, coordinator *CheckoutCoordinator) {
	var incoming *checkoutTextSnapshot
	previous := l.textRestarts[id]
	if previous != nil && previous.actor == nil && previous.owner.matches(coordinator.textOwner) {
		incoming = previous.snapshot.Swap(nil)
	}
	l.revokeCheckoutTextRestartLocked(id)
	owner := coordinator.textOwner
	if l.coordinatorClosing || owner.incarnation == "" || owner.root == nil {
		return
	}
	if l.textRestarts == nil {
		l.textRestarts = make(map[string]*checkoutTextRestart)
	}
	restart := &checkoutTextRestart{owner: owner, actor: coordinator}
	l.textRestarts[id] = restart
	coordinator.textIncoming.Store(incoming)
	coordinator.textDestination.Store(restart)
	if coordinator.lifetimeContext().Err() != nil {
		l.revokeCheckoutTextRestartLocked(id)
	}
}

func (l *CheckoutLifecycle) finishCheckoutTextStop(id string, restart *checkoutTextRestart, joined bool) {
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	if l.textRestarts[id] != restart {
		return
	}
	if !joined || restart.snapshot.Load() == nil {
		l.revokeCheckoutTextRestartLocked(id)
		return
	}
	restart.actor = nil
}

// The registry lock fences removal against later claims or actor registration.
// An exit already writing its old slot cannot put it back in the registry.
func (l *CheckoutLifecycle) revokeCheckoutTextRestartLocked(id string) {
	restart := l.textRestarts[id]
	delete(l.textRestarts, id)
	if restart == nil {
		return
	}
	if restart.actor != nil {
		restart.actor.textDestination.CompareAndSwap(restart, nil)
		restart.actor.textIncoming.Store(nil)
	}
	restart.snapshot.Store(nil)
}

// parkedCheckoutTextBytes reports only snapshots waiting for a replacement.
// The approximate sizing and searcher locks stay outside coordMu.
func (l *CheckoutLifecycle) parkedCheckoutTextBytes() int64 {
	l.coordMu.Lock()
	var parked []*trigram.Searcher
	for _, restart := range l.textRestarts {
		if restart.actor == nil {
			if snapshot := restart.snapshot.Load(); snapshot != nil {
				parked = append(parked, snapshot.index)
			}
		}
	}
	l.coordMu.Unlock()

	var bytes int64
	for _, index := range parked {
		bytes += index.ApproxIndexBytes()
	}
	return bytes
}

// adoptCheckoutText runs only on a cold actor under its textMu and the
// ordinary attempt's generation lease. Failure leaves the ordinary cold path
// to use current inputs.
func (c *CheckoutCoordinator) adoptCheckoutText(ctx context.Context, route store_sqlite.CheckoutRoute, fingerprint, key string) bool {
	snapshot := c.textIncoming.Swap(nil)
	if snapshot == nil || !graphview.RouteReady(route) || snapshot.route != route ||
		fingerprint == "" || snapshot.key != key || snapshot.configHash != c.configHash {
		return false
	}
	checkout, found, err := c.catalog.GetCheckout(ctx, c.checkoutID)
	if err != nil || !found || checkout.Incarnation != c.textOwner.incarnation ||
		checkout.FamilyID != c.familyID || checkout.RootPath != c.root ||
		checkout.State != store_sqlite.CheckoutStateReady || checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
		return false
	}
	root, err := checkoutRootFileInfo(c.root)
	if err != nil || !os.SameFile(c.textOwner.root, root) {
		return false
	}
	primary, found, err := c.catalog.GetDedicatedGraph(ctx, route.GraphID)
	if err != nil || !found || !primary.IsPrimaryBase ||
		primary.FamilyID != c.familyID || primary.OwnerCheckoutID != c.textOwner.primary.CheckoutID ||
		primary.RepoPrefix != c.textOwner.primary.RepoPrefix {
		return false
	}
	current, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil || !found || current != route {
		return false
	}
	family, found, err := c.catalog.GetRepositoryFamily(ctx, c.familyID)
	if err != nil || !found || family.PrimaryEpoch != c.textOwner.primaryEpoch {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.sourceMutationsClosing || c.lifetimeContext().Err() != nil ||
		c.textDestination.Load() == nil || c.dirtyFingerprint != fingerprint ||
		c.store.AtGeneration(0).PayloadInputRevision() != snapshot.corpus.commit.baseRevision {
		return false
	}
	c.textIndex, c.textKey = snapshot.index, snapshot.key
	c.textLive.Store(true)
	state := &c.textState
	state.routed, state.commit, state.dirty, state.epoch = true, route.CommitGenerationID, route.DirtyGenerationID, route.RouteEpoch
	state.servingRoute = route
	state.corpus = snapshot.corpus
	state.manifest, state.hasManifest = snapshot.manifest, snapshot.hasManifest
	return true
}
