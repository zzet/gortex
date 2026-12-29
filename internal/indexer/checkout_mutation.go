package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
)

// ErrCheckoutMutationStale means the view used to prepare an edit is no longer
// the current writable checkout. No disk write has been admitted by Prepare.
var ErrCheckoutMutationStale = errors.New("indexer: checkout mutation view is stale")

// ErrCheckoutMutationRouteMoved is an admission refused because the route the
// caller selected, or the primary base under its commit layer, moved after
// the selection — a rebuild published, a base advance applied. It says
// nothing about the working copy: HEAD and disk comparisons refuse separately
// as ErrCheckoutMutationStale (disk motion has its own typed identity). The caller may select the view again and retry
// admission. It is ErrCheckoutMutationStale too.
var ErrCheckoutMutationRouteMoved = fmt.Errorf("%w: the selected route moved", ErrCheckoutMutationStale)

// ErrCheckoutMutationDiskMoved means HEAD still matches the routed commit,
// but the working-copy fingerprint changed before it was published. Admission
// may recompose and select a fresh view before reading an edit's target.
// Prepare still refuses this error without replaying a prepared edit.
var ErrCheckoutMutationDiskMoved = fmt.Errorf("%w: checkout disk changed; wait for a fresh view and retry", ErrCheckoutMutationStale)

// ErrCheckoutMutationPending means a disk mutation has not yet reached a fresh
// routed generation. It does not mean the disk mutation was rolled back.
var ErrCheckoutMutationPending = errors.New("indexer: checkout mutation refresh is pending")

// ErrCheckoutMutationBusy reports work that ran out of the caller's budget or
// found a queue full, with the stage named. At admission, before source is
// written, that is this checkout's cycle lock or the lock-free snapshot
// pre-check that runs while the lock is held; in the synchronous Refresh,
// after the disk commit, it is the shared build lane. Retry once the active
// work releases what it holds; no primary fallback writes. A Refresh that
// gave up leaves its withdrawn route for Close to reschedule.
var ErrCheckoutMutationBusy = errors.New("indexer: checkout mutation lane is busy; retry")

// CheckoutMutation owns one checkout's route lock for a source edit; it takes
// the shared build lane only inside Refresh, for the length of that build.
// Callers must Close it on every exit, including dry runs. It never writes
// source itself and must not be used to update the primary corpus.
type CheckoutMutation struct {
	physicalOnly    bool
	physicalBatch   *physicalBatchLease
	byteDemandHeld  bool
	mu              sync.Mutex
	coordinator     *CheckoutCoordinator
	checkout        store_sqlite.Checkout
	rootInfo        os.FileInfo
	route           store_sqlite.CheckoutRoute
	refusalOwner    *CheckoutLifecycle
	refusalWitness  checkoutMutationRefusalWitness
	recovery        bool
	prepared        bool
	fresh           bool
	closed          bool
	refreshQueued   bool
	refreshReserved bool
	snapshotPinned  bool
	// admittedHead is the HEAD evidence taken at admission, without running
	// git; the write's sample is refused when HEAD moved since (a branch
	// switch or a commit between admission and the write). Unusable evidence
	// makes admission sample instead, as it always did.
	admittedHead gitstate.HeadEvidence
	headRef      string
	headCommit   string
	headTree     string
	// receipt is this lease's authority over the routed dirty generation it
	// withdraws and republishes. Exactly one output generation per mutation.
	receipt    *OutputMutationReceipt
	receiptErr error
}

// lifecycleOutputAuthority resolves the process authority a checkout mutation
// admits through. It is the MultiIndexer's — the same one every generation-zero
// lane resolves to — so a checkout source edit and a legacy corpus mutation are
// ordered by one authority rather than two.
func lifecycleOutputAuthority(l *CheckoutLifecycle) *OutputGenerationAuthority {
	if l == nil || l.mi == nil {
		return defaultOutputGenerationAuthority()
	}
	return l.mi.outputGenerationAuthority()
}

// BeginCheckoutMutation admits a source edit against the exact checkout route
// the caller materialized. It changes neither disk nor catalog: a dry run may
// simply close the lease. Prepare samples the working copy right before the
// write; admission also samples when it has to wait for the cycle lock (the
// lock-free stale pre-check) or cannot pin HEAD through its file identities.
//
// Admission takes only this checkout's cycle lock, never the daemon's one
// physical build lane. A lease builds nothing on its own: Prepare withdraws a
// route and EnqueueRefresh hands publication to the coordinator loop, so the
// lane would only make every edit wait for whichever checkout happens to be
// building. The one lease operation that does build, Refresh, queues for the
// lane itself. Lock then lane is the order every builder uses (the
// coordinator's cycle and RehomeTo included), so nothing that owns the lane
// ever waits for this lock.
//
// Admission waits until the caller deadline or coordinator shutdown, without a
// separate admission timeout. Dry runs take the same lease to validate the exact
// route; they may therefore also wait behind this checkout's
// own work in progress (an explicit reindex of a tree the edit still matches,
// say), but not behind another checkout's. A tree the coordinator is rebuilding
// for is refused as stale before any wait. A checkout with no coordinator
// registered yet (a daemon still activating it, or a rehome in flight) is
// waited for, bounded (awaitMutationCoordinator), and refused only if none
// appears.
func (l *CheckoutLifecycle) BeginCheckoutMutation(ctx context.Context, checkoutID, expectedRoot string, expectedRouteEpoch int64) (*CheckoutMutation, error) {
	return l.beginCheckoutMutation(ctx, checkoutID, expectedRoot, expectedRouteEpoch, "", nil)
}

