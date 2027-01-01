package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// ViewBuildPriority determines how a queued build competes for the one physical
// build lane. Interactive requests may jump ahead of background reconciliation,
// but a bounded burst keeps background work from starving.
type ViewBuildPriority uint8

const (
	ViewBuildBackground ViewBuildPriority = iota
	ViewBuildInteractive

	maxInteractiveBuildBurst              = 4
	defaultInteractiveViewBuildQueueLimit = 128
	defaultBackgroundViewBuildQueueLimit  = 1024

	// viewBuildBackgroundStarvation is how long the oldest background waiter
	// must have waited before a burst of interactive grants gives way to it.
	// Below it, an interactive waiter never waits behind queued background
	// work; above it, background work still runs at least once per
	// maxInteractiveBuildBurst interactive grants.
	viewBuildBackgroundStarvation = 5 * time.Second
	// viewBuildInteractiveStarvation is how long an interactive waiter may be
	// passed over by later demand (AcquireRanked) before it is granted in
	// arrival order again.
	viewBuildInteractiveStarvation = 2 * time.Second
)

// ErrViewBuildQueueFull is a retryable overload signal. It limits queued
// callers, not tracked worktrees, refs, or the number of views that may exist.
var ErrViewBuildQueueFull = errors.New("indexer: view build queue full")

// ErrFamilyNotAdmitted is returned by AcquireAdmittedForFamily when the
// family is not eligible for the lane: the warmup latch is closed and the
// family's readiness is absent or was revoked while the caller queued.
var ErrFamilyNotAdmitted = errors.New("indexer: family not admitted to the view build lane")

// ViewBuildQueueFullError identifies which independently bounded priority
// queue rejected an admission request.
type ViewBuildQueueFullError struct {
	Priority ViewBuildPriority
	Limit    int
}

func (e *ViewBuildQueueFullError) Error() string {
	return fmt.Sprintf("indexer: view build %s queue is full (limit %d)", viewBuildPriorityLabel(e.Priority), e.Limit)
}

func (e *ViewBuildQueueFullError) Unwrap() error { return ErrViewBuildQueueFull }

type viewBuildWaiter struct {
	ready    chan struct{}
	priority ViewBuildPriority
	// family names the repository family this build belongs to; empty for a
	// family-less build. A family waiter is eligible for the lane once the
	// latch is open OR its family's base is published (familyReady).
	family     string
	enqueuedAt time.Time
	// backgroundAgeCredit affects scheduling only; wait metrics use enqueuedAt.
	backgroundAgeCredit time.Duration
	granted             bool
	canceled            bool
	retirement          bool
	// admittedOnly waiters are dropped with revoked set, instead of parked,
	// when their family's readiness is revoked while they queue.
	admittedOnly bool
	revoked      bool
	// flip waiters only route a generation they already published; they are
	// granted ahead of every queued build (AcquireFlipForFamily).
	flip bool
	// demand and promotionRequested are guarded by the gate mutex.
	demand             <-chan struct{}
	promotionRequested string
	attempt            *buildAttempt
	// rank reports when the waiter's newest demand arrived (Unix
	// nanoseconds; 0 for none); nil for a waiter that ranks by arrival only.
	rank func() int64
}

// ViewBuildGateStats is a fixed-cardinality process-local snapshot. Queue
// depths exclude the active build. No repository, checkout, ref, or path is
// retained in these statistics.
type ViewBuildGateStats struct {
	Open   bool
	Active bool

	InteractiveLimit int
	BackgroundLimit  int

	InteractiveQueued int
	BackgroundQueued  int

	InteractiveHighWater int
	BackgroundHighWater  int

	AdmittedInteractive uint64
	AdmittedBackground  uint64
	RejectedInteractive uint64
	RejectedBackground  uint64
	CanceledInteractive uint64
	CanceledBackground  uint64

	WaitSamples uint64
	TotalWait   time.Duration
	MaxWait     time.Duration

	// YieldRequests counts background holders asked to give the lane up to
	// interactive demand (NoteYieldable); YieldRefusals counts holders that
	// had already yielded maxViewBuildYields times and were left to finish.
	YieldRequests uint64
	YieldRefusals uint64

	// ActiveSince is when the active build was granted the lane (zero when
	// idle), and Holder what it declared itself to be (NoteHolder); an active
	// lane with no Holder is held by a builder that declares nothing. While no
	// build is active, Holder is the one the lane is kept for (keepLaneFor).
	ActiveSince time.Time
	Holder      *ViewBuildLaneHolder
}

// ViewBuildLaneHolder names the build holding the lane, so a wait for it can
// be attributed. It carries a checkout id and a generation at most — the same
// bounded identity a cycle report does.
type ViewBuildLaneHolder struct {
	// Kind is what the holder is doing: checkout_cycle,
	// dirty_chain_compaction, checkout_mutation, checkout_transition, ...
	Kind       string
	CheckoutID string
	Priority   string
	// Generation is the generation the holder is building over or for, when
	// it has one (a compaction's chain top, say).
	Generation int64
	// Since is when the lane was granted to it.
	Since time.Time
	// Root is the holder checkout's working tree and Reason why its cycle
	// runs (a poll, a refresh ticket, a signal): what a waiter's slow
	// admission names as the lane's owner.
	Root   string
	Reason string
}

