package indexer

import (
	"context"
	"fmt"
	"math"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/runtimeactivity"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Live linked-worktree coordinators are capped by memory.
//
// Every automatic checkout a session selects gets a coordinator, and nothing
// stopped them adding up: an agent fleet spread over eight or sixteen
// worktrees kept every one of them live long after it went quiet. The cap
// bounds how many stay live. Past it, the park loop parks the least recently
// used coordinator that is parkable. Parking stops its loop and watcher and
// leaves its route row exactly as it was, so reads keep being served from the
// published layers, and the next use reactivates it.
//
// The cap is a rule of the park loop (checkout_park.go), beside the idle
// rule. Admission never waits for room and is never refused: the activation
// that pushes the count over the cap wakes the loop, which parks a victim
// while the new coordinator is being built. When nothing is parkable, the
// daemon runs over the cap until something becomes parkable.
//
// Never parked: a checkout that served a call in the last
// coordinatorParkProtect, one whose coordinator is busy (parkBusyLocked,
// which includes capBusy), and one whose route is not ready. A pending route
// has nothing left to finish it, so reads would fall back to the base corpus.

const (
	// defaultCoordinatorBytes is one live coordinator's estimated resident
	// cost: the divisor that turns a memory budget into a count.
	defaultCoordinatorBytes = int64(512 << 20)
	// coordinatorBudgetDivisor gives the coordinators half of the daemon's
	// standing memory limit when no budget is configured.
	coordinatorBudgetDivisor = 2
	// coordinatorCapFloor and coordinatorCapCeil clamp a derived cap. A
	// configured views.max_live_coordinators is honoured as written.
	coordinatorCapFloor = 2
	coordinatorCapCeil  = 16
	// coordinatorParkProtect is how long after its last call a checkout
	// cannot be parked.
	coordinatorParkProtect = 120 * time.Second
	// unparkSearchWait bounds how long a search of a parked checkout, or of
	// a routed one with no coordinator, waits for the started coordinator's
	// first sample.
	unparkSearchWait = 5 * time.Second
	unparkSearchPoll = 25 * time.Millisecond
	// coordinatorCapPassEvery is how often the park loop runs the cap rule
	// without a wake, so a protected checkout that ages out is parked
	// without waiting for the next admission.
	coordinatorCapPassEvery = 15 * time.Second
	// parkingMemoryReleaseEvery rate-limits the heap release that follows a
	// pass which parked or released something.
	parkingMemoryReleaseEvery = 15 * time.Second

	// The fallback standing limit mirrors the daemon's default policy
	// (cmd/gortex/daemon_memlimit.go): a quarter of host memory, clamped.
	// It is used only when the process has no finite memory limit.
	coordinatorStandingDivisor = 4
	coordinatorStandingFloor   = int64(1) << 30
	coordinatorStandingCeil    = int64(8) << 30
)

// CoordinatorLimits is the lifecycle's parking configuration: the daemon's
// views.coordinator_parking, views.max_live_coordinators and
// views.coordinator_memory_budget. The zero value parks nothing. The daemon's
// stack turns parking on unless the config says off.
type CoordinatorLimits struct {
	// Parking enables the cap and the checkout searcher limits.
	Parking bool
	// MaxLive is the configured cap; zero derives it.
	MaxLive int
	// MemoryBudget is the configured budget in bytes; zero derives it.
	MemoryBudget int64
}

// coordinatorCap is a resolved cap and where it came from.
type coordinatorCap struct {
	Max    int
	Budget int64
	// Source is "config" (views.max_live_coordinators), "budget"
	// (views.coordinator_memory_budget), "memory_limit" (the process memory
	// limit), "host_memory" (the fallback standing limit) or "unknown".
	Source string
}

// resolveCoordinatorCap is the pure cap policy. A configured cap wins; then a
// configured budget; then half the process's finite memory limit; then half
// the fallback standing limit derived from host memory and the cgroup limit.
// A budget becomes a count by defaultCoordinatorBytes, clamped to
// [coordinatorCapFloor, coordinatorCapCeil]. With no memory figure at all,
// the cap is coordinatorCapCeil.
func resolveCoordinatorCap(limits CoordinatorLimits, runtimeLimit int64, hostRAM, cgroupLimit uint64) coordinatorCap {
	if limits.MaxLive > 0 {
		return coordinatorCap{Max: limits.MaxLive, Source: "config"}
	}
	budget, source := limits.MemoryBudget, "budget"
	if budget <= 0 {
		standing, from := coordinatorStandingLimit(runtimeLimit, hostRAM, cgroupLimit)
		if standing <= 0 {
			return coordinatorCap{Max: coordinatorCapCeil, Source: "unknown"}
		}
		budget, source = standing/coordinatorBudgetDivisor, from
	}
	n := budget / defaultCoordinatorBytes
	switch {
	case n < coordinatorCapFloor:
		n = coordinatorCapFloor
	case n > coordinatorCapCeil:
		n = coordinatorCapCeil
	}
	return coordinatorCap{Max: int(n), Budget: budget, Source: source}
}

// coordinatorStandingLimit is the memory the daemon allows itself: the
// installed finite runtime limit, or the default standing policy applied to
// host memory (or the cgroup limit, when it is lower). Zero when unknown.
func coordinatorStandingLimit(runtimeLimit int64, hostRAM, cgroupLimit uint64) (int64, string) {
	if runtimeLimit > 0 && runtimeLimit != math.MaxInt64 {
		return runtimeLimit, "memory_limit"
	}
	effective := hostRAM
	if cgroupLimit > 0 && cgroupLimit <= maxPlausibleMemoryBytes && (effective == 0 || cgroupLimit < effective) {
		effective = cgroupLimit
	}
	if effective == 0 || effective > maxPlausibleMemoryBytes {
		return 0, ""
	}
	limit := int64(effective / coordinatorStandingDivisor)
	if limit < coordinatorStandingFloor {
		limit = coordinatorStandingFloor
	}
	if limit > coordinatorStandingCeil {
		limit = coordinatorStandingCeil
	}
	return limit, "host_memory"
}

// parkCandidate is what the cap rule reads about one registered coordinator.
type parkCandidate struct {
	CheckoutID string
	// LastUse is the checkout's last call.
	LastUse time.Time
	// Busy is capBusy's reason, or "" when the coordinator is idle.
	Busy string
}

// chooseParkVictims picks up to need checkouts to park: the least recently
// used first (ties by checkout id), skipping busy ones, ones with a call in
// the last protect, and ones whose route routeReady refuses. short is how many
// it could not find. It is pure apart from routeReady, which it calls only for
// a candidate that passed every other check, in order.
func chooseParkVictims(cands []parkCandidate, need int, protect time.Duration, now time.Time, routeReady func(string) bool) (victims []parkCandidate, short int) {
	if need <= 0 {
		return nil, 0
	}
	ordered := append([]parkCandidate(nil), cands...)
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].LastUse.Equal(ordered[j].LastUse) {
			return ordered[i].LastUse.Before(ordered[j].LastUse)
		}
		return ordered[i].CheckoutID < ordered[j].CheckoutID
	})
	for _, cand := range ordered {
		if len(victims) == need {
			break
		}
		if cand.Busy != "" || now.Sub(cand.LastUse) < protect {
			continue
		}
		if routeReady != nil && !routeReady(cand.CheckoutID) {
			continue
		}
		victims = append(victims, cand)
	}
	return victims, need - len(victims)
}

