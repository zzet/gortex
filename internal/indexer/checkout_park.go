package indexer

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Parking a checkout's coordinator.
//
// A parked checkout keeps everything that makes coming back cheap and gives up
// only what an idle checkout does not need. Its build loop and file watcher
// stop and the coordinator leaves the registry; its route stays exactly as it
// was, so reads keep being served from the routed layers; its reuse caches
// (the retained commit and working-tree layers and the routed hints) move into
// a record the lifecycle owns; its language servers keep running until the
// router's own idle reaper takes them; and its text searcher stays in its
// restart slot (checkout_text_restart.go).
//
// A parked record is consumed exactly once, under coordMu:
//
//   - claimed by the next coordinator built for the same incarnation, which
//     starts with the caches seeded, so an unchanged tree builds nothing; or
//   - drained by any teardown of the checkout — release, untrack, promotion,
//     a primary change, a repository close — which owes every generation it
//     held to the retirement sweep and stops the language servers, exactly as
//     stopping a live coordinator does.
//
// Per checkout, at most one of a registered coordinator, a park in progress
// (parking) and a parked record exists at a time.
//
// The idle rule (checkout_idle_release.go) decides when a coordinator parks.
// It runs on the park loop below, the one goroutine that owns park decisions.

// parkedCoordinatorLayers is what a parked coordinator hands its successor.
type parkedCoordinatorLayers struct {
	retained      []retainedCommitLayer
	retainedDirty []retainedDirtyLayer
	retainedMeta  map[int64]retainedLayerMeta
	routedCommit  int64
	routedDirty   int64
}

// generations lists every generation the layers hold, for a drain to owe.
func (p *parkedCoordinatorLayers) generations() []int64 {
	if p == nil {
		return nil
	}
	out := make([]int64, 0, len(p.retained)+len(p.retainedDirty)+2)
	for _, entry := range p.retained {
		out = append(out, entry.generationID)
	}
	for _, entry := range p.retainedDirty {
		out = append(out, entry.generationID)
	}
	return append(out, p.routedCommit, p.routedDirty)
}

func (p *parkedCoordinatorLayers) withinRetainedTTL(id int64, now time.Time, ttl time.Duration) bool {
	if ttl <= 0 {
		return true
	}
	meta, known := p.retainedMeta[id]
	return !known || meta.lastUsedAt.IsZero() || now.Sub(meta.lastUsedAt) <= ttl
}

func (p *parkedCoordinatorLayers) retainsCached(generationID int64, now time.Time, ttl time.Duration) bool {
	if p == nil || generationID <= 0 {
		return false
	}
	for _, entry := range p.retained {
		if entry.generationID == generationID && p.withinRetainedTTL(entry.generationID, now, ttl) {
			return true
		}
	}
	for _, entry := range p.retainedDirty {
		if entry.generationID == generationID && p.withinRetainedTTL(entry.generationID, now, ttl) {
			return true
		}
	}
	return false
}

// protected lists the generations the retirement sweep must not discover
// while the layers are parked: the routed hints always, and a cached layer as
// long as a live coordinator would still keep it (the retained-layer TTL,
// checkout_retained_budget.go). An expired entry stays in the record, where a
// successor's reuse lookup validates it against the catalog before use.
func (p *parkedCoordinatorLayers) protected(now time.Time, ttl time.Duration) []int64 {
	if p == nil {
		return nil
	}
	out := make([]int64, 0, len(p.retained)+len(p.retainedDirty)+2)
	for _, entry := range p.retained {
		if p.withinRetainedTTL(entry.generationID, now, ttl) {
			out = append(out, entry.generationID)
		}
	}
	for _, entry := range p.retainedDirty {
		if p.withinRetainedTTL(entry.generationID, now, ttl) {
			out = append(out, entry.generationID)
		}
	}
	return append(out, p.routedCommit, p.routedDirty)
}

// parkedCheckout is one parked checkout's record.
type parkedCheckout struct {
	incarnation string
	root        string
	repoPrefix  string
	parkedAt    time.Time
	layers      parkedCoordinatorLayers
}