// BeginCheckoutMutationAtView preserves ordinary admission and additionally
// carries a caller's already-materialized exact route/incarnation. Only refusal
// policy uses this proof when admission cannot reach its own route check; it
// does not replace any source admission/identity/snapshot guard.
func (l *CheckoutLifecycle) BeginCheckoutMutationAtView(ctx context.Context, checkoutID, expectedRoot, incarnation string, route store_sqlite.CheckoutRoute) (*CheckoutMutation, error) {
	return l.beginCheckoutMutation(ctx, checkoutID, expectedRoot, route.RouteEpoch, incarnation, &route)
}

func (l *CheckoutLifecycle) beginCheckoutMutation(ctx context.Context, checkoutID, expectedRoot string, expectedRouteEpoch int64, incarnation string, selected *store_sqlite.CheckoutRoute) (_ *CheckoutMutation, resultErr error) {
	if l == nil || l.catalog == nil || checkoutID == "" || expectedRoot == "" || expectedRouteEpoch <= 0 {
		return nil, fmt.Errorf("%w: exact checkout identity and route epoch are required", ErrCheckoutMutationStale)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkout, found, err := l.catalog.GetCheckout(ctx, checkoutID)
	if err != nil {
		return nil, checkoutMutationDeadlineBusy(ctx, err)
	}
	if !found || !sameMutationRoot(checkout.RootPath, expectedRoot) {
		return nil, fmt.Errorf("%w: checkout root changed", ErrCheckoutMutationStale)
	}
	witness := l.mutationRefusalWitness(checkout, expectedRouteEpoch)
	defer func() {
		resultErr = checkoutMutationDeadlineBusy(ctx, resultErr)
		if selected != nil && selected.CheckoutID == checkoutID && checkout.Incarnation == incarnation {
			// Deeper admission evidence wins over selection evidence. Never
			// fetch a replacement row after the failure to fill this gap.
			resultErr = withMutationRefusalRoute(resultErr, *selected)
		}
		resultErr = l.captureMutationRefusalError(resultErr, witness)
	}()
	rootInfo, err := checkoutRootFileInfo(checkout.RootPath)
	if err != nil || !rootInfo.IsDir() {
		return nil, fmt.Errorf("%w: checkout root is unavailable", ErrCheckoutMutationStale)
	}
	c, closing := l.awaitMutationCoordinator(ctx, checkoutID)
	if c == nil || closing || !sameMutationRoot(c.root, expectedRoot) {
		return nil, fmt.Errorf("%w: checkout coordinator is not available; retry after activation", ErrCheckoutMutationStale)
	}
	if !c.admitSourceMutation() {
		return nil, fmt.Errorf("%w: checkout coordinator is closing", ErrCheckoutMutationStale)
	}
	admitted := true
	defer func() {
		if admitted {
			c.releaseSourceMutation()
		}
	}()

	waitCtx, cancel := checkoutMutationContext(ctx, c.lifetimeContext())
	defer cancel()
	// A free lock is taken at once and everything is validated under it, as
	// before. A held lock means this checkout's coordinator is queued for the
	// lane or building, and while that rebuild is pending the route still
	// serves the last coherent generation: reads look exact and an edit gets
	// this far, but the lock is held for the whole wait and the edit would be
	// refused as stale the moment it got the lock anyway. So before waiting,
	// admission checks lock-free whether the tree still matches the routed
	// view and refuses a stale one now. Prepare's sample, under the lock,
	// stays the authority.
	if !c.cycleMu.TryLock() {
		if err := c.refuseStaleAdmission(gitstate.WithUrgentSample(waitCtx), expectedRouteEpoch); err != nil {
			return nil, err
		}
		finishWait := BeginPublicationWait(ctx, checkoutID, "checkout_cycle_lock")
		err := acquireCycleLock(waitCtx, c)
		finishWait()
		if err != nil {
			return nil, checkoutMutationAdmissionError(waitCtx, "checkout cycle lock", err)
		}
	}
	cycleOwned := true
	defer func() {
		if cycleOwned {
			c.cycleMu.Unlock()
		}
	}()
	StampPublicationPhase(ctx, PublicationMutationLocked)
	m, err := l.admitCheckoutMutationLocked(waitCtx, c, checkout, rootInfo, expectedRouteEpoch)
	if err != nil {
		return nil, err
	}
	admitted, cycleOwned = false, false // Close now owns every acquired resource.
	l.clearMutationRefusalOnAdmission(witness, m)
	return m, nil
}

// admitCheckoutMutationLocked is the ordinary mutation's unchanged checked
// admission after cycleMu is owned. The caller owns source admission and
// cycleMu on error; a returned mutation owns both until Close.
func (l *CheckoutLifecycle) admitCheckoutMutationLocked(ctx context.Context, c *CheckoutCoordinator, checkout store_sqlite.Checkout, rootInfo os.FileInfo, expectedRouteEpoch int64) (_ *CheckoutMutation, resultErr error) {
	m := &CheckoutMutation{coordinator: c, checkout: checkout, rootInfo: rootInfo}
	if err := m.validateCheckout(ctx); err != nil {
		return nil, err
	}
	route, found, err := c.catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
	if err == nil && (!found || route.State != store_sqlite.RouteActive || route.RouteEpoch != expectedRouteEpoch || route.CommitGenerationID <= 0 || route.DirtyGenerationID <= 0) {
		err = fmt.Errorf("%w: checkout route changed; read the current exact view and retry", ErrCheckoutMutationRouteMoved)
	}
	if err != nil {
		return nil, err
	}
	m.route = route
	defer func() { resultErr = withMutationRefusalRoute(resultErr, route) }()
	// Catalog motion is retryable regardless of whether this layout can pin
	// HEAD without git. Refuse it before sampling; the fallback sample checks
	// the layers again to cover a base publication racing that sample.
	if _, err := c.checkRouteLayers(ctx, route); err != nil {
		return nil, err
	}
	// When HEAD's file identities are usable, admission needs no working-copy
	// sample of its own. It pins HEAD through the files that decide it (no
	// git). The working copy is proved once,
	// by the sample Prepare takes immediately before the write: that sample
	// begins after the request arrived and after the caller computed its
	// edit, so it proves everything an admission sample would and more, and
	// an edit pays for one sample before its write instead of two. A tree
	// already stale here is refused there, before any byte is written; a dry
	// run, which never prepares, validates the route, HEAD's files and the
	// checkout identity only.
	m.admittedHead = c.sampler.CaptureHeadEvidence()
	if !m.admittedHead.Usable() {
		// HEAD cannot be pinned without git on this layout: sample now, so
		// the write's sample is compared with a HEAD read at admission.
		since := freshRequestSince(ctx, time.Now())
		if err := m.validateSnapshot(ctx, since); err != nil {
			return nil, err
		}
	}
	// The lease names exactly one output generation: this checkout's routed
	// DIRTY generation, the one Prepare withdraws and Refresh republishes. The
	// receipt is opened last, under the cycle lock, so its issue order is the
	// order edits are admitted for this checkout; Close settles it.
	receipt, err := lifecycleOutputAuthority(l).Begin(ctx, OutputEntryCheckoutSourceMutation, OutputMutationTarget{
		Kind:        OutputGenerationCheckout,
		OwnerKey:    "checkout:" + checkout.CheckoutID,
		CheckoutID:  checkout.CheckoutID,
		Incarnation: checkout.Incarnation,
		Generation:  route.DirtyGenerationID,
	})
	if err != nil {
		return nil, err
	}
	m.receipt = receipt
	StampPublicationPhase(ctx, PublicationMutationAdmitted)
	return m, nil
}

// Receipt reports this lease's output-generation receipt, nil once Close has
// settled it.
func (m *CheckoutMutation) Receipt() *OutputMutationReceipt {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.receipt
}

// ReceiptError reports why a fulfilled edit could not fulfil its generation —
// ErrOutputMutationReceiptSuperseded when a newer mutation for this checkout
// took the authority over. Nil when the lease settled cleanly.
func (m *CheckoutMutation) ReceiptError() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.receiptErr
}

