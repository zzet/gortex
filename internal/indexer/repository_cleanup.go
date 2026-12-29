package indexer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
	"go.uber.org/zap"
)

// ErrRepositoryCleanupPending means logical withdrawal is committed but a
// captured reader/producer still owns payload. ReleaseGraph must return it;
// returning nil would authorize the reconciler to delete the graph too early.
var ErrRepositoryCleanupPending = errors.New("indexer: repository cleanup is pending")

// Suppress only a pure ownership deferral. errors.Is alone would incorrectly
// turn errors.Join(Pending, journalWriteFailure) into a successful public result.
func onlyRepositoryCleanupPending(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !onlyRepositoryCleanupPending(child) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return onlyRepositoryCleanupPending(wrapped.Unwrap())
	}
	return err == ErrRepositoryCleanupPending
}

func repositoryCleanupUntrackResult(out UntrackResult, err error) (UntrackResult, error) {
	if errors.Is(err, ErrRepositoryCleanupPending) {
		out.Pending = true
	}
	if onlyRepositoryCleanupPending(err) {
		return out, nil
	}
	return out, err
}

// holdRestoredRepositoryCleanups holds back the physical cleanup (payload
// retirement and purge) of every repository cleanup restoreRepositoryAdmissions
// reopened, until ReleaseHeldRepositoryCleanups. Each one is an untrack a stop
// interrupted; the logical withdrawal is already committed, so holding it
// changes when its rows are deleted, not what is served. A cleanup whose cause
// keeps the configuration entry is let go again when its attempt names that
// cause (BeginGraphCleanupAttempt). It returns how many graphs it holds.
func (l *CheckoutLifecycle) holdRestoredRepositoryCleanups() int {
	l.repositoryAdmissionMu.Lock()
	owners := make(map[string]string, len(l.repositoryClosing))
	for graphID := range l.repositoryClosing {
		owners[graphID] = l.repositoryOwners[graphID].RepoPrefix
	}
	l.repositoryAdmissionMu.Unlock()
	if len(owners) == 0 {
		return 0
	}
	l.repositoryCleanupMu.Lock()
	defer l.repositoryCleanupMu.Unlock()
	if l.repositoryCleanupReleased {
		return 0
	}
	if l.repositoryCleanupHeld == nil {
		l.repositoryCleanupHeld = make(map[string]string, len(owners))
	}
	for graphID, prefix := range owners {
		l.repositoryCleanupHeld[graphID] = prefix
	}
	return len(owners)
}

// HeldRepositoryCleanupPrefixes returns the withdrawn repositories whose
// physical cleanup is held until readiness. Other closed admissions still
// participate in the daemon's configured-repository status accounting.
func (l *CheckoutLifecycle) HeldRepositoryCleanupPrefixes() map[string]bool {
	l.repositoryCleanupMu.Lock()
	defer l.repositoryCleanupMu.Unlock()
	if len(l.repositoryCleanupHeld) == 0 {
		return nil
	}
	prefixes := make(map[string]bool, len(l.repositoryCleanupHeld))
	for _, prefix := range l.repositoryCleanupHeld {
		if prefix != "" {
			prefixes[prefix] = true
		}
	}
	return prefixes
}

func (l *CheckoutLifecycle) unholdRepositoryCleanup(graphID string) {
	l.repositoryCleanupMu.Lock()
	delete(l.repositoryCleanupHeld, graphID)
	l.repositoryCleanupMu.Unlock()
}

func (l *CheckoutLifecycle) repositoryCleanupHeldFor(graphID string) bool {
	l.repositoryCleanupMu.Lock()
	defer l.repositoryCleanupMu.Unlock()
	_, held := l.repositoryCleanupHeld[graphID]
	return held
}

// ReleaseHeldRepositoryCleanups lets the cleanup runtime finish the interrupted
// untracks a deferring Seed held back, and wakes it to do so. The daemon calls
// it once the graph is queryable (or warmup ends without getting there). It is
// idempotent, and a Seed after it holds nothing.
func (l *CheckoutLifecycle) ReleaseHeldRepositoryCleanups() {
	if l == nil {
		return
	}
	l.repositoryCleanupMu.Lock()
	l.repositoryCleanupReleased = true
	held := len(l.repositoryCleanupHeld)
	l.repositoryCleanupHeld = nil
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if held == 0 {
		return
	}
	l.logger.Info("checkout lifecycle released held repository cleanups", zap.Int("graphs", held))
	if runtime != nil {
		runtime.signal()
	}
}

type repositoryCleanupPayload interface {
	WaitPayloadBuildFlights(context.Context, ...int64) error
	PayloadBuildFlightActive(int64) bool
	RetirePayloadGeneration(context.Context, int64, func(int64) bool) error
}

type repositoryCleanupBaseDrainer interface {
	DrainRepoContractRowsContext(context.Context, string) error
	DrainUnreferencedBaseRepoRowsContext(context.Context, string) error
}

type repositoryCleanupState struct {
	mu            sync.Mutex
	graphID       string
	cause         string
	identity      store_sqlite.RepositoryCleanupIdentity
	owner         *graphview.RepositoryDrain
	refs          *repositoryRefViewDrain
	lane          *repositoryCleanupLane
	publisher     <-chan struct{}
	initialized   bool
	producersDone chan struct{}
	attemptDone   chan struct{}
	attemptOnce   sync.Once
	cancelled     chan struct{}
	cancelOnce    sync.Once
	waitReady     chan struct{}
	baseDrained   bool
	payloadPurged bool
	finalized     bool
}

const (
	defaultAbandonedRepoRestoreBaseBackoff = time.Second
	defaultAbandonedRepoRestoreMaxBackoff  = 60 * time.Second
)

type abandonedRepoRestore struct {
	identity         store_sqlite.RepositoryCleanupIdentity
	meta             *RepoMetadata
	generation       uint64
	failures         int
	nextRetry        time.Time
	pausedMissingDir bool
}

type repositoryCleanupRuntime struct {
	mu               sync.Mutex
	ctx              context.Context
	cancel           context.CancelFunc
	wake             chan struct{}
	done             chan struct{}
	waiters          sync.WaitGroup
	states           map[string]*repositoryCleanupState
	pendingRestores  map[string]abandonedRepoRestore
	reopenedFamilies map[string]struct{}
	restoreSeq       uint64
	closed           bool
}

func (r *repositoryCleanupRuntime) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func channelClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (l *CheckoutLifecycle) repositoryCleanupRuntime() (*repositoryCleanupRuntime, error) {
	l.repositoryCleanupMu.Lock()
	defer l.repositoryCleanupMu.Unlock()
	if l.repositoryCleanupClosed {
		return nil, graphview.ErrRepositoryAdmissionsStopped
	}
	if l.repositoryCleanup != nil {
		return l.repositoryCleanup, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	runtime := &repositoryCleanupRuntime{ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}), states: make(map[string]*repositoryCleanupState)}
	l.repositoryCleanup = runtime
	go l.runRepositoryCleanup(runtime)
	return runtime, nil
}

func (l *CheckoutLifecycle) pendingRepositoryCleanup(ctx context.Context, graphID string) (*repositoryCleanupRuntime, *repositoryCleanupState, bool, error) {
	runtime, err := l.repositoryCleanupRuntime()
	if err != nil {
		return nil, nil, false, err
	}
	runtime.mu.Lock()
	if runtime.closed {
		runtime.mu.Unlock()
		return nil, nil, false, graphview.ErrRepositoryAdmissionsStopped
	}
	state := runtime.states[graphID]
	if state == nil {
		state = &repositoryCleanupState{
			graphID:       graphID,
			attemptDone:   make(chan struct{}),
			cancelled:     make(chan struct{}),
			waitReady:     make(chan struct{}),
			producersDone: make(chan struct{}),
		}
		runtime.states[graphID] = state
	}
	runtime.mu.Unlock()
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.initialized {
		return runtime, state, true, nil
	}
	identity, owner, found, err := l.closeRepositoryAdmission(ctx, graphID)
	if err != nil {
		return runtime, state, found, err
	}
	if !found {
		runtime.mu.Lock()
		if runtime.states[graphID] == state {
			delete(runtime.states, graphID)
		}
		runtime.mu.Unlock()
		return runtime, nil, false, nil
	}
	state.identity, state.owner = identity, owner
	if state.lane == nil {
		state.publisher, err = l.closeRepositoryPublisher(identity, owner)
		if err != nil {
			return runtime, state, true, err
		}
		state.refs = l.closeRepositoryRefViews(identity.RepoPrefix)
		state.lane, err = l.mi.beginRepositoryCleanupLane(identity.RepoPrefix)
		if err != nil {
			return runtime, state, true, err
		}
	}
	runtime.mu.Lock()
	if runtime.closed {
		runtime.mu.Unlock()
		return nil, nil, false, graphview.ErrRepositoryAdmissionsStopped
	}
	if identity.RepoPrefix != "" && runtime.pendingRestores != nil {
		delete(runtime.pendingRestores, identity.RepoPrefix)
		if len(runtime.pendingRestores) == 0 {
			runtime.pendingRestores = nil
		}
		l.syncPausedAbandonedRepoRestoreCountLocked(runtime)
	}
	if identity.FamilyID != "" && runtime.reopenedFamilies != nil {
		delete(runtime.reopenedFamilies, identity.FamilyID)
		if len(runtime.reopenedFamilies) == 0 {
			runtime.reopenedFamilies = nil
		}
	}
	state.initialized = true
	runtime.waiters.Add(1)
	runtime.mu.Unlock()
	go l.waitRepositoryCleanup(runtime, state)
	return runtime, state, true, nil
}