// ViewBuildGate serializes physical derived-view builds after daemon warmup.
// Its independently bounded queues provide overload backpressure without
// imposing a semantic limit on worktrees, refs, or overlays.
type ViewBuildGate struct {
	mu sync.Mutex
	// importPreparation bounds unpublished one-file work outside the lane.
	importPreparation chan struct{}
	// commitPass bounds the first parts of commit builds outside the lane. A
	// large import has its own place, so neither waits for the other.
	commitPass        chan struct{}
	commitPassWaiters int

	open   bool
	opened chan struct{}
	active bool

	// familyReady names families whose own committed base is published, so a
	// build for one of them is eligible for the lane even while the global
	// warmup latch (open) is still closed. familyWake holds the per-family
	// eligibility channels a deferred waiter blocks on; each is closed when
	// its family becomes ready or the latch opens. Both are guarded by mu.
	familyReady map[string]struct{}
	familyWake  map[string]chan struct{}
	// familyEpoch counts readiness resets per family. A mark carries the epoch
	// read before the catalog evidence that earned it, so evidence observed
	// before a primary replacement can never re-admit the family afterwards.
	familyEpoch map[string]uint64
	// familyTurnover counts primary moves in progress per family. While one is,
	// MarkFamilyReady refuses: the catalog may still name the incumbent.
	familyTurnover map[string]int

	interactive []*viewBuildWaiter
	background  []*viewBuildWaiter
	// Avoid scanning ordinary Acquire queues which contain no demand signals.
	promotableQueued int
	// flipsQueued counts flip waiters across both queues.
	flipsQueued int
	// activeFlip is set while the lane is held on a flip's grant that has not
	// been counted as a turn (noteFlipBuild).
	activeFlip bool
	// Only mixed background queues need to look past the FIFO head.
	retirementQueued         int
	lastBackgroundRetirement bool

	interactiveBurst int
	interactiveLimit int
	backgroundLimit  int

	// backgroundStarvation and interactiveStarvation are the starvation
	// bounds (viewBuildBackgroundStarvation, viewBuildInteractiveStarvation).
	backgroundStarvation  time.Duration
	interactiveStarvation time.Duration

	interactiveHighWater int
	backgroundHighWater  int

	admittedInteractive uint64
	admittedBackground  uint64
	rejectedInteractive uint64
	rejectedBackground  uint64
	canceledInteractive uint64
	canceledBackground  uint64

	waitSamples uint64
	totalWait   time.Duration
	maxWait     time.Duration

	// repairsRest is when the next type-check repair may start, whichever
	// checkout asks for it (checkout_typecheck_repair.go).
	repairsRest time.Time

	// activeSince and holder describe the active build (Stats).
	activeSince time.Time
	holder      *ViewBuildLaneHolder
	// commitLayers are the commit layer builds running or waiting for the lane
	// (NoteCommitLayer).
	commitLayers map[*commitLayerNote]struct{}
	// keptFor is the build the lane is kept for until its finished layers are in
	// use (keepLaneFor), and keptHolder what it declared itself to be.
	keptFor    *buildAttempt
	keptHolder *ViewBuildLaneHolder

	// activePriority is the priority the active build was granted at.
	// yield is the cooperative-preemption channel a background holder armed
	// (NoteYieldable); yieldClosed records that it was closed. Both are
	// reset whenever the lane changes hands.
	activePriority ViewBuildPriority
	yield          chan struct{}
	yieldClosed    bool
	yieldRequests  uint64
	yieldRefusals  uint64
	// activeStarved marks a background tenure granted through the starvation
	// path, ahead of eligible interactive waiters. Its first NoteYieldable
	// arms nothing (starvedArmSkipped records that it was spent), so the
	// holder completes at least one unit before it can be asked to yield.
	activeStarved     bool
	starvedArmSkipped bool

	nextAttempt   uint64
	activeAttempt *buildAttempt
	recent        [recentBuildLimit]*buildAttempt
	recentNext    int
}

// maxViewBuildYields bounds how many times one piece of background work may
// give the lane up to interactive demand. Past it, NoteYieldable arms
// nothing and the work runs to completion, so sustained interactive load
// cannot livelock a background build that must eventually publish. A commit
// layer build past it finishes one part per turn (armBackgroundLaneYield).
const maxViewBuildYields = 3

func (g *ViewBuildGate) IsOpen() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.open
}