// receiptStillCurrent is the PREVENTIVE half of the output-generation fence on
// the checkout lane: a lease whose routed dirty generation a newer mutation
// already took over is refused before it withdraws the route or republishes,
// so no byte of that generation moves under lost authority. Caller holds m.mu.
//
// Check before withdrawing the route, at each physical batch boundary, and
// before publication. Synchronous Refresh also checks after acquiring the
// shared build gate: an earlier check cannot cover an unbounded wait.
//
// In today's production shape this can only refuse work in a shape the cycle
// lock does not already exclude — BeginCheckoutMutation holds c.cycleMu from
// admission through Close, so two live receipts for one "checkout:<id>" owner
// do not overlap. The check exists so the invariant survives the lease
// outliving that lock (asynchronous publication), rather than being an
// accidental property of the current locking.
//
// LIMITATION: the asynchronous route (Prepare -> disk write -> EnqueueRefresh
// -> Close) hands the republish to the coordinator loop, which runs after this
// lease is gone. Close abandons the receipt there, correctly — this lease
// fulfilled no generation — but the republish that follows carries no receipt
// of its own. Covering it means carrying the generation identity into
// enqueueCheckoutRefresh (internal/indexer/checkout_refresh.go) and the
// coordinator loop (checkout_coordinator.go), neither of which this item owns.
func (m *CheckoutMutation) receiptStillCurrent() error {
	if m.receipt == nil || !m.receipt.Superseded() {
		return nil
	}
	err := fmt.Errorf("%w: checkout %q generation %d was taken over by a newer mutation",
		ErrOutputMutationReceiptSuperseded, m.checkout.CheckoutID, m.receipt.Target().Generation)
	if m.physicalBatch != nil {
		return physicalBatchAdmissionError(err)
	}
	return err
}

