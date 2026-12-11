package indexer

import (
	"context"
	"math"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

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
// Admission never waits for room and is never refused. The activation that
// pushes the count over the cap wakes the park loop, which parks a victim
// while the new coordinator is being built. When nothing is parkable, the
// daemon runs over the cap until something becomes parkable.
//
// Never parked: a checkout that served a call in the last
// coordinatorParkProtect, one whose coordinator is busy (capBusy, the
// extension of the park item's parkBusy), and one
// whose route is not ready. A pending route has nothing left to finish it, so
// reads would fall back to the base corpus.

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
	// unparkSearchWait bounds how long a search of a parked checkout waits
	// for the reactivated coordinator's first sample.
	unparkSearchWait = 5 * time.Second
	unparkSearchPoll = 25 * time.Millisecond
	// parkReasonCap is the park reason the cap rule records.
	parkReasonCap = "cap"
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

// coordinatorParking is the lifecycle's parking state.
type coordinatorParking struct {
	limits CoordinatorLimits

	capOnce  sync.Once
	resolved coordinatorCap

	// wake stands in for the park loop's one-slot wake (park seam: the park
	// item's wakeParker). Admission sends on it without blocking; buffered to
	// one so a burst coalesces.
	wake chan struct{}

	// overCap is set while the last pass was over the cap with nothing
	// parkable, so the condition is logged once per episode.
	overCap atomic.Bool
	// lastRelease is when a pass last returned heap to the OS.
	lastRelease atomic.Int64

	// PARK SEAMS. The park primitive, its state and its loop belong to the
	// checkout park item, which lands before this code merges. Until then
	// these fields are the only way to reach them, and production leaves
	// them nil, so nothing is parked. When it lands:
	//   - delete park, parked, lastUse and wake;
	//   - capParkCoordinator, capCheckoutParked, capCheckoutLastUse and
	//     capWakeParker call parkCoordinator(ctx, id, expected, "cap"),
	//     checkoutParked(id), checkoutLastUse(id) and wakeParker();
	//   - parkOverCap and releaseCheckoutSearchers join the park loop's rule
	//     list, and capPass goes;
	//   - parkBusy (the park item's predicate, checked when a park commits)
	//     calls capBusy, so the commit and the cap rule agree;
	//   - the park item already reactivates a checkout used while parking,
	//     and logs and counts each park with its reason.
	park    func(ctx context.Context, checkoutID string, expected *CheckoutCoordinator, reason string) bool
	parked  func(checkoutID string) bool
	lastUse func(checkoutID string) time.Time

	// routeReady replaces the catalog route read (test seam; nil reads the
	// catalog).
	routeReady func(ctx context.Context, checkoutID string) bool
}

// activateParkedCheckout is how parking asks for a coordinator back; a
// variable so a test can observe the request without building one.
var activateParkedCheckout = (*CheckoutLifecycle).ActivateCheckout

// --- PARK SEAMS (see coordinatorParking) --------------------------------------

// capParkCoordinator parks checkoutID's coordinator if expected is still the
// registered one, keeping its route row unchanged. Park change: parkCoordinator.
func (l *CheckoutLifecycle) capParkCoordinator(ctx context.Context, checkoutID string, expected *CheckoutCoordinator) bool {
	if park := l.parking.park; park != nil {
		return park(ctx, checkoutID, expected, parkReasonCap)
	}
	return false
}

// capCheckoutParked reports whether checkoutID is parked. Park change: checkoutParked.
func (l *CheckoutLifecycle) capCheckoutParked(checkoutID string) bool {
	if parked := l.parking.parked; parked != nil {
		return parked(checkoutID)
	}
	return false
}

// capCheckoutLastUse is checkoutID's last call, in memory. Park change:
// checkoutLastUse.
func (l *CheckoutLifecycle) capCheckoutLastUse(checkoutID string) time.Time {
	if lastUse := l.parking.lastUse; lastUse != nil {
		return lastUse(checkoutID)
	}
	return l.idle.used(checkoutID)
}

// capWakeParker asks the park loop for a pass. It never blocks. Park change:
// wakeParker.
func (l *CheckoutLifecycle) capWakeParker() {
	if l == nil || !l.parking.limits.Parking {
		return
	}
	select {
	case l.parking.wake <- struct{}{}:
	default:
	}
}

// ---------------------------------------------------------------------------

// coordinatorCap resolves the cap once, on first use, which is after the
// daemon installed its standing memory limit, and publishes it.
func (l *CheckoutLifecycle) coordinatorCap() coordinatorCap {
	l.parking.capOnce.Do(func() {
		l.parking.resolved = resolveCoordinatorCap(l.parking.limits,
			debug.SetMemoryLimit(-1), platform.HostPhysicalMemoryBytes(), cgroupMemoryLimit())
		viewmetrics.SetGauge(viewmetrics.CoordinatorCap, int64(l.parking.resolved.Max))
		if l.logger != nil {
			l.logger.Info("checkout lifecycle: live coordinator cap",
				zap.Int("cap", l.parking.resolved.Max),
				zap.Int64("budget_bytes", l.parking.resolved.Budget),
				zap.String("source", l.parking.resolved.Source))
		}
	})
	return l.parking.resolved
}

// capPass runs the cap rule and the searcher rule once. park seam: both join
// the park loop's rule list and this goes. When the pass freed anything, the
// heap goes back to the OS if the process is quiet, at most once per
// parkingMemoryReleaseEvery, so the idle footprint follows what is live
// without a GC landing on a request.
func (l *CheckoutLifecycle) capPass(ctx context.Context) {
	if l == nil || !l.parking.limits.Parking {
		return
	}
	parked := l.parkOverCap(ctx)
	released := l.releaseCheckoutSearchers()
	if (len(parked) == 0 && released == 0) || !memReleaseEnabled() {
		return
	}
	now := time.Now()
	last := l.parking.lastRelease.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < parkingMemoryReleaseEvery {
		return
	}
	if ran, _ := runtimeactivity.RunIfQuiet(0, debug.FreeOSMemory); ran {
		l.parking.lastRelease.Store(now.UnixNano())
	}
}

// parkOverCap is the cap rule: while more coordinators are live or being
// activated than the cap allows, park the least recently used parkable one.
// It returns the checkouts it parked.
func (l *CheckoutLifecycle) parkOverCap(ctx context.Context) []string {
	if l == nil || !l.parking.limits.Parking {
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
		l.parking.overCap.Store(false)
		return nil
	}
	cands := make([]parkCandidate, 0, len(registered))
	for checkoutID, coordinator := range registered {
		cands = append(cands, parkCandidate{
			CheckoutID: checkoutID,
			LastUse:    l.capCheckoutLastUse(checkoutID),
			Busy:       coordinator.capBusy(),
		})
	}
	victims, short := chooseParkVictims(cands, need, coordinatorParkProtect, now,
		func(checkoutID string) bool { return l.capRouteReady(ctx, checkoutID) })
	if short > 0 {
		if !l.parking.overCap.Swap(true) && l.logger != nil {
			l.logger.Info("checkout lifecycle: over the live coordinator cap with nothing parkable",
				zap.Int("cap", limit), zap.Int("live", live), zap.Int("demand", demand), zap.Int("short", short))
		}
	} else {
		l.parking.overCap.Store(false)
	}
	var parked []string
	for _, victim := range victims {
		if ctx.Err() != nil {
			break
		}
		// The park re-checks the coordinator under the registry lock, logs
		// and counts it with its reason, and reactivates a checkout a call
		// reached while it was parking.
		if l.capParkCoordinator(ctx, victim.CheckoutID, registered[victim.CheckoutID]) {
			parked = append(parked, victim.CheckoutID)
		}
	}
	return parked
}

// capRouteReady reports whether checkoutID's route serves both slots.
func (l *CheckoutLifecycle) capRouteReady(ctx context.Context, checkoutID string) bool {
	if probe := l.parking.routeReady; probe != nil {
		return probe(ctx, checkoutID)
	}
	if l.catalog == nil {
		return false
	}
	route, found, err := l.catalog.GetCheckoutRoute(ctx, checkoutID)
	return err == nil && found && graphview.RouteReady(route)
}

// capBusy reports why parking this coordinator now would cut work short, or
// "" when it is idle: the cap's extension of the park item's parkBusy. It
// takes no lock that is held across work (a cycle or a text build in progress
// is a lock it cannot take at once) and only the short mu and refreshMu
// sections otherwise, so parkBusy can call it under coordMu.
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
	c.textMu.Unlock()
	c.mu.Lock()
	mutations := c.sourceMutations
	c.mu.Unlock()
	if mutations > 0 {
		return "source_mutation"
	}
	c.refreshMu.Lock()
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

// awaitParkedSearchCoordinator reactivates a parked checkout for a search
// and waits, bounded by unparkSearchWait and ctx, until its coordinator is
// registered and has recorded its first sample. With an unchanged tree that
// sample keys the searcher to the same tree it served before. It returns nil
// when the checkout is not parked, the lifecycle is closing, or the wait
// ran out; the search then answers as for a checkout nothing indexes.
func (l *CheckoutLifecycle) awaitParkedSearchCoordinator(ctx context.Context, checkoutID string) *CheckoutCoordinator {
	if l == nil || !l.capCheckoutParked(checkoutID) {
		return nil
	}
	if !activateParkedCheckout(l, checkoutID, "search of a parked checkout") {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, unparkSearchWait)
	defer cancel()
	ticker := time.NewTicker(unparkSearchPoll)
	defer ticker.Stop()
	for {
		l.coordMu.Lock()
		coordinator, closing := l.coordinators[checkoutID], l.coordinatorClosing
		l.coordMu.Unlock()
		if closing {
			return nil
		}
		if coordinator != nil {
			select {
			case <-coordinator.sampled():
				return coordinator
			case <-coordinator.lifetimeContext().Done():
				return nil
			case <-waitCtx.Done():
				return nil
			}
		}
		select {
		case <-waitCtx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