// There is at most one owned waiter per closing graph. It has no request
// context and is joined at shutdown. Ordinary queries create no waiter, timer,
// catalog write or retry task. The MI WaitGroup drain itself is cached.
func (l *CheckoutLifecycle) waitRepositoryCleanup(runtime *repositoryCleanupRuntime, state *repositoryCleanupState) {
	defer runtime.waiters.Done()
	defer func() { close(state.waitReady); runtime.signal() }()
	// Close actors present before the owner fence, then wait for constructor
	// admissions and take a second snapshot. A constructor records its actor
	// before releasing its owner pin, so it cannot escape both snapshots.
	l.closeRepositoryCoordinators(state.identity.RepoPrefix)
	for _, done := range []<-chan struct{}{state.publisher, state.lane.done, state.refs.done, state.owner.Done()} {
		select {
		case <-done:
		case <-state.cancelled:
			return
		case <-runtime.ctx.Done():
			return
		}
	}
	l.closeRepositoryCoordinators(state.identity.RepoPrefix)
	close(state.producersDone)
	ids, err := l.catalog.ListRepositoryCleanupGenerations(runtime.ctx, state.identity.GraphID)
	if err != nil {
		return
	} // The actual retry reports/retains this error.
	if err := l.leases.WaitDrain(runtime.ctx, ids...); err != nil {
		return
	}
	if payload, ok := l.mi.graph.(repositoryCleanupPayload); ok {
		_ = payload.WaitPayloadBuildFlights(runtime.ctx, ids...)
	}
}

// The OUTERMOST saga invokes this captured completion after its final journal
// write. Different cleanup IDs may finish across a same-identity re-registration;
// an old callback therefore must not look up and signal the replacement state.
func (h cleanupHooks) BeginGraphCleanupAttempt(ctx context.Context, graphID string, causes ...string) (func(), error) {
	runtime, state, _, err := h.l.pendingRepositoryCleanup(ctx, graphID)
	if runtime == nil || state == nil {
		return nil, err
	}
	state.mu.Lock()
	if len(causes) > 0 && (state.cause == "" || reconcile.ConfigRemovalAllowed(causes[0])) {
		state.cause = causes[0]
	}
	// Keep the hold to cleanups that remove a tracked repository without a
	// mode transition. A cleanup whose cause keeps the configuration entry is
	// recorded again only once it finishes, and a demotion runs its own config
	// step from resumeModeTransitions through evictRepoChecked on the same
	// prefix lane during Seed; leave both out of the hold.
	unhold := !reconcile.ConfigRemovalAllowed(state.cause) || state.cause == reconcile.CauseDemotion
	state.mu.Unlock()
	if unhold {
		h.l.unholdRepositoryCleanup(graphID)
	}
	return func() {
		runtime.mu.Lock()
		changed := false
		if runtime.states[state.graphID] == state {
			state.attemptOnce.Do(func() { close(state.attemptDone); changed = true })
		}
		runtime.mu.Unlock()
		if changed {
			runtime.signal()
		}
	}, err
}

func (h cleanupHooks) BeginGraphCleanup(ctx context.Context, graphID string) error {
	_, err := h.BeginGraphCleanupAttempt(ctx, graphID)
	return err
}

func (h cleanupHooks) CancelGraphCleanup(ctx context.Context, graphID string) error {
	return h.l.cancelRepositoryGraphCleanup(ctx, graphID)
}

func (l *CheckoutLifecycle) releaseRepositoryGraph(ctx context.Context, graphID string) error {
	_, state, found, err := l.pendingRepositoryCleanup(ctx, graphID)
	if err != nil || !found {
		return err
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.finalized || state.payloadPurged {
		return nil
	}
	if !channelClosed(state.producersDone) {
		return fmt.Errorf("%w: graph %s", ErrRepositoryCleanupPending, graphID)
	}
	ids, err := l.catalog.ListRepositoryCleanupGenerations(ctx, graphID)
	if err != nil {
		return err
	}
	payload, hasPayload := l.mi.graph.(repositoryCleanupPayload)
	if len(ids) != 0 && !hasPayload {
		return fmt.Errorf("indexer: graph %s cleanup backend cannot retire positive generations", graphID)
	}
	for _, id := range ids {
		if l.leases.InUse(id) || payload.PayloadBuildFlightActive(id) {
			return fmt.Errorf("%w: graph %s generation %d", ErrRepositoryCleanupPending, graphID, id)
		}
	}
	if err := l.catalog.ReleaseRepositoryCleanupPublication(ctx, state.identity); err != nil {
		return err
	}
	// The publication is gone and admission stays closed, so a held graph
	// serves nothing while it waits; only the delete itself is put off.
	if l.repositoryCleanupHeldFor(graphID) {
		return fmt.Errorf("%w: graph %s payload is held until the daemon is ready (%d generations)",
			ErrRepositoryCleanupPending, graphID, len(ids))
	}
	// Newest-first retirement removes child references before parents. Its
	// existing atomic fence also catches an allocated-before-Join late owner.
	for _, id := range ids {
		if err := payload.RetirePayloadGeneration(ctx, id, l.leases.InUse); err != nil && !errors.Is(err, store_sqlite.ErrCatalogNotFound) {
			// A sweep that stopped on its own budget is a YIELD, not a
			// failure: the generation keeps its retiring fence, its rows are
			// a strict subset of what they were, and the next pass resumes
			// from the chunk this one stopped on
			// (store_sqlite/payload_generation_sweep.go:72-85, which names
			// this call site as the one caller that could not resume it).
			// Reported as any other error it would reach reconcile/saga.go,
			// which skips DeleteDedicatedGraph and turns a slow untrack into
			// a failed one; reported as pending it goes back on the cleanup
			// runtime's retry timer and the sweep continues.
			//
			// The sentinel is the whole chain rather than one arm of a join:
			// onlyRepositoryCleanupPending (:22-42) suppresses the public
			// error only for a pure pending chain, so joining the store's
			// sentinel here would make a yield a hard untrack error again.
			// The yield's own text is carried instead.
			if errors.Is(err, store_sqlite.ErrPayloadSweepBudgetExhausted) {
				return fmt.Errorf("%w: graph %s generation %d retirement yielded on its sweep budget: %v",
					ErrRepositoryCleanupPending, graphID, id, err)
			}
			return err
		}
	}
	// Ensure this owner incarnation is withdrawn before touching base payload.
	l.ensureRepositoryWithdrawn(repositoryCleanupOwner(state.identity))
	if drainer, ok := l.mi.graph.(repositoryCleanupBaseDrainer); ok {
		// The contract rows are drained for every cause: a checkout that is
		// retained after a restart comes back without its contract baseline,
		// and the next contract request rebuilds it from the sources.
		if err := drainer.DrainRepoContractRowsContext(ctx, state.identity.RepoPrefix); err != nil {
			return err
		}
		// Pre-drain unreferenced base rows only for causes whose only continuation
		// is completing the purge (ConfigRemovalAllowed). Automatic cleanups that
		// keep configuration (reconcile_removal, reconcile_availability) can be
		// refused on restart by refuseAutomaticCleanup if the checkout is retained,
		// so their base rows must remain whole until the single atomic purge cut.
		if reconcile.ConfigRemovalAllowed(state.cause) {
			if err := drainer.DrainUnreferencedBaseRepoRowsContext(ctx, state.identity.RepoPrefix); err != nil {
				if !errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
					state.baseDrained = true
				}
				return err
			}
			state.baseDrained = true
		}
	}
	_ = l.detachWatcherContext(ctx, state.identity.RepoPrefix)
	finalize := l.repositoryConfigFinalizer(state.identity.RootPath, state.cause)
	_, _, err = l.mi.purgeRepoForCleanup(ctx, state.identity.RepoPrefix, finalize)
	if l.mi.GetMetadata(state.identity.RepoPrefix) == nil {
		l.notifyTrackedSetChanged()
	}
	if err != nil {
		// Keep the repository continuously withdrawn across rollback retries
		// rather than flapping visibility back open and bumping WithdrawnRepoEpoch
		// twice per retry. Finalization (or lifecycle Close) releases the hold.
		return err
	}
	if state.identity.RootPath != "" {
		// A held startup cleanup was never registered in this process, so
		// purgeRepoForCleanup sees nil metadata and skips forgetRepoLoad.
		// Drop any lingering load record for its root once the purge succeeds.
		l.mi.forgetRepoLoad(state.identity.RootPath)
	}
	state.payloadPurged = true
	return nil
}