// Prepare withdraws the old dirty generation immediately before the disk
// commit. It is idempotent until Refresh or EnqueueRefresh; failures and dry
// runs must not call it. Already-pinned readers retain their immutable view.
func (m *CheckoutMutation) Prepare(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.physicalBatch != nil && m.recovery {
		return ErrCheckoutMutationStale
	}
	return m.prepareLocked(ctx)
}

func (m *CheckoutMutation) prepareLocked(ctx context.Context) error {
	if m.closed || m.fresh || m.refreshQueued {
		return fmt.Errorf("%w: mutation lease is no longer writable", ErrCheckoutMutationStale)
	}
	if m.prepared {
		return nil
	}
	if err := m.receiptStillCurrent(); err != nil {
		return err
	}
	ctx, cancel := checkoutMutationContext(ctx, m.coordinator.lifetimeContext())
	defer cancel()
	if m.physicalBatch != nil {
		if err := m.validatePhysicalBatchLocked(ctx); err != nil {
			return err
		}
	} else if err := m.validateCheckout(ctx); err != nil {
		return err
	} else if m.physicalOnly {
		if err := m.validatePhysicalRoute(ctx); err != nil {
			return err
		}
	} else {
		// The lease's one working-copy sample before the write, taken fresh: a
		// tree that was stale at admission, or an external writer between
		// admission and the disk commit (while the caller computed its edit from
		// the routed view), is refused before any byte is written. The ticket
		// transfers the lease's HEAD and committed bytes to the serving cycle,
		// which takes the first sample after the write.
		// Any sample begun from here on will do, so one another caller starts
		// while this one waits for the sampling lease is shared, not repeated.
		if err := m.validateSnapshot(ctx, time.Now()); err != nil {
			// Policy is published only by a caller that also proves the operation
			// wrote nothing. A batch may already have committed another file.
			return m.prepareRefusal(ctx, err)
		}
	}
	StampPublicationPhase(ctx, PublicationWriteValidated)
	if err := m.coordinator.reserveCheckoutRefresh(); err != nil {
		return err
	}
	m.refreshReserved = true
	// With chaining on, the generation the lease withdraws is the natural
	// parent of the edit's own build: file it in the reuse cache (so the
	// withdrawal owes it no retirement) and remember it as the preferred
	// parent, or the build that follows would find no routed top and go
	// direct.
	withdrawn := m.coordinator.holdWithdrawnDirty(ctx, m.route)
	if m.route.DirtyGenerationID > 0 {
		if err := m.coordinator.clearDirtySlot(ctx, &m.route); err != nil {
			m.coordinator.releaseCheckoutRefreshReservation()
			m.refreshReserved = false
			stale := ErrCheckoutMutationStale
			if errors.Is(err, errRouteMoved) {
				stale = ErrCheckoutMutationRouteMoved
			}
			return fmt.Errorf("%w: withdraw dirty route: %w", stale, err)
		}
		// The withdrawn layer is the last working tree the route published.
		// Record it with the route the withdrawal left, so a reader of this
		// checkout's acknowledged edits can compose them over it until the
		// edit's build republishes.
		if withdrawn > 0 {
			m.coordinator.recordWithdrawnWorkingTree(WithdrawnWorkingTree{
				CheckoutID:        m.checkout.CheckoutID,
				Incarnation:       m.checkout.Incarnation,
				Route:             m.route,
				DirtyGenerationID: withdrawn,
			})
		}
	}
	m.coordinator.setPreferredDirtyParent(withdrawn, "withdrawn by a checkout mutation")
	m.prepared = true
	StampPublicationPhase(ctx, PublicationRouteWithdrawn)
	return nil
}

func (m *CheckoutMutation) validatePhysicalRoute(ctx context.Context) error {
	route, found, err := m.coordinator.catalog.GetCheckoutRoute(ctx, m.checkout.CheckoutID)
	if err != nil {
		return err
	}
	if found && route.State == store_sqlite.RouteRetired {
		return fmt.Errorf("%w: checkout route retired", ErrCheckoutMutationStale)
	}
	if m.route.DirtyGenerationID > 0 {
		if !found || route != m.route {
			return fmt.Errorf("%w: checkout route changed before write", ErrCheckoutMutationStale)
		}
	} else if found && route.State == store_sqlite.RouteActive && route.DirtyGenerationID > 0 {
		return fmt.Errorf("%w: checkout route changed before write", ErrCheckoutMutationStale)
	}
	return nil
}

