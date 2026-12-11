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
	// searchAdmission replaces the catalog reads a search's activation is
	// decided on (searchCatalogVerdict; test seam, nil reads the catalog).
	searchAdmission func(ctx context.Context, checkoutID string) (qualifies bool, stop string)
	// activationFences holds the checkouts a deliberate stop in progress keeps
	// every activation from starting a coordinator for, with the stop's reason
	// (fenceActivation). Guarded by coordMu.
	activationFences map[string]*activationFence
	// searchWait overrides unparkSearchWait when positive; a negative value
	// turns the search's start-and-wait off (SetSearchActivationWait).
	searchWait atomic.Int64
}

// activateParkedCheckout is how a search asks for a coordinator back, for a
// parked checkout or a routed one with none; a variable so a test can observe
// the request without building one. The default, like every activation,
// refuses a checkout a stop has fenced.
var activateParkedCheckout = (*CheckoutLifecycle).activateForSearch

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

	// Deliberate stops: the search answers at once and starts nothing.
	searchStopUntracked     = "the checkout is no longer tracked"
	searchStopUntracking    = "the checkout is being untracked"
	searchStopRetiring      = "the checkout's repository is being retired"
	searchStopRemoved       = "the checkout's working copy is unavailable or being removed"
	searchStopRouteRetired  = "the checkout's route was retired"
	searchStopDemoting      = "the checkout is being demoted"
	searchStopModeChanging  = "the checkout's mode is changing"
	searchStopPrimaryMoving = "the checkout's family is moving to another primary"
)

// activationFence is one checkout's fence: the stop's reason, and how many stops
// hold it.
type activationFence struct {
	why   string
	holds int
}

// fenceActivation keeps every activation path from starting a coordinator for
// any of checkoutIDs until the returned release runs. A search that arrives
// answers at once with why, and one already waiting gives up with it.
//
// The fence is read under coordMu twice: where an activation is admitted
// (beginCheckoutActivation), and where the coordinator it built is installed
// (installFencedCoordinatorAtHead). An activation admitted before the fence
// is therefore refused at its install and closes what it built, so the stop
// that holds the fence is the only thing that installs a coordinator for the
// checkout while it does; its own installs do not read the fence.
func (l *CheckoutLifecycle) fenceActivation(checkoutIDs []string, why string) func() {
	if l == nil || len(checkoutIDs) == 0 {
		return func() {}
	}
	l.coordMu.Lock()
	if l.capState.activationFences == nil {
		l.capState.activationFences = map[string]*activationFence{}
	}
	for _, id := range checkoutIDs {
		fence := l.capState.activationFences[id]
		if fence == nil {
			fence = &activationFence{why: why}
			l.capState.activationFences[id] = fence
		}
		fence.holds++
	}
	l.coordMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.coordMu.Lock()
			defer l.coordMu.Unlock()
			for _, id := range checkoutIDs {
				if fence := l.capState.activationFences[id]; fence != nil {
					if fence.holds--; fence.holds <= 0 {
						delete(l.capState.activationFences, id)
					}
				}
			}
		})
	}
}

// SetSearchActivationWait replaces how long a text search waits for the
// coordinator it starts. A negative wait turns the start-and-wait off: a
// checkout with no coordinator answers at once that nothing indexes it. It is
// for fixtures that route a checkout over a directory no coordinator can
// sample; zero restores the default.
func (l *CheckoutLifecycle) SetSearchActivationWait(wait time.Duration) {
	if l == nil {
		return
	}
	l.capState.searchWait.Store(int64(wait))
}

// searchActivationWait is the bound of a search's wait, and false when the
// start-and-wait is off.
func (l *CheckoutLifecycle) searchActivationWait() (time.Duration, bool) {
	switch wait := time.Duration(l.capState.searchWait.Load()); {
	case wait < 0:
		return 0, false
	case wait > 0:
		return wait, true
	default:
		return unparkSearchWait, true
	}
}

// activateForSearch is ActivateCheckout for a search. A fenced checkout's
// activation is refused at admission, as every activation's is.
func (l *CheckoutLifecycle) activateForSearch(checkoutID, reason string) bool {
	return l.ActivateCheckout(checkoutID, reason)
}