// coordinatorCapState is the lifecycle's live-coordinator cap state.
type coordinatorCapState struct {
	limits CoordinatorLimits

	capOnce  sync.Once
	resolved coordinatorCap

	// overCap is set while the last pass was over the cap with nothing
	// parkable, so the condition is logged once per episode.
	overCap atomic.Bool
	// lastRelease is when a pass last returned heap to the OS.
	lastRelease atomic.Int64

	// routeReady replaces the catalog route read (test seam; nil reads the
	// catalog).
	routeReady func(ctx context.Context, checkoutID string) bool
	// searchActivatable replaces the catalog reads that decide whether a
	// search may start a coordinator for a checkout with none (test seam;
	// nil reads the catalog).
	searchActivatable func(ctx context.Context, checkoutID string) bool
}

// activateParkedCheckout is how a search asks for a coordinator back, for a
// parked checkout or a routed one with none; a variable so a test can observe
// the request without building one.
var activateParkedCheckout = (*CheckoutLifecycle).ActivateCheckout

// wakeParker asks the park loop for a pass. It never blocks, and does
// nothing when the loop is not running.
func (l *CheckoutLifecycle) wakeParker() {
	if l == nil || !l.capState.limits.Parking {
		return
	}
	l.parker.mu.Lock()
	wake := l.parker.wake
	l.parker.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// parkLoopEvery is the park loop's tick: the idle scan's cadence, or the cap
// rule's when the cap is on and that is sooner.
func (l *CheckoutLifecycle) parkLoopEvery() time.Duration {
	every := l.idleSettings().scanEvery()
	if l.capState.limits.Parking && coordinatorCapPassEvery < every {
		every = coordinatorCapPassEvery
	}
	return every
}

// coordinatorCap resolves the cap once, on first use, which is after the
// daemon installed its standing memory limit, and publishes it.
func (l *CheckoutLifecycle) coordinatorCap() coordinatorCap {
	l.capState.capOnce.Do(func() {
		l.capState.resolved = resolveCoordinatorCap(l.capState.limits,
			debug.SetMemoryLimit(-1), platform.HostPhysicalMemoryBytes(), cgroupMemoryLimit())
		viewmetrics.SetGauge(viewmetrics.CoordinatorCap, int64(l.capState.resolved.Max))
		if l.logger != nil {
			l.logger.Info("checkout lifecycle: live coordinator cap",
				zap.Int("cap", l.capState.resolved.Max),
				zap.Int64("budget_bytes", l.capState.resolved.Budget),
				zap.String("source", l.capState.resolved.Source))
		}
	})
	return l.capState.resolved
}

// capRules runs the cap rule and the searcher rule once, as part of a park
// loop pass. When they freed anything, the heap goes back to the OS if the
// process is quiet, at most once per parkingMemoryReleaseEvery, so the idle
// footprint follows what is live without a GC landing on a request.
func (l *CheckoutLifecycle) capRules(ctx context.Context) {
	if l == nil || !l.capState.limits.Parking {
		return
	}
	parked := l.parkOverCap(ctx)
	released := l.releaseCheckoutSearchers()
	if (len(parked) == 0 && released == 0) || !memReleaseEnabled() {
		return
	}
	now := time.Now()
	last := l.capState.lastRelease.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < parkingMemoryReleaseEvery {
		return
	}
	if ran, _ := runtimeactivity.RunIfQuiet(0, debug.FreeOSMemory); ran {
		l.capState.lastRelease.Store(now.UnixNano())
	}
}

// parkOverCap is the cap rule: while more coordinators are live or being
// activated than the cap allows, park the least recently used parkable one.
// It returns the checkouts it parked.
func (l *CheckoutLifecycle) parkOverCap(ctx context.Context) []string {
	return l.parkOverCapWith(ctx, l.parkCoordinator)
}

// parkOverCapWith is parkOverCap with the park primitive as a parameter, so
// the rule's choice is testable on a lifecycle with no catalog.
func (l *CheckoutLifecycle) parkOverCapWith(
	ctx context.Context, park func(context.Context, string, *CheckoutCoordinator, string) bool,
) []string {
	if l == nil || !l.capState.limits.Parking {
		return nil
	}
	limit := l.coordinatorCap().Max
	live := l.liveCoordinators("")
	now := l.clock()

	l.coordMu.Lock()
	demand := live
	for checkoutID := range l.coordinatorActivating {
		if _, registered := l.coordinators[checkoutID]; !registered {
			demand++
		}
	}
	registered := make(map[string]*CheckoutCoordinator, len(l.coordinators))
	for checkoutID, coordinator := range l.coordinators {
		registered[checkoutID] = coordinator
	}
	l.coordMu.Unlock()

	need := demand - limit
	if need <= 0 {
		l.capState.overCap.Store(false)
		return nil
	}
	cands := make([]parkCandidate, 0, len(registered))
	for checkoutID, coordinator := range registered {
		cands = append(cands, parkCandidate{
			CheckoutID: checkoutID,
			LastUse:    l.checkoutLastUse(checkoutID),
			Busy:       coordinator.capBusy(),
		})
	}
	victims, short := chooseParkVictims(cands, need, coordinatorParkProtect, now,
		func(checkoutID string) bool { return l.capRouteReady(ctx, checkoutID) })
	if short > 0 {
		if !l.capState.overCap.Swap(true) && l.logger != nil {
			l.logger.Info("checkout lifecycle: over the live coordinator cap with nothing parkable",
				zap.Int("cap", limit), zap.Int("live", live), zap.Int("demand", demand), zap.Int("short", short))
		}
	} else {
		l.capState.overCap.Store(false)
	}
	var parked []string
	for _, victim := range victims {
		if ctx.Err() != nil {
			break
		}
		// The park re-checks the coordinator under the registry lock, logs
		// and counts it with its reason, and reactivates a checkout a call
		// reached while it was parking.
		if park(ctx, victim.CheckoutID, registered[victim.CheckoutID], viewmetrics.ParkReasonCap) {
			parked = append(parked, victim.CheckoutID)
		}
	}
	return parked
}

// capRouteReady reports whether checkoutID's route serves both slots.
func (l *CheckoutLifecycle) capRouteReady(ctx context.Context, checkoutID string) bool {
	if probe := l.capState.routeReady; probe != nil {
		return probe(ctx, checkoutID)
	}
	if l.catalog == nil {
		return false
	}
	route, found, err := l.catalog.GetCheckoutRoute(ctx, checkoutID)
	return err == nil && found && graphview.RouteReady(route)
}

// capBusy reports why parking this coordinator now would cut work short, or
// "" when it is idle. parkBusyLocked includes it, so the cap rule's choice and
// the park's commit agree. Every coordinator lock it reads under is taken with
// TryLock, and one it cannot take at once counts as busy, so it never waits
// and is safe under coordMu.
func (c *CheckoutCoordinator) capBusy() string {
	if c == nil {
		return "gone"
	}
	if len(c.signal) > 0 || len(c.demand) > 0 {
		return "wake_pending"
	}
	if !c.cycleMu.TryLock() {
		return "cycle"
	}
	c.cycleMu.Unlock()
	if !c.textMu.TryLock() {
		return "text_build"
	}
	building := c.textState.buildDone != nil
	c.textMu.Unlock()
	if building {
		return "text_build"
	}
	if !c.mu.TryLock() {
		return "state_locked"
	}
	mutations := c.sourceMutations
	c.mu.Unlock()
	if mutations > 0 {
		return "source_mutation"
	}
	if !c.refreshMu.TryLock() {
		return "refresh_locked"
	}
	waiters := len(c.refreshWaiters)
	c.refreshMu.Unlock()
	if waiters > 0 {
		return "refresh_waiter"
	}
	if c.compactionInFlight() {
		return "fold"
	}
	if done := c.racyHeal.done; done != nil {
		select {
		case <-done:
		default:
			return "racy_heal"
		}
	}
	return ""
}

// Why a search of a checkout with no coordinator went unserved, as clauses a
// refusal appends to "nothing indexes its working copy for text search".
const (
	searchUnservedClosing  = "the daemon is shutting down"
	searchUnservedStopped  = "its coordinator stopped before it sampled the working copy"
	searchUnservedDeadline = "the request's deadline ended the wait for its coordinator"
	searchUnservedNotUp    = "its coordinator did not start"
)

// awaitSearchCoordinator brings up the coordinator a search needs for a
// checkout that has none, and waits, bounded by unparkSearchWait and ctx,
// until it is registered and has recorded its first sample. With an
// unchanged tree that sample keys the searcher to the tree a parked or
// stopped coordinator served before, so nothing is rebuilt.
//
// Two checkouts qualify. A parked one, which a use resumes. And a routed one
// with no coordinator at all: ready, automatic and with a route that serves
// both slots, but left dormant at startup or stopped with its route kept
// (searchActivatable). Graph reads of the second already work off the route;
// only its text search needs a live coordinator, so this is where it gets
// one. Anything else returns (nil, "") without starting anything, and the
// search answers as for a checkout nothing indexes.
//
// The live-coordinator cap never refuses this activation: the park loop
// makes room by parking an idle checkout, or the daemon runs over the cap
// (checkout_coordinator_cap.go). What can stop it is a lifecycle that is
// closing, a start that fails, or the bound; each returns nil with the reason.
func (l *CheckoutLifecycle) awaitSearchCoordinator(ctx context.Context, checkoutID string) (*CheckoutCoordinator, string) {
	if l == nil || checkoutID == "" {
		return nil, ""
	}
	reason := "search of a parked checkout"
	if !l.checkoutParked(checkoutID) {
		if !l.searchActivatable(ctx, checkoutID) {
			return nil, ""
		}
		reason = "search of a routed checkout with no coordinator"
	}
	if !activateParkedCheckout(l, checkoutID, reason) {
		return nil, searchUnservedClosing
	}
	waitCtx, cancel := context.WithTimeout(ctx, unparkSearchWait)
	defer cancel()
	ticker := time.NewTicker(unparkSearchPoll)
	defer ticker.Stop()
	for {
		l.coordMu.Lock()
		coordinator, closing := l.coordinators[checkoutID], l.coordinatorClosing
		pending := coordinator == nil && l.searchActivationPendingLocked(checkoutID)
		l.coordMu.Unlock()
		if closing {
			return nil, searchUnservedClosing
		}
		if coordinator != nil {
			select {
			case <-coordinator.sampled():
				return coordinator, ""
			case <-coordinator.lifetimeContext().Done():
				return nil, searchUnservedStopped
			case <-waitCtx.Done():
				return nil, searchWaitExpired(ctx)
			}
		}
		if !pending {
			// The activation finished without installing a coordinator: the
			// checkout stopped qualifying, or its build failed. Waiting out
			// the bound would not change that.
			return nil, l.searchStartFailure(checkoutID)
		}
		select {
		case <-waitCtx.Done():
			return nil, searchWaitExpired(ctx)
		case <-ticker.C:
		}
	}
}

// searchActivatable reports whether a search may start a coordinator for a
// checkout that has none: the checkout is ready and served automatically,
// and its route serves both slots, which is the route the search would read.
// A checkout without that route is not started here; the selection path
// already activates one that is still being built.
func (l *CheckoutLifecycle) searchActivatable(ctx context.Context, checkoutID string) bool {
	if probe := l.capState.searchActivatable; probe != nil {
		return probe(ctx, checkoutID)
	}
	if l.catalog == nil {
		return false
	}
	checkout, found, err := l.catalog.GetCheckout(ctx, checkoutID)
	if err != nil || !found ||
		checkout.State != store_sqlite.CheckoutStateReady ||
		checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
		return false
	}
	route, found, err := l.catalog.GetCheckoutRoute(ctx, checkoutID)
	return err == nil && found && graphview.RouteReady(route)
}