// parkingCheckout marks a park in progress: the coordinator has left the
// registry and is closing. A use or a teardown that arrives meanwhile is
// recorded here and honoured when the park finishes.
type parkingCheckout struct {
	incarnation string
	repoPrefix  string
	used        bool
	drained     bool
}

// parkBusyLocked reports whether a registered coordinator must not be parked
// now: an activation is building for it, a park of it is already in
// progress, a chain fold of it holds the build lane, or it has work in hand
// (capBusy: a wake, cycle, text build, edit or refresh). Callers hold coordMu;
// it only try-locks the coordinator's locks and never waits on one.
func (l *CheckoutLifecycle) parkBusyLocked(checkoutID string, coordinator *CheckoutCoordinator) bool {
	if _, activating := l.coordinatorActivating[checkoutID]; activating {
		return true
	}
	if _, parking := l.parking[checkoutID]; parking {
		return true
	}
	return coordinator.compactionInFlight() || coordinator.capBusy() != ""
}

// checkoutParked reports whether a checkout is parked or being parked.
func (l *CheckoutLifecycle) checkoutParked(checkoutID string) bool {
	if l == nil || checkoutID == "" {
		return false
	}
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	if _, parked := l.parked[checkoutID]; parked {
		return true
	}
	_, parking := l.parking[checkoutID]
	return parking
}

// checkoutLastUse is the in-memory time of a checkout's last use, stamped by
// every NoteCheckoutUse and ActivateCheckout. The persisted copy may lag it.
func (l *CheckoutLifecycle) checkoutLastUse(checkoutID string) time.Time {
	if l == nil {
		return time.Time{}
	}
	return l.idle.used(checkoutID)
}