// activationStopLocked is the in-memory half of a deliberate stop: a lifecycle
// that is closing, or a fence. Callers hold coordMu.
func (l *CheckoutLifecycle) activationStopLocked(checkoutID string) string {
	if l.coordinatorClosing {
		return searchUnservedClosing
	}
	if fence := l.capState.activationFences[checkoutID]; fence != nil {
		return fence.why
	}
	return ""
}

// searchStopInMemory is activationStopLocked plus the repository admission
// shutdown, which has a lock of its own.
func (l *CheckoutLifecycle) searchStopInMemory(checkoutID string) string {
	l.coordMu.Lock()
	stop := l.activationStopLocked(checkoutID)
	l.coordMu.Unlock()
	if stop != "" {
		return stop
	}
	l.repositoryAdmissionMu.Lock()
	closed := l.repositoryAdmissionsClosed
	l.repositoryAdmissionMu.Unlock()
	if closed {
		return searchUnservedClosing
	}
	return ""
}

// searchStopNow reports a deliberate stop of checkoutID from memory and from
// the catalog. A search re-checks it after every step it took without a lock,
// so a stop that lands while it waits still wins.
func (l *CheckoutLifecycle) searchStopNow(ctx context.Context, checkoutID string) string {
	if stop := l.searchStopInMemory(checkoutID); stop != "" {
		return stop
	}
	_, stop := l.searchCatalogVerdict(ctx, checkoutID)
	return stop
}

// searchCatalogVerdict reads the rows a search's activation is decided on.
// stop names a deliberate stop the catalog records: the checkout is gone or
// on its way out, its mode is moving, its route was retired, or its
// repository is being retired. qualifies reports a routed checkout a search
// may start: ready, served automatically, and with a route that serves both
// slots, which is the route the search reads next. Neither is a checkout the
// selection path is still building; a read error is neither too.
func (l *CheckoutLifecycle) searchCatalogVerdict(ctx context.Context, checkoutID string) (qualifies bool, stop string) {
	if probe := l.capState.searchAdmission; probe != nil {
		return probe(ctx, checkoutID)
	}
	if l.catalog == nil {
		return false, ""
	}
	checkout, found, err := l.catalog.GetCheckout(ctx, checkoutID)
	if err != nil {
		return false, ""
	}
	if !found {
		return false, searchStopUntracked
	}
	if stop := checkoutSearchStop(checkout); stop != "" {
		return false, stop
	}
	route, found, err := l.catalog.GetCheckoutRoute(ctx, checkoutID)
	if err != nil || !found {
		return false, ""
	}
	if route.State == store_sqlite.RouteRetired {
		return false, searchStopRouteRetired
	}
	if route.GraphID != "" {
		l.repositoryAdmissionMu.Lock()
		closing := l.repositoryClosing[route.GraphID] != nil
		l.repositoryAdmissionMu.Unlock()
		if closing {
			return false, searchStopRetiring
		}
		graph, found, err := l.catalog.GetDedicatedGraph(ctx, route.GraphID)
		if err == nil && found && graph.State == store_sqlite.DedicatedGraphClosing {
			return false, searchStopRetiring
		}
	}
	return checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic && graphview.RouteReady(route), ""
}

// checkoutSearchStop names the deliberate stop a checkout row records, or ""
// for a ready row with no mode change in flight.
func checkoutSearchStop(checkout store_sqlite.Checkout) string {
	switch checkout.State {
	case store_sqlite.CheckoutStateForgetting:
		return searchStopUntracking
	case store_sqlite.CheckoutStatePrimaryClosureRetiring:
		return searchStopRetiring
	case store_sqlite.CheckoutStateRemovalGrace, store_sqlite.CheckoutStateAvailabilityGrace,
		store_sqlite.CheckoutStateUnavailable:
		return searchStopRemoved
	case store_sqlite.CheckoutStateDemoting:
		return searchStopDemoting
	case store_sqlite.CheckoutStateReconciling:
		return searchStopModeChanging
	}
	if checkout.ActiveIntentTransitionID != "" || checkout.DesiredMode != checkout.EffectiveMode {
		return searchStopModeChanging
	}
	return ""
}