// WaitUntilOpen waits for daemon warmup without entering the derived-build
// queue or consuming its single active slot.
func (g *ViewBuildGate) WaitUntilOpen(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.open {
		g.mu.Unlock()
		return nil
	}
	opened := g.opened
	g.mu.Unlock()

	select {
	case <-opened:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func NewViewBuildGate() *ViewBuildGate {
	return newViewBuildGateWithLimits(
		defaultInteractiveViewBuildQueueLimit,
		defaultBackgroundViewBuildQueueLimit,
	)
}

func newViewBuildGateWithLimits(interactiveLimit, backgroundLimit int) *ViewBuildGate {
	if interactiveLimit < 0 || backgroundLimit < 0 {
		panic("indexer: view build queue limits must be non-negative")
	}
	return &ViewBuildGate{
		opened:                make(chan struct{}),
		interactiveLimit:      interactiveLimit,
		backgroundLimit:       backgroundLimit,
		backgroundStarvation:  viewBuildBackgroundStarvation,
		interactiveStarvation: viewBuildInteractiveStarvation,
	}
}

func (g *ViewBuildGate) Open() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open {
		return
	}
	g.open = true
	close(g.opened)
	for family, ch := range g.familyWake {
		close(ch)
		delete(g.familyWake, family)
	}
	g.grantNextLocked()
	// Parked interactive waiters are now eligible; preempt an active background
	// build for them just as an interactive enqueue would.
	g.requestYieldLocked()
}

// Acquire waits for the one physical build lane. Capacity applies only while a
// caller must wait: even a zero-capacity gate admits an idle open lane.
func (g *ViewBuildGate) Acquire(ctx context.Context, priority ViewBuildPriority) (func(), error) {
	return g.AcquirePromotable(ctx, priority, nil)
}

// AcquirePromotable is Acquire with a coalesced demand signal. A signal promotes
// a queued background waiter to the interactive tail. Once promoted, it asks a
// background holder that armed a yield (NoteYieldable) to give the lane up at
// its next safe point; it never interrupts a holder that armed none, withdrew
// it, or has spent its yields. If the interactive queue is full, the waiter
// retains its background place and promotion is retried as capacity becomes
// available.
// Demand is consumed under the gate mutex before admission decisions; queue
// statistics may still classify it as background until that scheduling point.
// The caller owns demand; a buffered channel of capacity one coalesces signals.
func (g *ViewBuildGate) AcquirePromotable(ctx context.Context, priority ViewBuildPriority, demand <-chan struct{}) (func(), error) {
	return g.AcquireRanked(ctx, priority, demand, nil)
}

// AcquireRanked is AcquirePromotable for a waiter that can say when its newest
// demand arrived: rank reports it (Unix nanoseconds, 0 for none) and is read
// under the gate mutex at every grant, so demand that arrives while the
// caller waits counts. Among interactive waiters, one whose demand arrived
// after the oldest interactive waiter began waiting — a checkout the user
// has just edited or queried — is granted before it, newest demand first;
// otherwise, and for any waiter passed over for interactiveStarvation, the
// order is arrival. rank must not block or take a lock that is held while
// calling into the gate.
func (g *ViewBuildGate) AcquireRanked(ctx context.Context, priority ViewBuildPriority, demand <-chan struct{}, rank func() int64) (func(), error) {
	return g.acquireRanked(ctx, priority, demand, rank, nil, "", laneWaitForFamily)
}

// AcquireForFamily is Acquire for a build that belongs to a repository family.
// It is eligible for the lane once the global latch is open OR the family's own
// committed base is published (MarkFamilyReady), so a worktree whose base is
// ready is served during startup without waiting for unrelated families to
// finish warming. A empty family keeps the global-only rule.
func (g *ViewBuildGate) AcquireForFamily(ctx context.Context, priority ViewBuildPriority, family string) (func(), error) {
	return g.AcquireRankedForFamily(ctx, priority, nil, nil, family)
}

// AcquireRankedForFamily is AcquireRanked with a family eligibility bypass.
func (g *ViewBuildGate) AcquireRankedForFamily(ctx context.Context, priority ViewBuildPriority, demand <-chan struct{}, rank func() int64, family string) (func(), error) {
	return g.acquireRanked(ctx, priority, demand, rank, nil, family, laneWaitForFamily)
}

// AcquireAdmittedForFamily is AcquireRankedForFamily for a caller that must
// not park on an ineligible family: it fails with ErrFamilyNotAdmitted when the
// family is not eligible now, or when its readiness is revoked while it queues
// behind another build.
func (g *ViewBuildGate) AcquireAdmittedForFamily(ctx context.Context, priority ViewBuildPriority, demand <-chan struct{}, rank func() int64, family string) (func(), error) {
	return g.acquireRanked(ctx, priority, demand, rank, nil, family, laneAdmittedOnly)
}

// AcquireFlipForFamily is AcquireAdmittedForFamily for a background cycle that
// published a generation, gave the lane up while it warmed the route, and
// needs it back to flip the route. The flip is one short catalog write that
// completes work the cycle was already admitted for, and the cycle holds its
// checkout's cycle lock until it lands, so it is granted before any queued
// build. It cannot starve them: each flip follows a payload that was published
// under an ordinary turn, and once the flip has landed the rest of the grant is
// ordinary work (endFlip). Unless an edit waits for this checkout, it yields to
// an interactive build, and at once if the lane is kept for another build
// (keepLaneFor): only the flip may go ahead of that one. A build started on the
// grant counts as a turn (noteFlipBuild), unless the lane is kept for this
// cycle; the flip itself counts as none. Without demand it does not
// ask the build holding the lane to yield, since discarding that build costs
// more than the wait; demand promotes it to an interactive waiter, which does.
func (g *ViewBuildGate) AcquireFlipForFamily(ctx context.Context, demand <-chan struct{}, rank func() int64, family string) (func(), error) {
	return g.acquireRanked(ctx, ViewBuildBackground, demand, rank, nil, family, laneFlip)
}

// errRepairNotAllowed reports that the lane is taken, wanted or resting from
// the last type-check repair.
var errRepairNotAllowed = errors.New("indexer: no type-check repair may start now")

// acquireRepair takes the lane for a type-check repair or fails with
// errRepairNotAllowed. A repair never queues: two checkouts can find the lane
// free at the same moment, and the second would follow the first without the
// rest between them.
func (g *ViewBuildGate) acquireRepair(ctx context.Context, family string) (func(), error) {
	return g.acquireRanked(ctx, ViewBuildBackground, nil, nil, nil, family, laneRepair)
}

// acquireRetirement carries offered-debt age across bounded service turns.
// It competes within the background queue, never as interactive demand.
func (g *ViewBuildGate) acquireRetirement(ctx context.Context, debtAge time.Duration) (func(), error) {
	return g.acquireRanked(ctx, ViewBuildBackground, nil, nil, &debtAge, "", laneWaitForFamily)
}

type laneAdmission uint8

const (
	laneWaitForFamily laneAdmission = iota
	laneAdmittedOnly
	laneFlip
	laneRepair
)

func (g *ViewBuildGate) acquireRanked(ctx context.Context, priority ViewBuildPriority, demand <-chan struct{}, rank func() int64, retirementAge *time.Duration, family string, admission laneAdmission) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	priority = normalizeViewBuildPriority(priority)
	var attempt *buildAttempt
	if retirementAge == nil {
		attempt = attemptFrom(ctx)
	}
	promotionRequested := ""

	g.mu.Lock()
	// Restore the invariant before evaluating the immediate path. Normally all
	// state transitions already call grantNextLocked.
	g.grantNextLocked()
	// An eligible caller — the latch open, or its family's committed base
	// published — takes an idle lane directly. grantNextLocked just gave any
	// eligible queued waiter first claim; if the lane is still idle, parked
	// ineligible waiters cannot run, so they neither consume the idle lane nor
	// reject this caller at the queue limit. A family-less caller while closed
	// is ineligible and still queues exactly as before. The lane can also be
	// idle because it is kept for another build (keepLaneFor).
	eligible := g.familyReadyLocked(family)
	admittedOnly := admission != laneWaitForFamily
	if admittedOnly && !eligible {
		g.mu.Unlock()
		return nil, ErrFamilyNotAdmitted
	}
	if admission == laneRepair && !g.repairAllowedLocked(time.Now()) {
		g.mu.Unlock()
		return nil, errRepairNotAllowed
	}
	flip := admission == laneFlip
	idle := !g.active && eligible && (flip || !g.waitsForKeptLocked(attempt))
	canWait := len(g.interactive) < g.interactiveLimit
	if priority == ViewBuildBackground {
		canWait = canWait || len(g.background) < g.backgroundLimit
	}
	// Leave demand buffered when admission must reject; a caller can retry
	// without losing the selection which gave the request priority.
	if idle || canWait {
		g.identifyLocked(attempt, priority)
		promotionRequested = takeBuildDemand(demand, attempt)
	}
	if idle {
		g.active = true
		g.activeSince, g.holder = time.Now(), nil
		if promotionRequested != "" && priority == ViewBuildBackground {
			attempt.promotedLocked(promotionRequested, g.activeSince)
			priority = ViewBuildInteractive
		}
		g.grantedLocked(attempt)
		g.activePriority, g.yield, g.yieldClosed = priority, nil, false
		g.activeStarved, g.starvedArmSkipped = false, false
		g.activeFlip = flip
		if !flip {
			g.recordPriorityLocked(attempt, priority, retirementAge != nil)
		}
		g.recordAdmittedLocked(priority)
		g.mu.Unlock()
		return g.releaseFunc(), nil
	}
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, err
	}

	if promotionRequested != "" && priority == ViewBuildBackground && len(g.interactive) < g.interactiveLimit {
		attempt.promotedLocked(promotionRequested, time.Now())
		priority = ViewBuildInteractive
	}
	if priority == ViewBuildInteractive {
		demand = nil
		promotionRequested = ""
	}

	limit, queued := g.backgroundLimit, len(g.background)
	if priority == ViewBuildInteractive {
		limit, queued = g.interactiveLimit, len(g.interactive)
	}
	if queued >= limit {
		g.recordRejectedLocked(priority)
		g.mu.Unlock()
		return nil, &ViewBuildQueueFullError{Priority: priority, Limit: limit}
	}

	waiter := &viewBuildWaiter{
		ready:              make(chan struct{}),
		priority:           priority,
		family:             family,
		enqueuedAt:         time.Now(),
		demand:             demand,
		promotionRequested: promotionRequested,
		rank:               rank,
		admittedOnly:       admittedOnly,
		flip:               flip,
	}
	if flip {
		g.flipsQueued++
	}
	if retirementAge != nil {
		waiter.retirement = true
		waiter.backgroundAgeCredit = max(0, min(*retirementAge, g.backgroundStarvation))
		g.retirementQueued++
	}
	waiter.attempt = attempt
	if priority == ViewBuildInteractive {
		g.interactive = append(g.interactive, waiter)
		if len(g.interactive) > g.interactiveHighWater {
			g.interactiveHighWater = len(g.interactive)
		}
		g.requestYieldLocked()
	} else {
		g.background = append(g.background, waiter)
		if waiter.promotable() {
			g.promotableQueued++
		}
		if len(g.background) > g.backgroundHighWater {
			g.backgroundHighWater = len(g.background)
		}
	}
	viewmetrics.AddGauge(viewmetrics.ViewBuildQueue, 1, viewBuildPriorityLabel(priority))
	g.grantNextLocked()
	g.mu.Unlock()

	select {
	case <-waiter.ready:
		if waiter.revoked {
			return nil, ErrFamilyNotAdmitted
		}
		return g.releaseFunc(), nil
	case <-ctx.Done():
		g.mu.Lock()
		if waiter.granted {
			g.mu.Unlock()
			g.release()
		} else if waiter.revoked {
			g.mu.Unlock()
		} else {
			waiter.canceled = true
			removed := false
			if waiter.priority == ViewBuildInteractive {
				before := len(g.interactive)
				g.interactive = removeViewBuildWaiter(g.interactive, waiter)
				removed = len(g.interactive) != before
			} else {
				before := len(g.background)
				g.background = removeViewBuildWaiter(g.background, waiter)
				removed = len(g.background) != before
			}
			if removed {
				g.recordDequeuedLocked(waiter)
				g.recordCanceledLocked(waiter.priority)
			}
			g.grantNextLocked()
			g.mu.Unlock()
		}
		return nil, ctx.Err()
	}
}