// parkCoordinator parks the checkout's coordinator if the registry still names
// expected and it is not busy. It reports whether the park was committed; from
// then on checkoutParked is true. ctx bounds only how long the caller waits for
// the coordinator to close: a park that outlives it still completes, on a
// goroutine Close joins. The route row is never touched.
func (l *CheckoutLifecycle) parkCoordinator(ctx context.Context, checkoutID string, expected *CheckoutCoordinator, reason string) bool {
	if l == nil || l.catalog == nil || checkoutID == "" || expected == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkout, found, err := l.catalog.GetCheckout(ctx, checkoutID)
	if err != nil || !found {
		return false
	}
	l.coordMu.Lock()
	if l.coordinatorClosing || l.coordinators[checkoutID] != expected || l.parkBusyLocked(checkoutID, expected) {
		l.coordMu.Unlock()
		return false
	}
	// The searcher snapshot is kept, as a replacement keeps it: the next
	// coordinator of this incarnation adopts it when the route is unchanged.
	var restart *checkoutTextRestart
	if slot := l.textRestarts[checkoutID]; slot != nil && slot.actor == expected {
		restart = slot
	}
	delete(l.coordinators, checkoutID)
	delete(l.coordinatorHeads, checkoutID)
	viewmetrics.SetGauge(viewmetrics.Coordinators, int64(len(l.coordinators)))
	if l.parking == nil {
		l.parking = map[string]*parkingCheckout{}
	}
	entry := &parkingCheckout{incarnation: checkout.Incarnation, repoPrefix: expected.repoPrefix}
	l.parking[checkoutID] = entry
	// Added under coordMu, as coordinatorStartWG is, so Close's Wait (after
	// Cancel set coordinatorClosing under the same lock) cannot miss it.
	l.parkWG.Add(1)
	l.coordMu.Unlock()

	l.clearCoordinatorStartFailure(checkoutID)
	l.forgetMutationRefusal(checkoutID)
	viewmetrics.Count(viewmetrics.CoordinatorParksTotal, reason)
	lastUseAge := time.Duration(0)
	if used := l.checkoutLastUse(checkoutID); !used.IsZero() {
		lastUseAge = l.clock().Sub(used)
	}
	l.logger.Info("checkout lifecycle: parking a checkout's coordinator",
		zap.String("checkout", checkoutID), zap.String("reason", reason), zap.Duration("last_use_age", lastUseAge))

	done := make(chan struct{})
	go func() {
		defer l.parkWG.Done()
		defer close(done)
		l.finishPark(checkoutID, checkout.Incarnation, expected, entry, restart)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return true
}

// finishPark closes the parked coordinator, takes its reuse caches and
// installs the parked record — unless a teardown, a new coordinator or
// shutdown arrived while it closed, in which case the caches go to the sweep.
func (l *CheckoutLifecycle) finishPark(
	checkoutID, incarnation string, coordinator *CheckoutCoordinator,
	entry *parkingCheckout, restart *checkoutTextRestart,
) {
	err := coordinator.Close()
	if restart != nil {
		l.finishCheckoutTextStop(checkoutID, restart, err == nil)
	}
	layers, backlog := coordinator.takeParkedLayers()
	// No loop is left to retry a refused offer.
	l.oweRetirement(backlog...)
	if hook := l.parkBarrier; hook != nil {
		hook()
	}
	record := &parkedCheckout{
		incarnation: incarnation, root: coordinator.root, repoPrefix: coordinator.repoPrefix,
		parkedAt: l.clock(), layers: layers,
	}
	l.coordMu.Lock()
	if l.parking[checkoutID] == entry {
		delete(l.parking, checkoutID)
	}
	_, replaced := l.coordinators[checkoutID]
	_, already := l.parked[checkoutID]
	install := !entry.drained && !l.coordinatorClosing && !replaced && !already
	if install {
		if l.parked == nil {
			l.parked = map[string]*parkedCheckout{}
		}
		l.parked[checkoutID] = record
		viewmetrics.SetGauge(viewmetrics.CheckoutsParked, int64(len(l.parked)))
	}
	used := entry.used
	l.coordMu.Unlock()
	if !install {
		l.oweRetirement(layers.generations()...)
		if entry.drained {
			l.stopCheckoutWorkspaces(coordinator.root)
		}
		return
	}
	if used {
		l.ActivateCheckout(checkoutID, "parked checkout used while parking")
	}
}

// claimParkedCheckout hands the next coordinator of checkout its parked
// caches and forgets the record. A record of another incarnation or root is
// drained instead: its caches describe a checkout that no longer exists.
func (l *CheckoutLifecycle) claimParkedCheckout(checkout store_sqlite.Checkout) *parkedCoordinatorLayers {
	if l == nil {
		return nil
	}
	l.coordMu.Lock()
	record := l.parked[checkout.CheckoutID]
	if record != nil {
		delete(l.parked, checkout.CheckoutID)
		viewmetrics.SetGauge(viewmetrics.CheckoutsParked, int64(len(l.parked)))
	}
	l.coordMu.Unlock()
	if record == nil {
		return nil
	}
	if record.incarnation != checkout.Incarnation || record.root != checkout.RootPath {
		l.drainParkedCheckout(record)
		return nil
	}
	return &record.layers
}

// detachParkedLocked takes a checkout's parked record for a teardown and marks
// a park in progress as drained. An incarnation, when known, fences a
// teardown of an older identity. Callers hold coordMu.
func (l *CheckoutLifecycle) detachParkedLocked(checkoutID, incarnation string) *parkedCheckout {
	if entry := l.parking[checkoutID]; entry != nil && (incarnation == "" || entry.incarnation == incarnation) {
		entry.drained = true
	}
	record := l.parked[checkoutID]
	if record == nil || (incarnation != "" && record.incarnation != incarnation) {
		return nil
	}
	delete(l.parked, checkoutID)
	viewmetrics.SetGauge(viewmetrics.CheckoutsParked, int64(len(l.parked)))
	return record
}

// detachParkedForPrefixLocked is detachParkedLocked for every checkout served
// from one repository. Callers hold coordMu.
func (l *CheckoutLifecycle) detachParkedForPrefixLocked(prefix string) []*parkedCheckout {
	for _, entry := range l.parking {
		if entry.repoPrefix == prefix {
			entry.drained = true
		}
	}
	var out []*parkedCheckout
	for checkoutID, record := range l.parked {
		if record.repoPrefix == prefix {
			out = append(out, record)
			delete(l.parked, checkoutID)
		}
	}
	if len(out) > 0 {
		viewmetrics.SetGauge(viewmetrics.CheckoutsParked, int64(len(l.parked)))
	}
	return out
}

// drainParkedCheckout gives a detached record's generations to the sweep and
// stops its language servers, as stopping its coordinator would have.
func (l *CheckoutLifecycle) drainParkedCheckout(record *parkedCheckout) {
	if record == nil {
		return
	}
	l.oweRetirement(record.layers.generations()...)
	l.stopCheckoutWorkspaces(record.root)
}

// addParkedRetained adds what parked records keep to the retirement sweep's
// retained set (see parkedCoordinatorLayers.protected).
func (l *CheckoutLifecycle) addParkedRetained(retained map[int64]struct{}, now time.Time) map[int64]struct{} {
	if l == nil {
		return retained
	}
	ttl := retainedLayerTTL()
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	for _, record := range l.parked {
		for _, generationID := range record.layers.protected(now, ttl) {
			if generationID <= 0 {
				continue
			}
			if retained == nil {
				retained = map[int64]struct{}{}
			}
			retained[generationID] = struct{}{}
		}
	}
	return retained
}

// anyParkedCheckoutRetains reports whether any parked checkout holds
// generationID in a TTL-valid reuse cache or, when allowRouted is true, in its
// routed slot hints.
func (l *CheckoutLifecycle) anyParkedCheckoutRetains(generationID int64, now time.Time, allowRouted bool) bool {
	if l == nil || generationID <= 0 {
		return false
	}
	ttl := retainedLayerTTL()
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	for _, record := range l.parked {
		if allowRouted && (record.layers.routedCommit == generationID || record.layers.routedDirty == generationID) {
			return true
		}
		if record.layers.retainsCached(generationID, now, ttl) {
			return true
		}
	}
	return false
}

// The park loop.
//
// One lifecycle-owned goroutine owns park decisions. It wakes on its ticker
// (the idle scan's cadence), on its wake channel, and on stop. Each pass runs
// the idle rule; a rule added later (a cap on live coordinators, woken through
// the wake channel) joins the same pass rather than starting a loop of its own.

type parkLoop struct {
	mu      sync.Mutex
	stop    chan struct{}
	wake    chan struct{}
	done    chan struct{}
	stopped bool
}

// startParkLoop starts the loop once. NewCheckoutLifecycle calls it when the
// configuration enables idle work.
func (l *CheckoutLifecycle) startParkLoop() {
	l.parker.mu.Lock()
	defer l.parker.mu.Unlock()
	if l.parker.done != nil || l.parker.stopped {
		return
	}
	l.parker.stop = make(chan struct{})
	l.parker.wake = make(chan struct{}, 1)
	l.parker.done = make(chan struct{})
	go l.runParkLoop(l.parker.stop, l.parker.wake, l.parker.done)
}

// stopParkLoop stops the loop permanently; Cancel calls it.
func (l *CheckoutLifecycle) stopParkLoop() {
	l.parker.mu.Lock()
	defer l.parker.mu.Unlock()
	if l.parker.stopped {
		return
	}
	l.parker.stopped = true
	if l.parker.stop != nil {
		close(l.parker.stop)
	}
}

// joinParkLoop waits for a stopped loop's last pass; Close calls it.
func (l *CheckoutLifecycle) joinParkLoop() {
	l.parker.mu.Lock()
	done := l.parker.done
	l.parker.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (l *CheckoutLifecycle) runParkLoop(stop, wake <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	base := l.transitionCtx
	if base == nil {
		base = context.Background()
	}
	for {
		timer := time.NewTimer(l.parkLoopEvery())
		select {
		case <-stop:
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
		ctx, cancel := context.WithCancel(base)
		l.parkPass(ctx)
		cancel()
	}
}

// parkPass is one pass of the park loop: the idle rule, then the
// live-coordinator cap and the checkout searcher limits
// (checkout_coordinator_cap.go).
func (l *CheckoutLifecycle) parkPass(ctx context.Context) {
	if _, err := l.ReleaseIdleCheckouts(ctx); err != nil && ctx.Err() == nil {
		l.logger.Debug("checkout lifecycle: idle pass failed", zap.Error(err))
	}
	l.capRules(ctx)
}