// awaitSearchCoordinator brings up the coordinator a search needs for a
// checkout that has none, and waits, bounded by unparkSearchWait and ctx,
// until it is registered and has recorded its first sample. With an
// unchanged tree that sample keys the searcher to the tree a parked or
// stopped coordinator served before, so nothing is rebuilt.
//
// Two checkouts qualify. A parked one, which a use resumes. And a routed one
// with no coordinator at all: ready, automatic and with a route that serves
// both slots, but left dormant at startup or stopped with its route kept
// (searchCatalogVerdict). Graph reads of the second already work off the
// route; only its text search needs a live coordinator, so this is where it
// gets one. Anything else returns (nil, "") without starting anything, and
// the search answers as for a checkout nothing indexes.
//
// A search never fights a deliberate stop. A checkout that is retiring, being
// demoted or moved to another primary, being untracked or already untracked,
// or a lifecycle that is shutting down, answers at once with the reason and
// starts nothing; the stop is checked before the activation, inside its
// admission and at its install (fenceActivation), and again after every
// unlocked step, so one that lands mid-wait returns its reason rather than
// the coordinator.
//
// The live-coordinator cap never refuses this activation: the park loop
// makes room by parking an idle checkout, or the daemon runs over the cap.
// What else can end the wait without a coordinator is a start that fails or
// the bound; each returns nil with the reason.
func (l *CheckoutLifecycle) awaitSearchCoordinator(ctx context.Context, checkoutID string) (*CheckoutCoordinator, string) {
	if l == nil || checkoutID == "" {
		return nil, ""
	}
	bound, on := l.searchActivationWait()
	if !on {
		return nil, ""
	}
	if stop := l.searchStopInMemory(checkoutID); stop != "" {
		return nil, stop
	}
	qualifies, stop := l.searchCatalogVerdict(ctx, checkoutID)
	if stop != "" {
		return nil, stop
	}
	reason := "search of a parked checkout"
	if !l.checkoutParked(checkoutID) {
		if !qualifies {
			return nil, ""
		}
		reason = "search of a routed checkout with no coordinator"
	}
	if !activateParkedCheckout(l, checkoutID, reason) {
		if stop := l.searchStopInMemory(checkoutID); stop != "" {
			return nil, stop
		}
		return nil, searchUnservedClosing
	}
	waitCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	ticker := time.NewTicker(unparkSearchPoll)
	defer ticker.Stop()
	for {
		l.coordMu.Lock()
		coordinator, stop := l.coordinators[checkoutID], l.activationStopLocked(checkoutID)
		pending := coordinator == nil && l.searchActivationPendingLocked(checkoutID)
		l.coordMu.Unlock()
		if stop != "" {
			return nil, stop
		}
		if coordinator != nil {
			select {
			case <-coordinator.sampled():
				if stop := l.searchStopNow(ctx, checkoutID); stop != "" {
					return nil, stop
				}
				return coordinator, ""
			case <-coordinator.lifetimeContext().Done():
				if stop := l.searchStopNow(ctx, checkoutID); stop != "" {
					return nil, stop
				}
				return nil, searchUnservedStopped
			case <-waitCtx.Done():
				return nil, searchWaitExpired(ctx, bound)
			}
		}
		if !pending {
			// The activation finished without installing a coordinator: a
			// stop landed, or the build failed. Waiting out the bound would
			// not change either.
			if stop := l.searchStopNow(ctx, checkoutID); stop != "" {
				return nil, stop
			}
			return nil, l.searchStartFailure(checkoutID)
		}
		select {
		case <-waitCtx.Done():
			return nil, searchWaitExpired(ctx, bound)
		case <-ticker.C:
		}
	}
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
// the search's own.
func searchWaitExpired(ctx context.Context, bound time.Duration) string {
	if ctx.Err() != nil {
		return searchUnservedDeadline
	}
	return fmt.Sprintf("its coordinator was started for this search but had not sampled "+
		"the working copy after %s; retry shortly", bound)
}