// repositoryConfigFinalizeHook is a deterministic test observation point at
// the durable boundary between a committed untrack purge and the configuration
// write: everything the saga owns is on disk, the tracked-repository entry is
// still not removed. A crash test stops the process exactly here and reopens
// the store to prove restart convergence. Production leaves it nil.
var repositoryConfigFinalizeHook func()

func (l *CheckoutLifecycle) repositoryConfigFinalizer(rootPath, cause string) func(*RepoMetadata) error {
	return func(meta *RepoMetadata) error {
		if l.cfgMgr == nil {
			return nil
		}
		path := rootPath
		if meta != nil && meta.RootPath != "" {
			path = meta.RootPath
		}
		if path == "" {
			return nil
		}
		if !reconcile.ConfigRemovalAllowed(cause) {
			l.logger.Info("config: kept tracked repo", zap.String("root", path), zap.String("cause", cause), zap.String("caller", "repository_cleanup"))
			return nil
		}
		if hook := repositoryConfigFinalizeHook; hook != nil {
			hook()
		}
		removed, err := l.cfgMgr.Global().RemoveRepoAndSaveIfPresent(path)
		if err == nil && removed {
			l.mi.forgetRepoLoad(path)
			l.logger.Info("config: removed tracked repo", zap.String("root", path), zap.String("cause", cause), zap.String("caller", "repository_cleanup"))
		}
		return err
	}
}

func (l *CheckoutLifecycle) cleanupRetryInterval() time.Duration {
	if l != nil && l.repositoryCleanupRetryInterval > 0 {
		return l.repositoryCleanupRetryInterval
	}
	return time.Second
}

func (l *CheckoutLifecycle) cleanupNow() time.Time {
	if l != nil && l.repositoryCleanupClock != nil {
		return l.repositoryCleanupClock()
	}
	return time.Now()
}

func (l *CheckoutLifecycle) abandonedRepoRestoreBaseInterval() time.Duration {
	if l != nil && l.repositoryCleanupRetryInterval > 0 {
		return l.repositoryCleanupRetryInterval
	}
	return defaultAbandonedRepoRestoreBaseBackoff
}

func (l *CheckoutLifecycle) abandonedRepoRestoreMaxInterval() time.Duration {
	if l != nil && l.abandonedRepoRestoreMaxBackoff > 0 {
		return l.abandonedRepoRestoreMaxBackoff
	}
	return defaultAbandonedRepoRestoreMaxBackoff
}

// abandonedRepoRestoreBackoff computes exponential backoff starting at base
// (default 1s) and doubling per consecutive failure up to maxBackoff (default 60s).
func abandonedRepoRestoreBackoff(base, maxBackoff time.Duration, failures int) time.Duration {
	if base <= 0 {
		base = defaultAbandonedRepoRestoreBaseBackoff
	}
	if maxBackoff <= 0 {
		maxBackoff = defaultAbandonedRepoRestoreMaxBackoff
	}
	if maxBackoff < base {
		maxBackoff = base
	}
	delay := base
	for i := 1; i < failures && delay < maxBackoff; i++ {
		if delay > maxBackoff/2 {
			delay = maxBackoff
			break
		}
		delay *= 2
	}
	if delay > maxBackoff {
		return maxBackoff
	}
	return delay
}

// actionable reports whether any cleanup state, due abandoned-repo restore, or
// ready reopened family is ready to run now. Held cleanup states, backed-off
// restores, and restores paused on a missing checkout directory are not
// immediately actionable.
func (r *repositoryCleanupRuntime) actionable(held func(graphID string) bool) bool {
	cleanupReady, restoreDue, reopenedReady, _ := r.workStatus(held, time.Now())
	return cleanupReady || restoreDue || reopenedReady
}

func (r *repositoryCleanupRuntime) hasActiveRestoreForFamilyLocked(familyID string) bool {
	if familyID == "" {
		return false
	}
	for _, item := range r.pendingRestores {
		if !item.pausedMissingDir && item.identity.FamilyID == familyID {
			return true
		}
	}
	return false
}

func (r *repositoryCleanupRuntime) hasReadyReopenedFamiliesLocked() bool {
	for familyID := range r.reopenedFamilies {
		if !r.hasActiveRestoreForFamilyLocked(familyID) {
			return true
		}
	}
	return false
}

// workStatus separates cleanup-journal work, backed-off abandoned-repo restores,
// and reopened-family reconciles so a restore waiting on backoff or paused on a
// missing checkout directory never wakes journal Resume or spins on a 1s timer.
func (r *repositoryCleanupRuntime) workStatus(
	held func(graphID string) bool,
	now time.Time,
) (cleanupReady bool, restoreDue bool, reopenedReady bool, nextRestoreWait time.Duration) {
	r.mu.Lock()
	for _, item := range r.pendingRestores {
		if item.pausedMissingDir {
			continue
		}
		if !now.Before(item.nextRetry) {
			restoreDue = true
			continue
		}
		wait := item.nextRetry.Sub(now)
		if wait > 0 && (nextRestoreWait == 0 || wait < nextRestoreWait) {
			nextRestoreWait = wait
		}
	}
	reopenedReady = r.hasReadyReopenedFamiliesLocked()
	states := make([]*repositoryCleanupState, 0, len(r.states))
	for _, state := range r.states {
		states = append(states, state)
	}
	r.mu.Unlock()
	for _, state := range states {
		if held(state.graphID) {
			continue
		}
		state.mu.Lock()
		ready := channelClosed(state.attemptDone) && (!state.initialized || channelClosed(state.waitReady))
		state.mu.Unlock()
		if ready {
			cleanupReady = true
			break
		}
	}
	return cleanupReady, restoreDue, reopenedReady, nextRestoreWait
}

func (r *repositoryCleanupRuntime) takeReadyReopenedFamilies() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reopenedFamilies) == 0 {
		return nil
	}
	var ready []string
	for familyID := range r.reopenedFamilies {
		if r.hasActiveRestoreForFamilyLocked(familyID) {
			continue
		}
		ready = append(ready, familyID)
		delete(r.reopenedFamilies, familyID)
	}
	if len(r.reopenedFamilies) == 0 {
		r.reopenedFamilies = nil
	}
	return ready
}

func (l *CheckoutLifecycle) recordReopenedFamily(familyID string) {
	if l == nil || familyID == "" {
		return
	}
	runtime, err := l.repositoryCleanupRuntime()
	if err != nil {
		return
	}
	var shouldSignal bool
	runtime.mu.Lock()
	if !runtime.closed {
		if runtime.reopenedFamilies == nil {
			runtime.reopenedFamilies = make(map[string]struct{})
		}
		runtime.reopenedFamilies[familyID] = struct{}{}
		shouldSignal = !runtime.hasActiveRestoreForFamilyLocked(familyID)
	}
	runtime.mu.Unlock()
	if shouldSignal {
		runtime.signal()
	}
}

func (l *CheckoutLifecycle) clearReopenedFamily(familyID string) {
	if l == nil || familyID == "" {
		return
	}
	l.repositoryCleanupMu.Lock()
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	if runtime.reopenedFamilies != nil {
		delete(runtime.reopenedFamilies, familyID)
		if len(runtime.reopenedFamilies) == 0 {
			runtime.reopenedFamilies = nil
		}
	}
	runtime.mu.Unlock()
}