func (g *ViewBuildGate) releaseFunc() func() {
	var once sync.Once
	return func() { once.Do(g.release) }
}

func (g *ViewBuildGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.active {
		return
	}
	g.active = false
	g.activeAttempt = nil
	g.activeSince, g.holder = time.Time{}, nil
	g.yield, g.yieldClosed = nil, false
	g.activeStarved, g.starvedArmSkipped = false, false
	g.grantNextLocked()
}

// NoteHolder declares what the caller holding the lane is doing; it shows in
// Stats until the lane is released or the returned func withdraws it. A
// caller that does not hold the lane declares nothing.
func (g *ViewBuildGate) NoteHolder(holder ViewBuildLaneHolder) func() {
	if g == nil {
		return func() {}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.active {
		return func() {}
	}
	// Maintenance uses the declared priority to recognize edit cycles.
	// Promotion changes admission order, not the work the caller declared.
	holder.Since = g.activeSince
	noted := &holder
	g.holder = noted
	return func() {
		g.mu.Lock()
		if g.holder == noted {
			g.holder = nil
		}
		g.mu.Unlock()
	}
}

// NoteYieldable arms cooperative preemption for the background build holding
// the lane: the returned channel is closed as soon as an interactive build
// starts waiting (immediately, if one already is). The holder is expected to
// check it at its safe points — phase boundaries, between files — abandon
// its unpublished work, release the lane, and queue again; the gate never
// takes the lane back by itself, so a holder that ignores the channel only
// keeps the old run-to-completion behaviour.
//
// yields is how many times this piece of work has already given the lane up.
// At maxViewBuildYields, for an interactive holder, or for a caller that does
// not hold the lane, NoteYieldable arms nothing and returns a nil channel
// (which never fires). withdraw disarms it (at the holder's commit point,
// say, after which giving up would waste more than it saves).
//
// The first call in a tenure granted through the starvation path also arms
// nothing: the holder completes at least that unit, and the call after its
// commit point arms as usual. A route flip's grant is a tenure of its own, so a
// starved cycle that routes a commit layer yields before the working-tree layer.
func (g *ViewBuildGate) NoteYieldable(yields int) (yield <-chan struct{}, withdraw func()) {
	if g == nil {
		return nil, func() {}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.active || g.activePriority != ViewBuildBackground {
		return nil, func() {}
	}
	if g.activeStarved && !g.starvedArmSkipped {
		g.starvedArmSkipped = true
		return nil, func() {}
	}
	if yields >= maxViewBuildYields {
		g.yieldRefusals++
		return nil, func() {}
	}
	if g.yield == nil {
		g.yield, g.yieldClosed = make(chan struct{}), false
	}
	armed := g.yield
	g.requestYieldLocked()
	return armed, func() {
		g.mu.Lock()
		if g.yield == armed {
			g.yield, g.yieldClosed = nil, false
		}
		g.mu.Unlock()
	}
}

// requestYieldLocked asks an armed background holder to give the lane up to an
// interactive waiter that can actually run. A parked ineligible waiter (a
// family-less ref build behind the closed latch, say) must not preempt a ready
// family's background build: it cannot take the lane, so yielding to it would
// only churn the ready build until the latch opens. A holder that only a route
// flip let past a lane kept for another build (keepLaneFor) yields to that build,
// whether it waits already or still warms its layer. Caller holds g.mu.
func (g *ViewBuildGate) requestYieldLocked() {
	if !g.active || g.activePriority != ViewBuildBackground || g.yield == nil || g.yieldClosed {
		return
	}
	// Snapshot the demand that triggered the request, not the next grant:
	// this waiter can cancel or another one can outrank it.
	switch {
	case g.eligibleCountLocked(g.interactive) > 0:
		g.activeAttempt.requestYieldLocked(g.interactive[g.firstEligibleLocked(g.interactive)])
	case g.waitsForKeptLocked(g.activeAttempt):
		g.activeAttempt.requestYieldLocked(&viewBuildWaiter{attempt: g.keptFor})
	default:
		return
	}
	close(g.yield)
	g.yieldClosed = true
	g.yieldRequests++
}

func (g *ViewBuildGate) grantNextLocked() {
	g.promoteDemandedLocked()
	if g.active {
		return
	}
	// Closed latch: a family-less waiter is ineligible until Open and a family
	// waiter only once its base is published. With no ready family nothing
	// queued is eligible, so the latch holds every waiter exactly as before.
	if !g.open && len(g.familyReady) == 0 {
		return
	}
	now := time.Now()
	for {
		waiter := g.takeFlipLocked()
		interactive := g.eligibleCountLocked(g.interactive)
		background := g.eligibleCountLocked(g.background)
		// A background grant past eligible interactive waiters is the
		// starvation path.
		starved := false
		if waiter == nil && background > 0 && (interactive == 0 || g.interactiveBurst >= maxInteractiveBuildBurst) {
			if i := g.nextBackgroundLocked(now, interactive > 0); i >= 0 {
				waiter = g.takeBackgroundEligibleLocked(i)
				starved = interactive > 0
			}
		}
		if waiter == nil {
			if interactive == 0 {
				return
			}
			waiter = g.takeInteractiveLocked(now)
		}

		g.recordDequeuedLocked(waiter)
		if waiter.canceled {
			g.recordCanceledLocked(waiter.priority)
			continue
		}
		if !waiter.flip {
			g.recordPriorityLocked(waiter.attempt, waiter.priority, waiter.retirement)
		}
		g.active = true
		g.activeSince, g.holder = time.Now(), nil
		g.activePriority, g.yield, g.yieldClosed = waiter.priority, nil, false
		g.activeStarved, g.starvedArmSkipped = starved && waiter.priority == ViewBuildBackground, false
		g.activeFlip = waiter.flip
		waiter.granted = true
		g.grantedLocked(waiter.attempt)
		g.recordAdmittedLocked(waiter.priority)
		close(waiter.ready)
		return
	}
}

// takeFlipLocked removes and returns the next eligible flip waiter, or nil.
// Demand may have promoted one to the interactive queue. Caller holds g.mu.
func (g *ViewBuildGate) takeFlipLocked() *viewBuildWaiter {
	if g.flipsQueued == 0 {
		return nil
	}
	for _, queue := range []*[]*viewBuildWaiter{&g.interactive, &g.background} {
		for _, waiter := range *queue {
			if waiter.flip && g.eligibleLocked(waiter) {
				*queue = removeViewBuildWaiter(*queue, waiter)
				return waiter
			}
		}
	}
	return nil
}

// takeInteractiveLocked removes and returns the interactive waiter to grant
// next: the oldest, unless a ranked waiter's newest demand arrived after the
// oldest began waiting, in which case the ranked waiter with the newest
// demand goes first. A head passed over for interactiveStarvation is granted
// in arrival order regardless.
func (g *ViewBuildGate) takeInteractiveLocked(now time.Time) *viewBuildWaiter {
	pick := g.firstEligibleLocked(g.interactive)
	head := g.interactive[pick]
	if !head.canceled && now.Sub(head.enqueuedAt) < g.interactiveStarvation {
		newest := head.enqueuedAt.UnixNano()
		for i, waiter := range g.interactive {
			if waiter.canceled || waiter.rank == nil || !g.eligibleLocked(waiter) {
				continue
			}
			if demanded := waiter.rank(); demanded > newest {
				pick, newest = i, demanded
			}
		}
	}
	waiter := g.interactive[pick]
	copy(g.interactive[pick:], g.interactive[pick+1:])
	g.interactive[len(g.interactive)-1] = nil
	g.interactive = g.interactive[:len(g.interactive)-1]
	return waiter
}

// eligibleLocked reports whether a queued waiter may be granted the lane: the
// lane is not kept for another build (keepLaneFor; a route flip may still take
// it), and the global latch is open or the waiter's family has a published
// committed base. Caller holds g.mu.
func (g *ViewBuildGate) eligibleLocked(waiter *viewBuildWaiter) bool {
	if !waiter.flip && g.waitsForKeptLocked(waiter.attempt) {
		return false
	}
	if g.open {
		return true
	}
	if waiter.family == "" {
		return false
	}
	_, ok := g.familyReady[waiter.family]
	return ok
}

// eligibleCountLocked counts the eligible waiters in a queue. An open latch
// admits every waiter unless the lane is kept for a build, so the count is the
// queue length and the scheduler's fairness order is exactly the original.
// Caller holds g.mu.
func (g *ViewBuildGate) eligibleCountLocked(queue []*viewBuildWaiter) int {
	if g.open && g.keptFor == nil {
		return len(queue)
	}
	n := 0
	for _, waiter := range queue {
		if g.eligibleLocked(waiter) {
			n++
		}
	}
	return n
}

// firstEligibleLocked returns the index of the first eligible waiter in a
// queue (0 when the latch is open and the lane is kept for no build). The caller
// guarantees one exists. Caller holds g.mu.
func (g *ViewBuildGate) firstEligibleLocked(queue []*viewBuildWaiter) int {
	if g.open && g.keptFor == nil {
		return 0
	}
	for i, waiter := range queue {
		if g.eligibleLocked(waiter) {
			return i
		}
	}
	return 0
}

// nextBackgroundLocked selects a background turn, or -1 if an edit must
// go first. Only the eligible FIFO head can use debt age against edits.
// Alternate producers and aged retirement among those entitled to the turn.
func (g *ViewBuildGate) nextBackgroundLocked(now time.Time, interactive bool) int {
	head := g.firstEligibleLocked(g.background)
	starved := func(i int) bool {
		w := g.background[i]
		wait := now.Sub(w.enqueuedAt)
		if !interactive || i == head {
			wait += w.backgroundAgeCredit
		}
		return wait >= g.backgroundStarvation
	}
	// Later waiters have no more actual wait than the head. If it cannot
	// interrupt the interactive queue, none of them can.
	if interactive && !starved(head) {
		return -1
	}
	// Retirement is family-less and cannot run behind a closed latch.
	if !g.open || g.retirementQueued == 0 || g.retirementQueued == len(g.background) {
		return head
	}
	for i, w := range g.background {
		if w.retirement == g.lastBackgroundRetirement || !g.eligibleLocked(w) {
			continue
		}
		if (!interactive && !w.retirement) || starved(i) {
			return i
		}
	}
	return head
}

// Preserve FIFO among the remaining waiters, including parked families.
func (g *ViewBuildGate) takeBackgroundEligibleLocked(i int) *viewBuildWaiter {
	if i == 0 {
		waiter := g.background[0]
		g.background = g.background[1:]
		return waiter
	}
	waiter := g.background[i]
	copy(g.background[i:], g.background[i+1:])
	g.background[len(g.background)-1] = nil
	g.background = g.background[:len(g.background)-1]
	return waiter
}

// promoteDemanded looks for demand on the queued builds now. Whoever leaves a
// demand signal calls it afterwards: a holder that only computes gives the gate
// no other occasion, and the build asked for would wait until it is done. A lane
// that is only kept (keepLaneFor) goes to a build that serves an edit now.
func (g *ViewBuildGate) promoteDemanded() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.grantNextLocked()
}

// promoteDemandedLocked also samples signals in the granting goroutine, so
// a release cannot overlook buffered demand merely because the waiting
// goroutine has not been scheduled yet. Compaction preserves background FIFO;
// promotions join the interactive tail and keep their original wait start.
func (g *ViewBuildGate) promoteDemandedLocked() {
	if g.promotableQueued == 0 {
		return
	}
	kept := g.background[:0]
	for _, waiter := range g.background {
		if waiter.promotionRequested == "" {
			waiter.promotionRequested = takeBuildDemand(waiter.demand, waiter.attempt)
		}
		if waiter.promotionRequested != "" && len(g.interactive) < g.interactiveLimit {
			g.promotableQueued--
			waiter.attempt.promotedLocked(waiter.promotionRequested, time.Now())
			waiter.demand = nil
			waiter.promotionRequested = ""
			waiter.priority = ViewBuildInteractive
			g.interactive = append(g.interactive, waiter)
			if len(g.interactive) > g.interactiveHighWater {
				g.interactiveHighWater = len(g.interactive)
			}
			g.requestYieldLocked()
			viewmetrics.AddGauge(viewmetrics.ViewBuildQueue, -1, viewBuildPriorityLabel(ViewBuildBackground))
			viewmetrics.AddGauge(viewmetrics.ViewBuildQueue, 1, viewBuildPriorityLabel(ViewBuildInteractive))
			continue
		}
		kept = append(kept, waiter)
	}
	clear(g.background[len(kept):])
	g.background = kept
}

// recordPriorityLocked counts a turn. A build the lane is kept for only comes back
// to the one it had: counted again, it would end the burst of interactive builds
// every time, and a steady stream of them would starve the background queue.
func (g *ViewBuildGate) recordPriorityLocked(build *buildAttempt, priority ViewBuildPriority, retirement bool) {
	if build != nil && build == g.keptFor {
		return
	}
	if priority == ViewBuildInteractive {
		if g.interactiveBurst < maxInteractiveBuildBurst {
			g.interactiveBurst++
		}
		return
	}
	g.interactiveBurst = 0
	g.lastBackgroundRetirement = retirement
}

// endFlip settles the priority of what a cycle does on its flip's grant once
// the flip has landed. The grant skipped the queue, so a demand promotion that
// only hurried the flip does not carry over: the rest is background work that
// can yield (NoteYieldable). It is interactive only while an edit waits for
// this checkout, which no queued build outranks (laneRank). It does nothing
// under any other grant.
func (g *ViewBuildGate) endFlip(editWaiting bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active && g.activeFlip {
		g.activePriority = ViewBuildBackground
		if editWaiting {
			g.activePriority = ViewBuildInteractive
		}
	}
}

// heldInteractive reports whether the lane is held at interactive priority. A
// background caller that has just been granted the lane learns from it that
// demand promoted it.
func (g *ViewBuildGate) heldInteractive() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active && g.activePriority == ViewBuildInteractive
}