func checkoutMutationAdmissionError(ctx context.Context, stage string, err error) error {
	// Preserve the retry diagnosis and the deadline identity for a wait that
	// ran out. Explicit cancellation (including coordinator shutdown) remains
	// cancellation, rather than a retryable lane-busy error.
	if errors.Is(err, ErrViewBuildQueueFull) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: waiting for %s: %w", ErrCheckoutMutationBusy, stage, err)
	}
	return err
}

// checkoutMutationDeadlineBusy reports the end of the caller's deadline during any
// step of admission as the busy refusal a wait for the lock gives, so that the
// caller can retry. A proof that the checkout moved on stays what it is.
func checkoutMutationDeadlineBusy(ctx context.Context, err error) error {
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() == nil ||
		errors.Is(err, ErrCheckoutMutationBusy) || errors.Is(err, ErrCheckoutMutationStale) {
		return err
	}
	return checkoutMutationAdmissionError(ctx, "checkout admission", err)
}

// Refresh publishes the edited checkout through its sparse coordinator, never
// through the primary's incremental indexer. Nil error promises an active route
// containing both resulting generations. A failure leaves a retry to Close.
//
// This is the one lease operation that builds, so it is the one that queues
// for the shared build lane. It queues while holding the cycle lock, the same
// lock-then-lane order the coordinator's own builds use. A wait that runs out
// reports the same busy identity and stage admission used to, and leaves the
// withdrawn route for Close to retry.
func (m *CheckoutMutation) Refresh(ctx context.Context) (out CheckoutCycle, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !m.prepared || m.refreshQueued || m.physicalBatch != nil {
		return CheckoutCycle{}, fmt.Errorf("%w: no prepared checkout mutation", ErrCheckoutMutationStale)
	}
	// Preventive: a lease that lost its generation does not republish it.
	if err := m.receiptStillCurrent(); err != nil {
		return CheckoutCycle{}, err
	}
	ctx, cancel := checkoutMutationContext(ctx, m.coordinator.lifetimeContext())
	defer cancel()
	if err := m.validateCheckout(ctx); err != nil {
		return CheckoutCycle{}, err
	}
	m.coordinator.cancelDirtyChainCompaction(compactionYieldCheckoutMutation)
	laneQueued := time.Now()
	laneBefore := m.coordinator.gate.Stats()
	finishWait := BeginPublicationWait(ctx, m.checkout.CheckoutID, "shared_build_lane")
	ctx = m.coordinator.gate.withAttempt(ctx, "checkout_mutation", m.checkout.CheckoutID, nil)
	releaseLane, err := m.coordinator.gate.AcquireForFamily(ctx, ViewBuildInteractive, m.coordinator.familyID)
	finishWait()
	if err != nil {
		return CheckoutCycle{}, checkoutMutationAdmissionError(ctx, "shared view-build gate", err)
	}
	// The same admission record a loop cycle keeps: how long the lease waited
	// for the lane, and what held it when it queued.
	admission := cycleAdmission{Lane: time.Since(laneQueued)}
	if laneBefore.Active {
		admission.LaneHeldBy = laneBefore.Holder
		if admission.LaneHeldBy == nil {
			admission.LaneHeldBy = &ViewBuildLaneHolder{Kind: "undeclared", Since: laneBefore.ActiveSince}
		}
	}
	defer releaseLane()
	defer func() { attemptFrom(ctx).finish(&out, err) }()
	defer m.coordinator.gate.NoteHolder(ViewBuildLaneHolder{
		Kind: "checkout_mutation", CheckoutID: m.checkout.CheckoutID,
		Priority: viewBuildPriorityLabel(ViewBuildInteractive), Generation: m.route.DirtyGenerationID,
	})()
	// The receipt must cover the REPUBLISH, not merely the lease. Acquiring the
	// shared build gate blocks — that is the whole reason Refresh is the one
	// lease operation that queues — so the check at the top of this method was
	// taken before an unbounded wait. Re-check here, after the gate and
	// immediately before the build that publishes the new generations: a lease
	// whose generation a newer mutation took over during the wait must not
	// publish over that newer decision.
	if err := m.receiptStillCurrent(); err != nil {
		return CheckoutCycle{}, err
	}
	// An edit's republish: its build takes the interactive shadow-admission
	// budget (shadowAdmissionWaitFor), which the lease's context does not
	// otherwise announce (it carries no refresh ticket).
	out = m.coordinator.reconcile(withInteractiveBuild(ctx))
	out.Admission = admission
	recordCoordinatorCycle(out)
	m.coordinator.logSlowAdmission("synchronous checkout mutation", 0, admission)
	if out.CompactionScheduled {
		m.coordinator.scheduleDirtyChainCompaction(out)
	}
	if out.Err != nil {
		return out, out.Err
	}
	if out.Rescheduled || out.Deferred || out.CommitGenerationID <= 0 || out.DirtyGenerationID <= 0 {
		return out, ErrCheckoutMutationPending
	}
	route, found, err := m.coordinator.catalog.GetCheckoutRoute(ctx, m.checkout.CheckoutID)
	if err != nil {
		return out, err
	}
	if !found || route.State != store_sqlite.RouteActive || route.CommitGenerationID != out.CommitGenerationID || route.DirtyGenerationID != out.DirtyGenerationID {
		return out, ErrCheckoutMutationPending
	}
	m.route, m.fresh = route, true
	m.coordinator.holdTypecheckRepair()
	return out, nil
}