func (l *CheckoutLifecycle) runRepositoryCleanup(runtime *repositoryCleanupRuntime) {
	defer close(runtime.done)
	var timer *time.Timer
	var retry <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	resetTimer := func(d time.Duration) {
		if d <= 0 {
			if timer != nil {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			}
			retry = nil
			return
		}
		if timer == nil {
			timer = time.NewTimer(d)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(d)
		}
		retry = timer.C
	}
	for {
		select {
		case <-runtime.ctx.Done():
			return
		case <-runtime.wake:
		case <-retry:
		}
		if runtime.ctx.Err() != nil {
			return
		}
		cleanupReady, restoreDue, reopenedReady, nextRestoreWait := runtime.workStatus(l.repositoryCleanupHeldFor, l.cleanupNow())
		if !cleanupReady && !restoreDue && !reopenedReady {
			resetTimer(nextRestoreWait)
			continue
		}
		var (
			resumeErr     error
			transitionErr error
			finishErr     error
			pending       bool
		)
		if cleanupReady {
			// Retry the existing journal, not a second independent cleanup engine.
			resumeErr = l.rec.Resume(runtime.ctx)
			_, transitionErr = l.resumeModeTransitions(runtime.ctx)
			pending, finishErr = l.finalizeRepositoryCleanups(runtime.ctx, "")
		}
		if runtime.ctx.Err() != nil {
			return
		}
		_, restoreDueNow, _, _ := runtime.workStatus(l.repositoryCleanupHeldFor, l.cleanupNow())
		if restoreDue || restoreDueNow {
			l.retryAbandonedRepoRestores(runtime.ctx, runtime)
		}
		if runtime.ctx.Err() != nil {
			return
		}
		for _, familyID := range runtime.takeReadyReopenedFamilies() {
			if runtime.ctx.Err() != nil {
				return
			}
			if err := l.reconcileFamilyNow(runtime.ctx, familyID, ""); err != nil && !errors.Is(err, store_sqlite.ErrCatalogNotFound) {
				l.scheduleFamilyRetryAt(familyID, l.clock().Add(5*time.Second).Unix())
			}
		}
		if runtime.ctx.Err() != nil {
			return
		}
		if err := errors.Join(resumeErr, transitionErr, finishErr); err != nil && !onlyRepositoryCleanupPending(err) {
			l.logger.Warn("repository cleanup remains pending", zap.Error(err))
		}
		var nextWait time.Duration
		if pending || resumeErr != nil || transitionErr != nil || finishErr != nil {
			nextWait = l.cleanupRetryInterval()
		}
		_, moreDue, moreReopened, restoreWait := runtime.workStatus(l.repositoryCleanupHeldFor, l.cleanupNow())
		if moreDue || moreReopened {
			resetTimer(nextWait)
			runtime.signal()
			continue
		}
		if restoreWait > 0 && (nextWait == 0 || restoreWait < nextWait) {
			nextWait = restoreWait
		}
		resetTimer(nextWait)
	}
}

// A prefix filter lets public Untrack finalize only its own successful result;
// an unrelated held repository must not make that result spuriously pending.
func (l *CheckoutLifecycle) finalizeRepositoryCleanups(ctx context.Context, prefix string) (bool, error) {
	l.repositoryCleanupMu.Lock()
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if runtime == nil {
		return false, nil
	}
	runtime.mu.Lock()
	states := make([]*repositoryCleanupState, 0, len(runtime.states))
	for _, state := range runtime.states {
		states = append(states, state)
	}
	runtime.mu.Unlock()
	var pending bool
	var errs []error
	for _, state := range states {
		state.mu.Lock()
		matches := prefix == "" || state.identity.RepoPrefix == prefix
		state.mu.Unlock()
		if !matches {
			continue
		}
		finished, err := l.finalizeRepositoryCleanupState(ctx, state)
		if err != nil {
			errs = append(errs, err)
		}
		if !finished {
			pending = true
			continue
		}
		runtime.mu.Lock()
		if runtime.states[state.graphID] == state {
			delete(runtime.states, state.graphID)
		}
		if len(runtime.states) == 0 {
			runtime.states = make(map[string]*repositoryCleanupState)
		}
		runtime.mu.Unlock()
	}
	return pending, errors.Join(errs...)
}

func (l *CheckoutLifecycle) finalizeRepositoryCleanupState(ctx context.Context, state *repositoryCleanupState) (bool, error) {
	var (
		restoreIdentity store_sqlite.RepositoryCleanupIdentity
		restoreMeta     *RepoMetadata
		shouldRestore   bool
	)
	finished, err := func() (bool, error) {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.finalized {
			return true, nil
		}
		if !state.payloadPurged || !channelClosed(state.attemptDone) {
			if !state.payloadPurged && !state.baseDrained && channelClosed(state.attemptDone) {
				identity, meta, hasBareTransfer, abandoned, abandonErr := l.abandonUnpurgedCleanupStateLocked(ctx, state)
				if abandonErr != nil {
					return false, abandonErr
				}
				if abandoned {
					restoreIdentity = identity
					restoreMeta = meta
					shouldRestore = !hasBareTransfer && identity.RepoPrefix != ""
					return true, nil
				}
			}
			return false, nil
		}
		identity := state.identity
		if _, found, err := l.catalog.GetDedicatedGraph(ctx, identity.GraphID); err != nil || found {
			return false, err
		}
		pending, err := l.rec.RepositoryCleanupPending(ctx, identity.GraphID, identity.CheckoutID, identity.Incarnation, identity.FamilyID)
		if err != nil || pending {
			return false, err
		}
		if err := l.finalizeRepositoryRefViews(state.refs); err != nil {
			return false, err
		}
		if err := l.mi.finalizeRepositoryCleanupLane(state.lane); err != nil {
			return false, err
		}
		l.repositoryAdmissionMu.Lock()
		defer l.repositoryAdmissionMu.Unlock()
		if l.repositoryOwners[identity.GraphID] != repositoryCleanupOwner(identity) {
			return false, graphview.ErrRepositoryOwnerConflict
		}
		if state.owner == nil || l.repositoryClosing[identity.GraphID] != state.owner {
			return false, graphview.ErrRepositoryDrainInvalid
		}
		// This bounded callback uses the same lock as publisher registration and
		// closure. Its exact channel capability also fences direct runtime owner
		// replacement; a matching owner tuple is not sufficient authority.
		if l.dedicatedBaseCleanupRuntime != nil {
			owner := store_sqlite.DedicatedBaseOwner{CheckoutID: identity.CheckoutID, Incarnation: identity.Incarnation}
			if err := l.dedicatedBaseCleanupRuntime.FinalizeDedicatedBaseOwner(identity.GraphID, owner, state.publisher); err != nil {
				return false, err
			}
		}
		if err := l.leases.FinalizeRepositoryCleanup(state.owner); err != nil {
			return false, err
		}
		delete(l.repositoryOwners, identity.GraphID)
		delete(l.repositoryClosing, identity.GraphID)
		l.releaseRepositoryWithdrawnLocked(repositoryCleanupOwner(identity))
		if len(l.repositoryOwners) == 0 {
			l.repositoryOwners = nil
		}
		if len(l.repositoryClosing) == 0 {
			l.repositoryClosing = nil
		}
		state.finalized = true
		return true, nil
	}()
	if err == nil && shouldRestore {
		l.restoreAbandonedRepoTracking(ctx, restoreIdentity, restoreMeta)
		l.recordReopenedFamily(restoreIdentity.FamilyID)
	}
	return finished, err
}