// noteFlipBuild counts the turn of a cycle that goes on to build under the
// grant it took to flip a route: routing the commit layer is followed by the
// working-tree build. Requeueing for that build instead would hold the
// checkout's cycle lock through another wait. It does nothing under any other
// grant, or once the turn is counted.
func (g *ViewBuildGate) noteFlipBuild() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active && g.activeFlip {
		g.activeFlip = false
		g.recordPriorityLocked(g.activeAttempt, g.activePriority, false)
	}
}

func (w *viewBuildWaiter) promotable() bool {
	return w.demand != nil || w.attempt != nil && w.attempt.demand != nil || w.promotionRequested != ""
}

func takeBuildDemand(signal <-chan struct{}, a *buildAttempt) string {
	if a != nil && a.demand != nil {
		select {
		case cause := <-a.demand:
			return cause
		default:
		}
	}
	select {
	case <-signal:
		return "demand"
	default:
		return ""
	}
}

func (g *ViewBuildGate) recordDequeuedLocked(waiter *viewBuildWaiter) {
	if waiter.retirement {
		g.retirementQueued--
	}
	if waiter.flip {
		g.flipsQueued--
	}
	if waiter.priority == ViewBuildBackground && waiter.promotable() {
		g.promotableQueued--
	}
	priority := viewBuildPriorityLabel(waiter.priority)
	viewmetrics.AddGauge(viewmetrics.ViewBuildQueue, -1, priority)
	waited := time.Since(waiter.enqueuedAt)
	g.waitSamples++
	g.totalWait += waited
	if waited > g.maxWait {
		g.maxWait = waited
	}
	viewmetrics.Observe(viewmetrics.ViewBuildWaitSeconds, waited, priority)
}