// searchActivationPendingLocked reports whether a coordinator for checkoutID
// may still arrive: an activation is building it, a park of it will resume
// it, it is parked, or a transition owns a loop for it. Callers hold coordMu.
func (l *CheckoutLifecycle) searchActivationPendingLocked(checkoutID string) bool {
	if _, activating := l.coordinatorActivating[checkoutID]; activating {
		return true
	}
	if _, parking := l.parking[checkoutID]; parking {
		return true
	}
	if _, parked := l.parked[checkoutID]; parked {
		return true
	}
	return l.runningLocked(checkoutID)
}

// searchStartFailure says why an activation a search asked for left no
// coordinator, with the recorded start failure when there is one.
func (l *CheckoutLifecycle) searchStartFailure(checkoutID string) string {
	l.coordinatorStartMu.Lock()
	failure, found := l.coordinatorStartFailures[checkoutID]
	l.coordinatorStartMu.Unlock()
	if found && failure.Reason != "" {
		return searchUnservedNotUp + ": " + failure.Reason
	}
	return searchUnservedNotUp
}

// searchWaitExpired says which bound ended a wait: the caller's deadline, or
// unparkSearchWait.
func searchWaitExpired(ctx context.Context) string {
	if ctx.Err() != nil {
		return searchUnservedDeadline
	}
	return fmt.Sprintf("its coordinator was started for this search but had not sampled "+
		"the working copy after %s; retry shortly", unparkSearchWait)
}