// settleReceipt fulfils or abandons this lease's receipt exactly once, and
// records a refused fulfilment on the lease. Caller holds m.mu.
//
// A lease that reached a fresh route fulfils its generation; anything else — a
// dry run, a failed callback, a withdrawn route left for retry, a publication
// handed to the coordinator loop — did not, and must not claim it. A fulfilment
// refused as superseded is reported and rescheduled, never swallowed.
func (m *CheckoutMutation) settleReceipt() {
	if m.receipt == nil {
		return
	}
	receipt := m.receipt
	m.receipt = nil
	if !m.fresh {
		receipt.Abandon()
		return
	}
	if err := receipt.Complete(); err != nil {
		m.receiptErr = err
		m.coordinator.Signal("checkout mutation receipt was superseded")
	}
}

// Close releases a lease once. Any prepared edit that did not reach a fresh
// route is rescheduled, including a callback error or a partially applied write.
func (m *CheckoutMutation) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	if m.refreshReserved {
		m.coordinator.releaseCheckoutRefreshReservation()
		m.refreshReserved = false
	}
	// A queued refresh ticket already woke the loop without a quiet window; a
	// second, debounced signal would only schedule a redundant settle cycle a
	// window later.
	if m.prepared && !m.fresh && !m.refreshQueued {
		m.coordinator.Signal("source mutation needs a dirty generation refresh")
	}
	// The settle stays here rather than moving into Refresh. Close is the only
	// point that knows whether this lease fulfilled anything: the asynchronous
	// route hands publication to the coordinator loop and fulfils nothing, and
	// keeping the receipt live from admission through Close is what makes a
	// CONCURRENT newer edit for this checkout supersede this one instead of
	// interleaving with it. What Refresh gained is the fence itself — the
	// receipt is re-validated after the build gate and immediately before the
	// republish — so a superseded receipt cannot publish even though it settles
	// later.
	m.settleReceipt()
	refreshQueued, demandHeld := m.refreshQueued, m.byteDemandHeld
	m.byteDemandHeld = false
	var remaining int
	if demandHeld {
		remaining = m.coordinator.decrementByteDemand()
	}
	m.coordinator.cycleMu.Unlock()
	if demandHeld && remaining == 0 {
		m.coordinator.wakeAfterPhysicalDemand(refreshQueued)
	}
	m.coordinator.releaseSourceMutation()
}

func (m *CheckoutMutation) validateCheckout(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	checkout, found, err := m.coordinator.catalog.GetCheckout(ctx, m.checkout.CheckoutID)
	if err != nil {
		return err
	}
	if !found || !physicalCheckoutEligible(checkout, m.checkout.RootPath, m.checkout.Incarnation) {
		return fmt.Errorf("%w: checkout identity or availability changed", ErrCheckoutMutationStale)
	}
	info, err := checkoutRootFileInfo(checkout.RootPath)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%w: checkout root is unavailable", ErrCheckoutMutationStale)
	}
	if !os.SameFile(m.rootInfo, info) {
		return fmt.Errorf("%w: checkout root was replaced", ErrCheckoutMutationStale)
	}
	return nil
}

func sameMutationRoot(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	// Only identical spellings are equal unresolved: EqualPaths folds case, and
	// on a case-sensitive volume one of two such names can be a link.
	if a == b {
		return true
	}
	if resolved, err := pathkey.EvalSymlinks(a); err == nil {
		a = resolved
	}
	if resolved, err := pathkey.EvalSymlinks(b); err == nil {
		b = resolved
	}
	return pathkey.EqualPaths(a, b)
}

type checkoutMutationSampleFailure struct{ err error }

func (e *checkoutMutationSampleFailure) Error() string { return e.err.Error() }
func (e *checkoutMutationSampleFailure) Unwrap() error { return e.err }