var (
	countInteractiveGrant = viewmetrics.BindCounter(viewmetrics.ViewBuildAdmissionTotal, viewmetrics.BuildPriorityInteractive, viewmetrics.BuildAdmissionAdmitted)
	countBackgroundGrant  = viewmetrics.BindCounter(viewmetrics.ViewBuildAdmissionTotal, viewmetrics.BuildPriorityBackground, viewmetrics.BuildAdmissionAdmitted)
)

func (g *ViewBuildGate) recordAdmittedLocked(priority ViewBuildPriority) {
	if priority == ViewBuildInteractive {
		g.admittedInteractive++
		countInteractiveGrant()
	} else {
		g.admittedBackground++
		countBackgroundGrant()
	}
}

func (g *ViewBuildGate) recordRejectedLocked(priority ViewBuildPriority) {
	if priority == ViewBuildInteractive {
		g.rejectedInteractive++
	} else {
		g.rejectedBackground++
	}
	viewmetrics.Count(
		viewmetrics.ViewBuildAdmissionTotal,
		viewBuildPriorityLabel(priority),
		viewmetrics.BuildAdmissionRejected,
	)
}

func (g *ViewBuildGate) recordCanceledLocked(priority ViewBuildPriority) {
	if priority == ViewBuildInteractive {
		g.canceledInteractive++
	} else {
		g.canceledBackground++
	}
	viewmetrics.Count(
		viewmetrics.ViewBuildAdmissionTotal,
		viewBuildPriorityLabel(priority),
		viewmetrics.BuildAdmissionCanceled,
	)
}