func waitBoundedCleanupChannels(ctx context.Context, channels ...<-chan struct{}) error {
	for _, ch := range channels {
		if ch == nil {
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// reopenRepositoryAdmission durably reopens a closing dedicated graph back to
// DedicatedGraphReady, reopens process-local LeaseManager/publisher admission,
// and releases the lifecycle withdrawal hold so scoped reads, unscoped reads,
// Track, and subsequent restarts all agree.
func (l *CheckoutLifecycle) reopenRepositoryAdmission(
	ctx context.Context,
	identity store_sqlite.RepositoryCleanupIdentity,
	publisherDrain <-chan struct{},
) (hasBareTransfer bool, found bool, err error) {
	if publisherDrain != nil {
		if err := waitBoundedCleanupChannels(ctx, publisherDrain); err != nil {
			return false, false, err
		}
	}
	found, err = l.catalog.ReopenRepositoryCleanup(ctx, identity)
	if err != nil || !found {
		return false, found, err
	}
	owner := repositoryCleanupOwner(identity)
	l.repositoryAdmissionMu.Lock()
	if l.repositoryAdmissionsClosed {
		l.repositoryAdmissionMu.Unlock()
		return false, true, graphview.ErrRepositoryAdmissionsStopped
	}
	hasBareTransfer = l.bareOwnerAdmissions[identity.GraphID] != nil
	if drain := l.repositoryClosing[identity.GraphID]; drain != nil && l.repositoryOwners[identity.GraphID] == owner {
		prepare := func() error {
			if l.dedicatedBaseCleanupRuntime == nil {
				return nil
			}
			baseOwner := store_sqlite.DedicatedBaseOwner{CheckoutID: owner.CheckoutID, Incarnation: owner.Incarnation}
			if publisherDrain != nil {
				if err := l.dedicatedBaseCleanupRuntime.FinalizeDedicatedBaseOwner(owner.GraphID, baseOwner, publisherDrain); err != nil {
					return err
				}
			}
			return l.dedicatedBaseCleanupRuntime.RegisterDedicatedBaseOwner(owner.GraphID, baseOwner)
		}
		if err := l.leases.ReopenRepositoryCleanup(drain, prepare); err != nil {
			l.repositoryAdmissionMu.Unlock()
			return hasBareTransfer, true, err
		}
		delete(l.repositoryClosing, identity.GraphID)
		if len(l.repositoryClosing) == 0 {
			l.repositoryClosing = nil
		}
		l.releaseRepositoryWithdrawnLocked(owner)
	} else if l.repositoryOwners[identity.GraphID] == owner {
		l.releaseRepositoryWithdrawnLocked(owner)
	}
	l.repositoryAdmissionMu.Unlock()
	if identity.RepoPrefix != "" {
		dedicatedBaseAdvanceTriggerFor(l.mi).forgetAccepted(identity.RepoPrefix)
	}
	return hasBareTransfer, true, nil
}

// abandonUnpurgedCleanupStateLocked reopens an initialized or uninitialized
// cleanup state whose payload was never purged or base-drained once no cleanup
// journal entry remains pending. Caller holds state.mu.
func (l *CheckoutLifecycle) abandonUnpurgedCleanupStateLocked(
	ctx context.Context,
	state *repositoryCleanupState,
) (identity store_sqlite.RepositoryCleanupIdentity, abandonedMeta *RepoMetadata, hasBareTransfer bool, abandoned bool, err error) {
	if state.finalized || state.payloadPurged || state.baseDrained {
		return identity, nil, false, false, nil
	}
	if state.initialized {
		identity = state.identity
		if _, found, gErr := l.catalog.GetDedicatedGraph(ctx, identity.GraphID); gErr != nil || !found {
			return identity, nil, false, false, gErr
		}
		pending, pErr := l.rec.RepositoryCleanupPending(ctx, identity.GraphID, identity.CheckoutID, identity.Incarnation, identity.FamilyID)
		if pErr != nil || pending {
			return identity, nil, false, false, pErr
		}
		var laneDone, refsDone <-chan struct{}
		if state.lane != nil {
			laneDone = state.lane.done
		}
		if state.refs != nil {
			refsDone = state.refs.done
		}
		// Waiting while holding state.mu cannot deadlock any drained producer:
		// state.publisher drains via dedicatedBaseRuntime.mu, state.lane drains
		// via MultiIndexer's repositoryMutationCoordinator.mu (which holds no
		// reference to CheckoutLifecycle), and state.refs drains via
		// refViewLifetime.mu. None of those actors can acquire state.mu.
		if err := waitBoundedCleanupChannels(ctx, state.publisher, laneDone, refsDone); err != nil {
			return identity, nil, false, false, err
		}
		var found bool
		hasBareTransfer, found, err = l.reopenRepositoryAdmission(ctx, identity, state.publisher)
		if err != nil || !found {
			return identity, nil, hasBareTransfer, false, err
		}
		state.cancelOnce.Do(func() { close(state.cancelled) })
		if state.refs != nil {
			if refErr := l.finalizeRepositoryRefViews(state.refs); refErr != nil {
				return identity, nil, hasBareTransfer, false, refErr
			}
		}
		l.unholdRepositoryCleanup(identity.GraphID)
		abandonedMeta, _ = l.mi.abandonUnpurgedRepositoryUntrack(identity.RepoPrefix, state.lane)
		state.finalized = true
		return identity, abandonedMeta, hasBareTransfer, true, nil
	}
	dg, found, gErr := l.catalog.GetDedicatedGraph(ctx, state.graphID)
	if gErr != nil || !found {
		return identity, nil, false, false, gErr
	}
	identity = store_sqlite.RepositoryCleanupIdentity{
		GraphID:    state.graphID,
		CheckoutID: dg.OwnerCheckoutID,
		RepoPrefix: dg.RepoPrefix,
		FamilyID:   dg.FamilyID,
	}
	if dg.OwnerCheckoutID != "" {
		if co, coFound, coErr := l.catalog.GetCheckout(ctx, dg.OwnerCheckoutID); coErr != nil {
			return identity, nil, false, false, coErr
		} else if coFound {
			identity.Incarnation = co.Incarnation
			identity.RootPath = co.RootPath
		}
	}
	pending, pErr := l.rec.RepositoryCleanupPending(ctx, state.graphID, identity.CheckoutID, identity.Incarnation, identity.FamilyID)
	if pErr != nil || pending {
		return identity, nil, false, false, pErr
	}
	if identity.CheckoutID != "" && identity.Incarnation != "" && identity.RepoPrefix != "" {
		var reopened bool
		hasBareTransfer, reopened, err = l.reopenRepositoryAdmission(ctx, identity, nil)
		if err != nil || !reopened {
			return identity, nil, hasBareTransfer, false, err
		}
	}
	l.unholdRepositoryCleanup(state.graphID)
	if dg.RepoPrefix != "" {
		abandonedMeta, _ = l.mi.abandonUnpurgedRepositoryUntrack(dg.RepoPrefix, nil)
	}
	state.finalized = true
	return identity, abandonedMeta, hasBareTransfer, true, nil
}

type abandonedRestoreOutcome uint8

const (
	abandonedRestoreDone abandonedRestoreOutcome = iota
	abandonedRestoreRetryable
	abandonedRestoreMissingDir
)

func restoreRootPath(identity store_sqlite.RepositoryCleanupIdentity, meta *RepoMetadata) string {
	if meta != nil && meta.RootPath != "" {
		return meta.RootPath
	}
	return identity.RootPath
}

// requestRepublishIfUnpublished asks the running daemon's shared committed-base
// publisher to republish a ready, unpublished dedicated graph when its owner
// checkout is steady-ready, indexed in MultiIndexer, and has at least one
// committed-base consumer (dependent checkout or ref view). Publication runs
// off-goroutine on InitialBasePublisher's serial worker and stays fenced by
// DedicatedBaseRuntime and catalog guards if a newer withdrawal starts.
func (l *CheckoutLifecycle) requestRepublishIfUnpublished(ctx context.Context, graphID, reason string) bool {
	if l == nil || l.catalog == nil || l.mi == nil || graphID == "" {
		return false
	}
	if l.repositoryAdmissionClosedForGraph(graphID) {
		return false
	}
	dg, found, err := l.catalog.GetDedicatedGraph(ctx, graphID)
	if err != nil || !found || dg.State != store_sqlite.DedicatedGraphReady || dg.ActiveGenerationID != 0 || dg.RepoPrefix == "" {
		return false
	}
	if l.mi.GetIndexer(dg.RepoPrefix) == nil {
		return false
	}
	owner, found, err := l.catalog.GetCheckout(ctx, dg.OwnerCheckoutID)
	if err != nil || !found ||
		owner.State != store_sqlite.CheckoutStateReady ||
		owner.DesiredMode != store_sqlite.CheckoutModeDedicated ||
		owner.EffectiveMode != store_sqlite.CheckoutModeDedicated ||
		owner.ActiveIntentTransitionID != "" ||
		owner.HeadTree == "" {
		return false
	}
	consumers, err := l.dedicatedBaseConsumers(ctx, dg)
	if err != nil || !consumers {
		return false
	}
	return l.requestDedicatedBase(dg.RepoPrefix, reason)
}

func checkoutRootMissing(rootPath string) bool {
	if rootPath == "" {
		return false
	}
	_, err := os.Stat(rootPath)
	return errors.Is(err, fs.ErrNotExist)
}

func (l *CheckoutLifecycle) syncPausedAbandonedRepoRestoreCountLocked(runtime *repositoryCleanupRuntime) {
	if l == nil || runtime == nil {
		return
	}
	var paused int32
	if !runtime.closed {
		for _, item := range runtime.pendingRestores {
			if item.pausedMissingDir {
				paused++
			}
		}
	}
	l.pausedAbandonedRepoRestores.Store(paused)
}

func (l *CheckoutLifecycle) hasPausedAbandonedRepoRestore() bool {
	return l != nil && l.pausedAbandonedRepoRestores.Load() > 0
}

func (l *CheckoutLifecycle) hasPausedAbandonedRepoRestoreForFamily(familyID string) bool {
	if !l.hasPausedAbandonedRepoRestore() || familyID == "" {
		return false
	}
	l.repositoryCleanupMu.Lock()
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if runtime == nil {
		return false
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.closed {
		return false
	}
	for _, item := range runtime.pendingRestores {
		if item.pausedMissingDir && item.identity.FamilyID == familyID {
			return true
		}
	}
	return false
}

func (l *CheckoutLifecycle) cleanupRuntimeContext() (context.Context, bool) {
	if l == nil {
		return nil, false
	}
	runtime, err := l.repositoryCleanupRuntime()
	if err != nil {
		return nil, false
	}
	runtime.mu.Lock()
	closed := runtime.closed
	runtimeCtx := runtime.ctx
	runtime.mu.Unlock()
	if closed || runtimeCtx == nil || runtimeCtx.Err() != nil {
		return nil, false
	}
	return runtimeCtx, true
}

// restoreAbandonedRepoTracking re-registers a repository in MultiIndexer and
// reattaches its watcher after an in-process rolled-back untrack was abandoned,
// so the visible repository continues to serve live metadata and incremental
// updates rather than a frozen unindexed snapshot. Transient ReconcileRepoCtx
// failures retry with exponential backoff; a missing checkout root directory
// pauses retries until checkout reconciliation observes the directory ready again.
func (l *CheckoutLifecycle) restoreAbandonedRepoTracking(
	ctx context.Context,
	identity store_sqlite.RepositoryCleanupIdentity,
	abandonedMeta *RepoMetadata,
) {
	if l == nil || identity.RepoPrefix == "" {
		return
	}
	if abandonedMeta == nil {
		if republishCtx, ok := l.cleanupRuntimeContext(); ok {
			l.requestRepublishIfUnpublished(republishCtx, identity.GraphID, "dedicated graph reopened after cleanup refusal")
		}
		return
	}
	outcome, err := l.tryRestoreAbandonedRepoTracking(ctx, identity, abandonedMeta)
	switch outcome {
	case abandonedRestoreRetryable:
		if ctx != nil && ctx.Err() != nil {
			// The caller's request context ended (refusal hook, Untrack); hand
			// off the restore immediately to the cleanup runtime's own context.
			// Lifecycle shutdown is covered by runtime.closed inside
			// scheduleAbandonedRepoRestore.
			l.scheduleAbandonedRepoRestore(identity, abandonedMeta, 0, false)
			return
		}
		delay := abandonedRepoRestoreBackoff(
			l.abandonedRepoRestoreBaseInterval(),
			l.abandonedRepoRestoreMaxInterval(),
			1,
		)
		if l.scheduleAbandonedRepoRestore(identity, abandonedMeta, delay, false) {
			l.logger.Warn("checkout lifecycle: restore repository tracking after cleanup refusal failed",
				zap.String("prefix", identity.RepoPrefix),
				zap.String("root", restoreRootPath(identity, abandonedMeta)),
				zap.Int("attempt", 1),
				zap.Duration("retry_in", delay),
				zap.Error(err))
		}
	case abandonedRestoreMissingDir:
		if l.scheduleAbandonedRepoRestore(identity, abandonedMeta, 0, true) {
			l.logger.Warn("checkout lifecycle: deferring repository tracking restore while checkout directory is absent",
				zap.String("prefix", identity.RepoPrefix),
				zap.String("root", restoreRootPath(identity, abandonedMeta)),
				zap.Error(err))
		}
	}
}

func (l *CheckoutLifecycle) tryRestoreAbandonedRepoTracking(
	ctx context.Context,
	identity store_sqlite.RepositoryCleanupIdentity,
	abandonedMeta *RepoMetadata,
) (abandonedRestoreOutcome, error) {
	if l == nil || l.mi == nil || abandonedMeta == nil || identity.RepoPrefix == "" {
		return abandonedRestoreDone, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return abandonedRestoreRetryable, ctx.Err()
	}
	if l.mi.GetMetadata(identity.RepoPrefix) != nil {
		if republishCtx, ok := l.cleanupRuntimeContext(); ok {
			l.requestRepublishIfUnpublished(republishCtx, identity.GraphID, "dedicated graph reopened after cleanup refusal")
		}
		return abandonedRestoreDone, nil
	}
	l.repositoryAdmissionMu.Lock()
	stopped := l.repositoryAdmissionsClosed
	closing := identity.GraphID != "" && (l.repositoryClosing[identity.GraphID] != nil || l.bareOwnerAdmissions[identity.GraphID] != nil)
	owner, hasOwner := l.repositoryOwners[identity.GraphID]
	l.repositoryAdmissionMu.Unlock()
	if stopped || closing {
		return abandonedRestoreDone, nil
	}
	if hasOwner && identity.CheckoutID != "" && owner != repositoryCleanupOwner(identity) {
		return abandonedRestoreDone, nil
	}
	if l.catalog != nil && identity.GraphID != "" {
		dg, found, gErr := l.catalog.GetDedicatedGraph(ctx, identity.GraphID)
		if gErr != nil {
			return abandonedRestoreRetryable, gErr
		}
		if !found || dg.State != store_sqlite.DedicatedGraphReady || dg.RepoPrefix != identity.RepoPrefix ||
			(identity.CheckoutID != "" && dg.OwnerCheckoutID != identity.CheckoutID) {
			return abandonedRestoreDone, nil
		}
	}
	if l.rec != nil && identity.GraphID != "" {
		pending, pErr := l.rec.RepositoryCleanupPending(ctx, identity.GraphID, identity.CheckoutID, identity.Incarnation, identity.FamilyID)
		if pErr != nil {
			return abandonedRestoreRetryable, pErr
		}
		if pending {
			return abandonedRestoreDone, nil
		}
	}
	rootPath := restoreRootPath(identity, abandonedMeta)
	if rootPath == "" {
		return abandonedRestoreDone, nil
	}
	entry := config.RepoEntry{Path: rootPath, Name: identity.RepoPrefix}
	if l.cfgMgr != nil {
		if existing := l.cfgMgr.Global().FindRepoByPath(rootPath); existing != nil {
			entry = *existing
			if entry.Name == "" {
				entry.Name = identity.RepoPrefix
			}
		}
	}
	runReconcile := func() error {
		_, err := l.mi.ReconcileRepoCtx(ctx, entry, abandonedMeta.FileMtimes)
		return err
	}
	var err error
	if hook := l.restoreAbandonedRepoHook; hook != nil {
		err = hook(ctx, entry, abandonedMeta.FileMtimes, runReconcile)
	} else {
		err = runReconcile()
	}
	if err != nil {
		if ctx.Err() != nil {
			return abandonedRestoreRetryable, err
		}
		if errors.Is(err, fs.ErrNotExist) && checkoutRootMissing(rootPath) {
			return abandonedRestoreMissingDir, err
		}
		return abandonedRestoreRetryable, err
	}
	if identity.GraphID != "" && l.repositoryAdmissionClosedForGraph(identity.GraphID) {
		return abandonedRestoreDone, nil
	}
	l.attachWatcherContext(ctx, identity.RepoPrefix)
	l.notifyTrackedSetChanged()
	if republishCtx, ok := l.cleanupRuntimeContext(); ok {
		l.requestRepublishIfUnpublished(republishCtx, identity.GraphID, "reopened dedicated graph restored after cleanup refusal")
	}
	return abandonedRestoreDone, nil
}

func (l *CheckoutLifecycle) insertPendingAbandonedRepoRestoreLocked(
	runtime *repositoryCleanupRuntime,
	identity store_sqlite.RepositoryCleanupIdentity,
	abandonedMeta *RepoMetadata,
	delay time.Duration,
	pausedMissingDir bool,
) {
	if runtime.pendingRestores == nil {
		runtime.pendingRestores = make(map[string]abandonedRepoRestore)
	}
	runtime.restoreSeq++
	entry := abandonedRepoRestore{
		identity:         identity,
		meta:             abandonedMeta,
		generation:       runtime.restoreSeq,
		pausedMissingDir: pausedMissingDir,
	}
	if !pausedMissingDir && delay > 0 {
		entry.failures = 1
		entry.nextRetry = l.cleanupNow().Add(delay)
	}
	runtime.pendingRestores[identity.RepoPrefix] = entry
	l.syncPausedAbandonedRepoRestoreCountLocked(runtime)
}

func (l *CheckoutLifecycle) scheduleAbandonedRepoRestore(
	identity store_sqlite.RepositoryCleanupIdentity,
	abandonedMeta *RepoMetadata,
	delay time.Duration,
	pausedMissingDir bool,
) bool {
	if l == nil || abandonedMeta == nil || identity.RepoPrefix == "" {
		return false
	}
	if identity.GraphID != "" && l.repositoryAdmissionClosedForGraph(identity.GraphID) {
		return false
	}
	runtime, err := l.repositoryCleanupRuntime()
	if err != nil {
		return false
	}
	for {
		runtime.mu.Lock()
		if runtime.closed {
			runtime.mu.Unlock()
			return false
		}
		var existing *repositoryCleanupState
		if identity.GraphID != "" {
			existing = runtime.states[identity.GraphID]
		}
		if existing == nil {
			l.insertPendingAbandonedRepoRestoreLocked(runtime, identity, abandonedMeta, delay, pausedMissingDir)
			runtime.mu.Unlock()
			if !pausedMissingDir {
				runtime.signal()
			}
			return true
		}
		runtime.mu.Unlock()

		// Preserve the global lock order (state.mu before runtime.mu, matching
		// pendingRepositoryCleanup) while skipping only a non-finalized state.
		existing.mu.Lock()
		finalized := existing.finalized
		runtime.mu.Lock()
		if runtime.closed {
			runtime.mu.Unlock()
			existing.mu.Unlock()
			return false
		}
		cur := runtime.states[identity.GraphID]
		if cur != nil && cur != existing {
			runtime.mu.Unlock()
			existing.mu.Unlock()
			continue
		}
		if cur == existing && !finalized {
			runtime.mu.Unlock()
			existing.mu.Unlock()
			return false
		}
		l.insertPendingAbandonedRepoRestoreLocked(runtime, identity, abandonedMeta, delay, pausedMissingDir)
		runtime.mu.Unlock()
		existing.mu.Unlock()
		if !pausedMissingDir {
			runtime.signal()
		}
		return true
	}
}

func (l *CheckoutLifecycle) pendingAbandonedRepoMtimes(prefix string) map[string]int64 {
	if l == nil || prefix == "" {
		return nil
	}
	l.repositoryCleanupMu.Lock()
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if runtime == nil {
		return nil
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if item, ok := runtime.pendingRestores[prefix]; ok && item.meta != nil && len(item.meta.FileMtimes) > 0 {
		out := make(map[string]int64, len(item.meta.FileMtimes))
		for k, v := range item.meta.FileMtimes {
			out[k] = v
		}
		return out
	}
	return nil
}

func (l *CheckoutLifecycle) clearPendingAbandonedRepoRestore(prefix string) {
	if l == nil || prefix == "" {
		return
	}
	l.repositoryCleanupMu.Lock()
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	if runtime.pendingRestores != nil {
		delete(runtime.pendingRestores, prefix)
		if len(runtime.pendingRestores) == 0 {
			runtime.pendingRestores = nil
		}
		l.syncPausedAbandonedRepoRestoreCountLocked(runtime)
	}
	runtime.mu.Unlock()
}

type pausedAbandonedRestoreCandidate struct {
	prefix     string
	generation uint64
	rootPath   string
}

func (l *CheckoutLifecycle) resumePausedAbandonedRepoRestore(prefix string) {
	if l == nil || prefix == "" || !l.hasPausedAbandonedRepoRestore() {
		return
	}
	l.repositoryCleanupMu.Lock()
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	if runtime.closed {
		runtime.mu.Unlock()
		return
	}
	item, ok := runtime.pendingRestores[prefix]
	if !ok || !item.pausedMissingDir {
		runtime.mu.Unlock()
		return
	}
	gen := item.generation
	rootPath := restoreRootPath(item.identity, item.meta)
	runtime.mu.Unlock()

	if checkoutRootMissing(rootPath) {
		return
	}

	runtime.mu.Lock()
	if runtime.closed {
		runtime.mu.Unlock()
		return
	}
	item, ok = runtime.pendingRestores[prefix]
	if !ok || !item.pausedMissingDir || item.generation != gen {
		runtime.mu.Unlock()
		return
	}
	runtime.restoreSeq++
	item.generation = runtime.restoreSeq
	item.pausedMissingDir = false
	item.failures = 0
	item.nextRetry = time.Time{}
	runtime.pendingRestores[prefix] = item
	l.syncPausedAbandonedRepoRestoreCountLocked(runtime)
	runtime.mu.Unlock()
	runtime.signal()
}

func (l *CheckoutLifecycle) resumePausedAbandonedRepoRestoreForCheckout(ctx context.Context, checkoutID string) {
	if l == nil || checkoutID == "" || !l.hasPausedAbandonedRepoRestore() {
		return
	}
	l.repositoryCleanupMu.Lock()
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if runtime == nil {
		return
	}
	var (
		candidates        []pausedAbandonedRestoreCandidate
		needsPrefixLookup bool
	)
	runtime.mu.Lock()
	if !runtime.closed {
		for prefix, item := range runtime.pendingRestores {
			if !item.pausedMissingDir {
				continue
			}
			switch item.identity.CheckoutID {
			case checkoutID:
				candidates = append(candidates, pausedAbandonedRestoreCandidate{
					prefix:     prefix,
					generation: item.generation,
					rootPath:   restoreRootPath(item.identity, item.meta),
				})
			case "":
				needsPrefixLookup = true
			}
		}
	}
	runtime.mu.Unlock()

	if len(candidates) > 0 {
		ready := candidates[:0]
		for _, cand := range candidates {
			if !checkoutRootMissing(cand.rootPath) {
				ready = append(ready, cand)
			}
		}
		var resumed bool
		if len(ready) > 0 {
			runtime.mu.Lock()
			if !runtime.closed {
				for _, cand := range ready {
					item, ok := runtime.pendingRestores[cand.prefix]
					if !ok || !item.pausedMissingDir || item.generation != cand.generation {
						continue
					}
					runtime.restoreSeq++
					item.generation = runtime.restoreSeq
					item.pausedMissingDir = false
					item.failures = 0
					item.nextRetry = time.Time{}
					runtime.pendingRestores[cand.prefix] = item
					resumed = true
				}
				if resumed {
					l.syncPausedAbandonedRepoRestoreCountLocked(runtime)
				}
			}
			runtime.mu.Unlock()
		}
		if resumed {
			runtime.signal()
			return
		}
	}
	if needsPrefixLookup {
		if prefix := l.prefixForCheckout(ctx, checkoutID); prefix != "" {
			l.resumePausedAbandonedRepoRestore(prefix)
		}
	}
}

func (l *CheckoutLifecycle) retryAbandonedRepoRestores(
	ctx context.Context,
	runtime *repositoryCleanupRuntime,
) {
	if runtime == nil {
		return
	}
	now := l.cleanupNow()
	runtime.mu.Lock()
	if len(runtime.pendingRestores) == 0 {
		runtime.mu.Unlock()
		return
	}
	items := make([]abandonedRepoRestore, 0, len(runtime.pendingRestores))
	for _, item := range runtime.pendingRestores {
		if item.pausedMissingDir || now.Before(item.nextRetry) {
			continue
		}
		items = append(items, item)
	}
	runtime.mu.Unlock()

	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		outcome, err := l.tryRestoreAbandonedRepoTracking(ctx, item.identity, item.meta)
		if ctx.Err() != nil {
			return
		}
		switch outcome {
		case abandonedRestoreRetryable:
			var (
				attempt int
				delay   time.Duration
				updated bool
			)
			runtime.mu.Lock()
			if cur, ok := runtime.pendingRestores[item.identity.RepoPrefix]; ok && cur.generation == item.generation {
				cur.failures++
				attempt = cur.failures
				delay = abandonedRepoRestoreBackoff(
					l.abandonedRepoRestoreBaseInterval(),
					l.abandonedRepoRestoreMaxInterval(),
					cur.failures,
				)
				cur.nextRetry = l.cleanupNow().Add(delay)
				runtime.pendingRestores[item.identity.RepoPrefix] = cur
				updated = true
			}
			runtime.mu.Unlock()
			if updated {
				l.logger.Warn("checkout lifecycle: restore repository tracking after cleanup refusal failed",
					zap.String("prefix", item.identity.RepoPrefix),
					zap.String("root", restoreRootPath(item.identity, item.meta)),
					zap.Int("attempt", attempt),
					zap.Duration("retry_in", delay),
					zap.Error(err))
			}
		case abandonedRestoreMissingDir:
			var paused bool
			runtime.mu.Lock()
			if cur, ok := runtime.pendingRestores[item.identity.RepoPrefix]; ok && cur.generation == item.generation {
				cur.pausedMissingDir = true
				cur.failures = 0
				cur.nextRetry = time.Time{}
				runtime.pendingRestores[item.identity.RepoPrefix] = cur
				if item.identity.FamilyID != "" {
					if runtime.reopenedFamilies == nil {
						runtime.reopenedFamilies = make(map[string]struct{})
					}
					runtime.reopenedFamilies[item.identity.FamilyID] = struct{}{}
				}
				l.syncPausedAbandonedRepoRestoreCountLocked(runtime)
				paused = true
			}
			runtime.mu.Unlock()
			if paused {
				l.logger.Warn("checkout lifecycle: deferring repository tracking restore while checkout directory is absent",
					zap.String("prefix", item.identity.RepoPrefix),
					zap.String("root", restoreRootPath(item.identity, item.meta)),
					zap.Error(err))
			}
		default:
			runtime.mu.Lock()
			if cur, ok := runtime.pendingRestores[item.identity.RepoPrefix]; ok && cur.generation == item.generation {
				delete(runtime.pendingRestores, item.identity.RepoPrefix)
				if len(runtime.pendingRestores) == 0 {
					runtime.pendingRestores = nil
				}
				l.syncPausedAbandonedRepoRestoreCountLocked(runtime)
			}
			runtime.mu.Unlock()
		}
	}
}

// cancelRepositoryGraphCleanup durably reopens graph admission and releases
// withdrawal holds when an automatic cleanup is refused or abandoned with no
// other retry pending and the repository's base payload remains intact on disk
// (neither purged nor partially base-drained).
func (l *CheckoutLifecycle) cancelRepositoryGraphCleanup(ctx context.Context, graphID string) error {
	if l == nil || graphID == "" || l.catalog == nil || l.rec == nil {
		return nil
	}
	l.repositoryCleanupMu.Lock()
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()

	var state *repositoryCleanupState
	if runtime != nil {
		runtime.mu.Lock()
		state = runtime.states[graphID]
		runtime.mu.Unlock()
	}
	if state != nil {
		state.mu.Lock()
		if state.finalized || state.payloadPurged || state.baseDrained {
			state.mu.Unlock()
			return nil
		}
		if state.initialized {
			identity, abandonedMeta, hasBareTransfer, abandoned, err := l.abandonUnpurgedCleanupStateLocked(ctx, state)
			state.mu.Unlock()
			if err != nil || !abandoned {
				return err
			}
			runtime.mu.Lock()
			if runtime.states[graphID] == state {
				delete(runtime.states, graphID)
			}
			if len(runtime.states) == 0 {
				runtime.states = make(map[string]*repositoryCleanupState)
			}
			runtime.mu.Unlock()
			if !hasBareTransfer {
				l.restoreAbandonedRepoTracking(ctx, identity, abandonedMeta)
				l.recordReopenedFamily(identity.FamilyID)
			}
			return nil
		}
		// Uninitialized state (e.g., BeginRepositoryCleanup failed during a
		// bare-owner transfer): retire the stale runtime entry once no cleanup
		// is pending, then fall through to release any owner/prefix withdrawal.
		state.mu.Unlock()
	}

	// No active runtime state (for example, after restart restored a closing
	// owner via restoreRepositoryAdmissions, or after a direct MultiIndexer
	// purge failed before BeginRepositoryCleanup ran).
	l.repositoryAdmissionMu.Lock()
	owner, hasOwner := l.repositoryOwners[graphID]
	l.repositoryAdmissionMu.Unlock()

	dg, found, err := l.catalog.GetDedicatedGraph(ctx, graphID)
	if err != nil || !found {
		return err
	}
	identity := store_sqlite.RepositoryCleanupIdentity{
		GraphID:    graphID,
		CheckoutID: dg.OwnerCheckoutID,
		RepoPrefix: dg.RepoPrefix,
		FamilyID:   dg.FamilyID,
	}
	if hasOwner {
		identity.CheckoutID = owner.CheckoutID
		identity.Incarnation = owner.Incarnation
		identity.RepoPrefix = owner.RepoPrefix
	}
	if identity.CheckoutID != "" {
		if co, coFound, coErr := l.catalog.GetCheckout(ctx, identity.CheckoutID); coErr != nil {
			return coErr
		} else if coFound {
			if identity.Incarnation == "" {
				identity.Incarnation = co.Incarnation
			}
			identity.RootPath = co.RootPath
		}
	}
	pending, err := l.rec.RepositoryCleanupPending(ctx, graphID, identity.CheckoutID, identity.Incarnation, identity.FamilyID)
	if err != nil || pending {
		return err
	}
	var hasBareTransfer bool
	if identity.CheckoutID != "" && identity.Incarnation != "" && identity.RepoPrefix != "" {
		var reopened bool
		hasBareTransfer, reopened, err = l.reopenRepositoryAdmission(ctx, identity, nil)
		if err != nil || !reopened {
			return err
		}
	} else if hasOwner {
		l.repositoryAdmissionMu.Lock()
		hasBareTransfer = l.bareOwnerAdmissions[graphID] != nil
		if l.repositoryOwners[graphID] == owner {
			l.releaseRepositoryWithdrawnLocked(owner)
		}
		l.repositoryAdmissionMu.Unlock()
	}
	l.unholdRepositoryCleanup(graphID)
	if state != nil {
		state.mu.Lock()
		if !state.initialized && !state.finalized && !state.payloadPurged && !state.baseDrained {
			state.finalized = true
			state.mu.Unlock()
			runtime.mu.Lock()
			if runtime.states[graphID] == state {
				delete(runtime.states, graphID)
			}
			if len(runtime.states) == 0 {
				runtime.states = make(map[string]*repositoryCleanupState)
			}
			runtime.mu.Unlock()
		} else {
			state.mu.Unlock()
		}
	}
	var abandonedMeta *RepoMetadata
	if identity.RepoPrefix != "" {
		abandonedMeta, _ = l.mi.abandonUnpurgedRepositoryUntrack(identity.RepoPrefix, nil)
	}
	if !hasBareTransfer {
		l.restoreAbandonedRepoTracking(ctx, identity, abandonedMeta)
		l.recordReopenedFamily(identity.FamilyID)
	}
	return nil
}

func (l *CheckoutLifecycle) cancelRepositoryCleanup() *repositoryCleanupRuntime {
	l.repositoryCleanupMu.Lock()
	l.repositoryCleanupClosed = true
	runtime := l.repositoryCleanup
	l.repositoryCleanupMu.Unlock()
	if runtime != nil {
		runtime.mu.Lock()
		runtime.closed = true
		l.syncPausedAbandonedRepoRestoreCountLocked(runtime)
		runtime.mu.Unlock()
		runtime.cancel()
	}
	return runtime
}

// StopRepositoryCleanupForTest stops the cleanup runtime and joins its
// goroutines without waiting on active reader leases, so a restart test can
// release a pinned lease afterwards without racing the cleanup worker.
func (l *CheckoutLifecycle) StopRepositoryCleanupForTest() {
	if l == nil {
		return
	}
	l.closeRepositoryCleanup()
}

func (l *CheckoutLifecycle) closeRepositoryCleanup() {
	runtime := l.cancelRepositoryCleanup()
	if runtime != nil {
		<-runtime.done
		runtime.waiters.Wait()
	}
}