// An unchanged route epoch does not imply unchanged disk: external editors and
// git can run before the watcher reconciles. Refuse their newer state instead
// of applying symbol offsets from the previously materialized generation.
//
// since bounds the sample: any sample whose git status began at or after it
// will do (DirtySampler.SampleSince); zero takes a new one.
func (m *CheckoutMutation) validateSnapshot(ctx context.Context, since time.Time) error {
	c := m.coordinator
	// The edit's own sample: served before, and never queued behind, a
	// background sample of this checkout (gitstate.WithUrgentSample).
	ctx = gitstate.WithUrgentSample(ctx)
	sample, err := sampleMutationAdmission(ctx, c.sampler, since)
	if err != nil {
		// Preserve the existing typed refusal/receipt while distinguishing
		// unknown sampling I/O from an observed stale working-copy snapshot.
		return &checkoutMutationSampleFailure{err: fmt.Errorf("%w: sample checkout: %w", ErrCheckoutMutationStale, err)}
	}
	StampPublicationPhase(ctx, PublicationWriteSampled)
	if err := c.checkRoutedSnapshot(ctx, m.route, sample); err != nil {
		return err
	}
	if m.snapshotPinned && (m.headRef != sample.HeadRef || m.headCommit != sample.HeadCommit || m.headTree != sample.HeadTree) {
		return fmt.Errorf("%w: checkout HEAD changed since source admission", ErrCheckoutMutationStale)
	}
	if !m.snapshotPinned && m.admittedHead.Usable() && !m.admittedHead.Unchanged() {
		return fmt.Errorf("%w: checkout HEAD changed since source admission", ErrCheckoutMutationStale)
	}
	m.snapshotPinned = true
	m.headRef, m.headCommit, m.headTree = sample.HeadRef, sample.HeadCommit, sample.HeadTree
	return nil
}

// checkRoutedSnapshot refuses a sample the routed generations do not describe:
// a HEAD the commit layer was not built for, or a working tree whose dirty
// fingerprint the dirty layer does not carry. Under the cycle lock it is the
// authority; refuseStaleAdmission also runs it lock-free so an edit does not
// queue behind the very rebuild that makes it stale.
func (c *CheckoutCoordinator) checkRoutedSnapshot(ctx context.Context, route store_sqlite.CheckoutRoute, sample gitstate.DirtySnapshot) error {
	layers, err := c.checkRouteLayers(ctx, route)
	if err != nil {
		return err
	}
	if !c.routedCommitLayerFor(layers.commit, layers.base, sample.HeadTree) {
		return fmt.Errorf("%w: checkout HEAD changed", ErrCheckoutMutationStale)
	}
	if layers.dirty.LowerViewFingerprint != sample.Fingerprint {
		return ErrCheckoutMutationDiskMoved
	}
	return nil
}

// routeLayers is what checkRouteLayers read: the primary base the route's
// commit layer must be built over, and the route's two servable layers.
type routeLayers struct {
	base   primaryBase
	commit store_sqlite.ViewGeneration
	dirty  store_sqlite.ViewGeneration
}

// checkRouteLayers is the catalog half of checkRoutedSnapshot, the half that
// needs no working-copy sample: both routed layers are servable, the commit
// layer belongs to the current (or pinned) primary base's graph, and the
// working-tree layer is rooted at it, directly or through a chain of this
// checkout's working-tree generations. Admission runs it alone; the write's
// sample runs it again with the comparisons that need the sample. Catalog
// incompatibility is route motion, including when called by sampled or
// lock-free admission; catalog read errors retain their original identity.
func (c *CheckoutCoordinator) checkRouteLayers(ctx context.Context, route store_sqlite.CheckoutRoute) (routeLayers, error) {
	var layers routeLayers
	base, err := c.primaryBase(ctx)
	if err != nil {
		return layers, err
	}
	routedBase, pinned, err := c.pinnedBaseFor(ctx, base, route)
	if err != nil {
		return layers, err
	}
	if pinned {
		base = routedBase
	}
	commit, found, err := c.catalog.GetViewGeneration(ctx, route.CommitGenerationID)
	if err != nil {
		return layers, err
	}
	// The commit layer must be the one this base builds for the tree it
	// names; whether that tree is still HEAD's is the sample's question.
	if !found || !servableGeneration(commit.State) || route.GraphID != base.graphID ||
		!c.routedCommitLayerFor(commit, base, commit.TreeOID) {
		return layers, fmt.Errorf("%w: checkout commit layer or primary base changed", ErrCheckoutMutationRouteMoved)
	}
	dirty, found, err := c.catalog.GetViewGeneration(ctx, route.DirtyGenerationID)
	if err != nil {
		return layers, err
	}
	if !found || !servableGeneration(dirty.State) {
		return layers, fmt.Errorf("%w: checkout dirty layer changed; read the current exact view and retry", ErrCheckoutMutationRouteMoved)
	}
	rooted, err := c.dirtyRootedAtCommit(ctx, dirty, commit)
	if err != nil {
		return layers, err
	}
	if !rooted {
		return layers, fmt.Errorf("%w: checkout dirty layer changed; read the current exact view and retry", ErrCheckoutMutationRouteMoved)
	}
	layers.base, layers.commit, layers.dirty = base, commit, dirty
	return layers, nil
}