func normalizeViewBuildPriority(priority ViewBuildPriority) ViewBuildPriority {
	if priority == ViewBuildInteractive {
		return priority
	}
	return ViewBuildBackground
}

func viewBuildPriorityLabel(priority ViewBuildPriority) string {
	if priority == ViewBuildInteractive {
		return viewmetrics.BuildPriorityInteractive
	}
	return viewmetrics.BuildPriorityBackground
}

func removeViewBuildWaiter(queue []*viewBuildWaiter, target *viewBuildWaiter) []*viewBuildWaiter {
	for i, waiter := range queue {
		if waiter != target {
			continue
		}
		copy(queue[i:], queue[i+1:])
		queue[len(queue)-1] = nil
		return queue[:len(queue)-1]
	}
	return queue
}

// retirementDemand samples coalesced promotions at quantum boundaries, not
// just on release. A background poll limits the hold but is not an edit.
func (g *ViewBuildGate) retirementDemand() (interactive, background bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.promoteDemandedLocked()
	return len(g.interactive) > 0, len(g.background) > 0
}

// interactiveWaiting reports an interactive build that waits for the lane and
// could take it, or could if the lane were not kept (keepLaneFor). NoteYieldable
// does not ask every background holder to yield to one, so a holder that waits
// for something else has to look for itself.
func (g *ViewBuildGate) interactiveWaiting() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.ContainsFunc(g.interactive, func(w *viewBuildWaiter) bool { return g.familyReadyLocked(w.family) })
}

func (g *ViewBuildGate) Stats() ViewBuildGateStats {
	if g == nil {
		return ViewBuildGateStats{Open: true}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	holder := g.holder
	if !g.active {
		holder = g.keptHolder
	}
	return ViewBuildGateStats{
		Open:                 g.open,
		Active:               g.active,
		InteractiveLimit:     g.interactiveLimit,
		BackgroundLimit:      g.backgroundLimit,
		InteractiveQueued:    len(g.interactive),
		BackgroundQueued:     len(g.background),
		InteractiveHighWater: g.interactiveHighWater,
		BackgroundHighWater:  g.backgroundHighWater,
		AdmittedInteractive:  g.admittedInteractive,
		AdmittedBackground:   g.admittedBackground,
		RejectedInteractive:  g.rejectedInteractive,
		RejectedBackground:   g.rejectedBackground,
		CanceledInteractive:  g.canceledInteractive,
		CanceledBackground:   g.canceledBackground,
		WaitSamples:          g.waitSamples,
		TotalWait:            g.totalWait,
		MaxWait:              g.maxWait,
		ActiveSince:          g.activeSince,
		Holder:               copyViewBuildLaneHolder(holder),
		YieldRequests:        g.yieldRequests,
		YieldRefusals:        g.yieldRefusals,
	}
}

func copyViewBuildLaneHolder(holder *ViewBuildLaneHolder) *ViewBuildLaneHolder {
	if holder == nil {
		return nil
	}
	copied := *holder
	return &copied
}

// Admitted reports whether daemon warmup has opened the build gate.
func (g *ViewBuildGate) Admitted() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.open
}

// FamilyReadinessEpoch returns the family's readiness epoch. Read it BEFORE
// reading the catalog evidence that a family's primary base is published, and
// pass it to MarkFamilyReady.
func (g *ViewBuildGate) FamilyReadinessEpoch(family string) uint64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.familyEpoch[family]
}

// MarkFamilyReady records that a family's own committed base is published, so
// builds for that family become eligible for the lane even while the global
// warmup latch is closed. It wakes any deferred waiter for the family and
// grants the lane if it is idle. The mark is refused (false) when the family's
// readiness was reset after epoch was read: the evidence may describe a primary
// that has since been replaced. Idempotent; a no-op once the latch is open.
func (g *ViewBuildGate) MarkFamilyReady(family string, epoch uint64) bool {
	if g == nil || family == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open {
		return true
	}
	if g.familyEpoch[family] != epoch || g.familyTurnover[family] > 0 {
		return false
	}
	if _, ok := g.familyReady[family]; ok {
		return true
	}
	if g.familyReady == nil {
		g.familyReady = make(map[string]struct{})
	}
	g.familyReady[family] = struct{}{}
	if ch, ok := g.familyWake[family]; ok {
		close(ch)
		delete(g.familyWake, family)
	}
	g.grantNextLocked()
	// A queued interactive waiter for this family just became eligible; if a
	// background build holds the lane, ask it to yield so the interactive work
	// runs (the yield path only fires for an eligible interactive waiter).
	g.requestYieldLocked()
	return true
}