// refuseStaleAdmission is the lock-free half of admission's snapshot check. It
// reads the route the caller materialized and the checkout's disk state
// without holding the cycle lock, so a stale tree is refused at once instead
// of after the coordinator's queued build. A route that is not active at the
// expected epoch is the same refusal the locked check would give.
func (c *CheckoutCoordinator) refuseStaleAdmission(ctx context.Context, expectedRouteEpoch int64) (resultErr error) {
	route, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil {
		return err
	}
	if !found || route.State != store_sqlite.RouteActive || route.RouteEpoch != expectedRouteEpoch || route.CommitGenerationID <= 0 || route.DirtyGenerationID <= 0 {
		return fmt.Errorf("%w: checkout route changed; read the current exact view and retry", ErrCheckoutMutationRouteMoved)
	}
	defer func() { resultErr = withMutationRefusalRoute(resultErr, route) }()
	if _, err := c.checkRouteLayers(ctx, route); err != nil {
		return err
	}
	if c.beforeAdmissionPrecheckSample != nil {
		c.beforeAdmissionPrecheckSample()
	}
	sample, err := sampleMutationAdmission(ctx, c.sampler, time.Time{})
	if err != nil {
		// A deadline that runs out inside the git call is the caller's
		// budget ending during admission, not a stale tree: report it the way
		// a wait for the lock reports it, stage included.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return checkoutMutationAdmissionError(ctx, "checkout snapshot pre-check", ctxErr)
		}
		return &checkoutMutationSampleFailure{err: fmt.Errorf("%w: sample checkout: %w", ErrCheckoutMutationStale, err)}
	}
	err = c.checkRoutedSnapshot(ctx, route, sample)
	if errors.Is(err, ErrCheckoutMutationDiskMoved) && c.routeChangedSince(ctx, route) {
		// The route was read before the sample, without the lock. The lock
		// holder withdrew or republished it while the sample ran: an edit
		// whose own write is the disk change. The tree is not stale against
		// a stable route, so do not refuse here. Admission waits for the lock
		// and checks the route again under it, and Prepare's sample stays the
		// authority on the disk.
		return nil
	}
	return err
}

// routeChangedSince reports whether the checkout's route is no longer before.
// A failed read reports false and keeps the caller's refusal.
func (c *CheckoutCoordinator) routeChangedSince(ctx context.Context, before store_sqlite.CheckoutRoute) bool {
	current, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	return err == nil && (!found || current != before)
}

func checkoutMutationContext(ctx, lifetime context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	merged, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(lifetime, cancel)
	if lifetime.Err() != nil {
		cancel()
	}
	return merged, func() { stop(); cancel() }
}

// acquireCycleLock takes the coordinator's cycle lock or returns the context's
// error. TryLock polling keeps the wait cancellable: a caller deadline, the
// coordinator's lifetime and a rehome's rebuild budget all end it, and no
// goroutine is left behind blocked on a Lock nobody can interrupt.
func acquireCycleLock(ctx context.Context, c *CheckoutCoordinator) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.cycleMu.TryLock() {
			return nil
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *CheckoutCoordinator) admitSourceMutation() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sourceMutationsClosing || c.lifetimeContext().Err() != nil {
		return false
	}
	if c.sourceMutations == 0 {
		c.sourceMutationsDrained = make(chan struct{})
	}
	c.sourceMutations++
	if c.queuedMutationYield != nil {
		c.queuedMutationYield()
	}
	c.interruptTypecheckRepair()
	return true
}

func (c *CheckoutCoordinator) releaseSourceMutation() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sourceMutations--
	if c.sourceMutations == 0 {
		close(c.sourceMutationsDrained)
		c.sourceMutationsDrained = nil
	}
}

func (c *CheckoutCoordinator) waitSourceMutations(ctx context.Context) error {
	c.mu.Lock()
	drained := c.sourceMutationsDrained
	c.mu.Unlock()
	if drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// routedCommitLayerFor reports whether commit is a commit layer this checkout
// may route for tree over base: the one it builds itself, or one another
// checkout of the graph built from the same inputs, which the coordinator
// adopts instead of indexing the tree again (sharedCommit). The layer's
// builder is not part of what it describes.
func (c *CheckoutCoordinator) routedCommitLayerFor(commit store_sqlite.ViewGeneration, base primaryBase, tree string) bool {
	return commitLayerMatches(commit, c.commitIdentity(base, tree))
}

// commitLayerMatches reports whether commit is the commit layer identity
// names: exactly (the checkout's own), or another checkout's layer of the same
// kind built from the same inputs, which a coordinator adopts (sharedCommit).
func commitLayerMatches(commit store_sqlite.ViewGeneration, identity GenerationIdentity) bool {
	if generationRowKey(commit) == generationIdentityKey(identity) {
		return true
	}
	return commit.CheckoutID != identity.CheckoutID && commit.OwnerKind == identity.OwnerKind &&
		commit.GenerationKind == identity.GenerationKind && sameCommitLayerInputs(commit, identity)
}