// ResetFamilyReadiness revokes a family's early-admission bit when its primary
// graph changes: the replacement primary must publish its own committed base
// before builds for the family may bypass the global warmup latch again. Any
// coordinator already parked on the family's wake channel is woken so it
// re-checks eligibility (admissionWait re-seeds from the catalog); a coordinator
// created after the switch waits for the new primary instead of inheriting the
// old one's readiness.
func (g *ViewBuildGate) ResetFamilyReadiness(family string) {
	if g == nil || family == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.familyReady, family)
	// Bump the epoch so a mark whose evidence was read before this reset is
	// refused rather than resurrecting the replaced primary's readiness.
	if g.familyEpoch == nil {
		g.familyEpoch = make(map[string]uint64)
	}
	g.familyEpoch[family]++
	// Close the wake channel before dropping it. Deleting without closing would
	// strand a pre-reset waiter: MarkFamilyReady and Open only close channels
	// still in the map, so it would recover only on its next poll. A spurious
	// wake is harmless because eligibility is re-checked on every wake.
	if ch, ok := g.familyWake[family]; ok {
		close(ch)
		delete(g.familyWake, family)
	}
	if !g.open {
		g.revokeFamilyWaitersLocked(family)
	}
}

// BeginFamilyTurnover revokes a family's readiness for a primary move and
// fences it: no mark is accepted until the matching EndFamilyTurnover, because
// the catalog may still name the incumbent while the move is uncommitted.
func (g *ViewBuildGate) BeginFamilyTurnover(family string) {
	if g == nil || family == "" {
		return
	}
	// Fence before the reset, so no seed can mark between the two.
	g.mu.Lock()
	if g.familyTurnover == nil {
		g.familyTurnover = make(map[string]int)
	}
	g.familyTurnover[family]++
	g.mu.Unlock()
	g.ResetFamilyReadiness(family)
}

// EndFamilyTurnover lifts the fence BeginFamilyTurnover set, once the move has
// committed or failed. It bumps the epoch again, so evidence read during the
// move is refused, and wakes parked waiters to re-seed from the catalog.
func (g *ViewBuildGate) EndFamilyTurnover(family string) {
	if g == nil || family == "" {
		return
	}
	g.mu.Lock()
	if g.familyTurnover[family]--; g.familyTurnover[family] <= 0 {
		delete(g.familyTurnover, family)
	}
	g.mu.Unlock()
	g.ResetFamilyReadiness(family)
}

// revokeFamilyWaitersLocked drops a family's queued AcquireAdmittedForFamily
// waiters, which fail with ErrFamilyNotAdmitted instead of parking on the
// closed latch. Caller holds g.mu.
func (g *ViewBuildGate) revokeFamilyWaitersLocked(family string) {
	revoke := func(queue []*viewBuildWaiter) []*viewBuildWaiter {
		kept := queue[:0]
		for _, waiter := range queue {
			if waiter.admittedOnly && waiter.family == family && !waiter.canceled {
				g.recordDequeuedLocked(waiter)
				g.recordCanceledLocked(waiter.priority)
				waiter.revoked = true
				close(waiter.ready)
				continue
			}
			kept = append(kept, waiter)
		}
		for i := len(kept); i < len(queue); i++ {
			queue[i] = nil
		}
		return kept
	}
	g.interactive = revoke(g.interactive)
	g.background = revoke(g.background)
}

// AdmittedForFamily reports whether a build for the family may run: the global
// latch is open, or the family's own committed base is published.
func (g *ViewBuildGate) AdmittedForFamily(family string) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.familyReadyLocked(family)
}

// FamilyOpened is the channel a deferred family waiter blocks on: it is closed
// when the global latch opens OR the family's base becomes ready. An already
// eligible family gets an already-closed channel.
func (g *ViewBuildGate) FamilyOpened(family string) <-chan struct{} {
	if g == nil {
		return admittedChannel
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.familyReadyLocked(family) {
		return admittedChannel
	}
	return g.familyWakeChanLocked(family)
}

// familyReadyLocked reports eligibility under the mutex.
func (g *ViewBuildGate) familyReadyLocked(family string) bool {
	if g.open {
		return true
	}
	if family == "" {
		return false
	}
	_, ok := g.familyReady[family]
	return ok
}

// familyWakeChanLocked returns the channel that fires when the family becomes
// eligible, creating it on first use. A family-less waiter waits on the global
// opened channel. Caller holds g.mu.
func (g *ViewBuildGate) familyWakeChanLocked(family string) <-chan struct{} {
	if family == "" {
		return g.opened
	}
	if g.familyWake == nil {
		g.familyWake = make(map[string]chan struct{})
	}
	ch, ok := g.familyWake[family]
	if !ok {
		ch = make(chan struct{})
		g.familyWake[family] = ch
	}
	return ch
}

func (g *ViewBuildGate) Opened() <-chan struct{} {
	if g == nil {
		return admittedChannel
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.opened
}

var admittedChannel = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// repairAllowed reports whether a type-check repair may start: the lane is free,
// not kept for another build (keepLaneFor), no commit build is on its way back
// into it, and the rest after the last repair is over.
func (g *ViewBuildGate) repairAllowed(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.repairAllowedLocked(now)
}

func (g *ViewBuildGate) repairAllowedLocked(now time.Time) bool {
	return !g.active && g.keptFor == nil && len(g.commitPass) == 0 && len(g.interactive) == 0 && len(g.background) == 0 && !now.Before(g.repairsRest)
}

// restRepairs lets no type-check repair start before until.
func (g *ViewBuildGate) restRepairs(until time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until.After(g.repairsRest) {
		g.repairsRest = until
	}
}
