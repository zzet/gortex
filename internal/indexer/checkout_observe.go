package indexer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/viewmetrics"
)

const (
	checkoutObservationTimeout = 250 * time.Millisecond
	// checkoutObservationWorkTimeout bounds one attempt of a discovery. An
	// attempt that runs out keeps the stages it completed; the next attempt
	// resumes from them.
	checkoutObservationWorkTimeout = 30 * time.Second
	// checkoutObservationSpawnTimeout bounds each Git-bearing step of an attempt.
	checkoutObservationSpawnTimeout = 10 * time.Second
	// Retryable failures back off from the first delay, doubling up to the
	// last, between attempts.
	checkoutObservationBackoffMin = time.Second
	checkoutObservationBackoffMax = 30 * time.Second
	// An entry no request has touched for this long is retired, whatever
	// stage it reached.
	checkoutObservationIdleTTL = 10 * time.Minute
	// A positively stale entry keeps answering stale for this long before a
	// new request may restart discovery, so a flapping marker cannot turn
	// every frame into a fresh proof.
	checkoutObservationStaleHold = 5 * time.Second
	// Verdicts that no discovery is possible are remembered this long, or
	// until a family or tracking change makes them stale.
	checkoutObservationVerdictTTL = 30 * time.Second
	// At most this many completed entries are kept for later callers; the
	// least recently used one is retired to admit another.
	checkoutObservationRetainedCapacity = 256
	// A family runs at most this many discoveries at once. Reaching it refuses
	// only that family's new paths.
	checkoutObservationFamilyCapacity = 8
	// Workers still running after their entry was cancelled (Git or a mount
	// that ignores cancellation) are bounded daemon-wide. Reaching it refuses
	// only families that own such a worker.
	checkoutObservationStuckCapacity = 32
)

// Reasons a CheckoutDiscoveryPendingError carries. Every one is retryable.
const (
	checkoutDiscoveryInProgress     = "in_progress"
	checkoutDiscoveryDraining       = "draining"
	checkoutDiscoveryFamilyCapacity = "family_capacity"
	checkoutDiscoveryStuckCapacity  = "stuck_capacity"
)

// checkoutObservationStage is how far a discovery entry has come. Completed
// stages survive a retryable failure.
type checkoutObservationStage int

const (
	observationStageStarted checkoutObservationStage = iota
	observationStageResolved
	observationStageListed
	observationStageSelected
	observationStageProven
	observationStageAuthorized
	observationStageAllocated
)

func (s checkoutObservationStage) String() string {
	switch s {
	case observationStageResolved:
		return "resolved"
	case observationStageListed:
		return "listed"
	case observationStageSelected:
		return "selected"
	case observationStageProven:
		return "proven"
	case observationStageAuthorized:
		return "authorized"
	case observationStageAllocated:
		return "allocated"
	}
	return "started"
}

// CheckoutDiscoveryPendingError refuses a request whose checkout discovery
// cannot answer yet. It applies to Root, the checkout root holding the
// requested path, in Family; no request outside Root is refused because of it.
// Stage, Attempt and RetryAfter describe the joined discovery when there is
// one: the stage it completed, its attempt number, and the backoff before its
// next attempt (zero while an attempt runs).
type CheckoutDiscoveryPendingError struct {
	Root       string
	Family     string
	Reason     string
	Stage      string
	Attempt    int
	RetryAfter time.Duration
	cause      error
}

func (e *CheckoutDiscoveryPendingError) Error() string {
	msg := fmt.Sprintf("%v: checkout discovery is pending for %s (family %s, reason %s)", ErrCheckoutMutationBusy, e.Root, e.Family, e.Reason)
	if e.cause != nil {
		msg += ": " + e.cause.Error()
	}
	return msg
}

// Unwrap keeps the refusal a retryable busy-lane error and its cause, such as
// the request deadline, inspectable.
func (e *CheckoutDiscoveryPendingError) Unwrap() []error {
	if e.cause == nil {
		return []error{ErrCheckoutMutationBusy}
	}
	return []error{ErrCheckoutMutationBusy, e.cause}
}

// checkoutObservationTarget is what a request learns from its .git marker,
// without running Git, before its discovery may take capacity.
type checkoutObservationTarget struct {
	root, familyID string
}

func (t checkoutObservationTarget) refusal(reason string) error {
	return &CheckoutDiscoveryPendingError{Root: t.root, Family: t.familyID, Reason: reason}
}

// verdictKey names a target in the negative verdict cache. The marker's
// family is part of it, so a marker that starts naming another family is a
// different key and never inherits a remembered negative.
func (t checkoutObservationTarget) verdictKey() string {
	return t.root + "\x00" + t.familyID
}

type checkoutObservationProof struct {
	inventory    *gitstate.FamilyInventory
	familyID     string
	selected     gitstate.WorktreeRecord
	primary      store_sqlite.DedicatedGraph
	rootInfo     os.FileInfo
	gitInfo      os.FileInfo
	commonInfo   os.FileInfo
	gitMarker    checkoutObservationMarker
	commonMarker checkoutObservationMarker
}

type checkoutObservationMarker struct {
	info   os.FileInfo
	bytes  []byte
	absent bool
}

// checkoutObservationStatus is the published, copy-on-write state of one
// discovery entry.
type checkoutObservationStatus struct {
	stage      checkoutObservationStage
	attempt    int
	retryAfter time.Duration
	reason     string
}

// checkoutObservationRegistry is the lifecycle's discovery state beyond the
// entry map: the context every entry derives from, the negative verdict
// cache and test seams. observationMu guards everything here except epoch.
type checkoutObservationRegistry struct {
	ctx      context.Context
	cancel   context.CancelFunc
	verdicts map[string]checkoutObservationVerdict
	// epoch moves on every family upsert and untrack; a verdict cached under
	// an older epoch is ignored.
	epoch atomic.Uint64
	// Test seams; zero means the production value. Set before any entry.
	readMarker       func(path string) (checkoutObservationMarker, error)
	backoffMin       time.Duration
	idleTTL          time.Duration
	retainedCapacity int
}

// checkoutObservationVerdict remembers that a target has nothing to
// discover: err nil means "not a checkout" or "unknown family", otherwise
// the refusal (no primary graph) callers receive.
type checkoutObservationVerdict struct {
	err   error
	until time.Time
	epoch uint64
}

// invalidateCheckoutObservationVerdicts forgets every remembered negative.
// It runs after a family is written and after an untrack, so the next frame
// in a newly tracked family starts discovery at once.
func (l *CheckoutLifecycle) invalidateCheckoutObservationVerdicts() {
	if l != nil {
		l.observation.epoch.Add(1)
	}
}

type checkoutObservationJob struct {
	// The checkout and family the job was started for. Refusals of requests
	// that join it name these, whatever those requests' markers read now.
	checkoutObservationTarget
	ctx        context.Context
	cancel     context.CancelFunc
	proofReady chan struct{}
	authorized chan struct{} // closed by approveCheckoutObservation only
	done       chan struct{}
	proof      *checkoutObservationProof
	proofErr   error
	checkout   store_sqlite.Checkout
	found      bool
	err        error

	key     string // its observationJobs key
	started time.Time
	// overdueAt is when the Git work running now passes its attempt limit,
	// zero while no attempt runs. Git that ignores cancellation keeps an
	// attempt running past it; the entry then drains like a cancelled one.
	overdueAt atomic.Int64
	lastTouch atomic.Int64 // unix nanoseconds of the last request that used it
	spawns    atomic.Int64 // Git processes this entry started
	status    atomic.Pointer[checkoutObservationStatus]
	// verdict is the negative this entry ended with, for the verdict cache.
	verdict *checkoutObservationVerdict
}

func (job *checkoutObservationJob) touch() { job.lastTouch.Store(time.Now().UnixNano()) }

// startAttempt bounds the Git work starting now by limit and returns its
// context; endAttempt marks it finished.
func (job *checkoutObservationJob) startAttempt(limit time.Duration) (context.Context, context.CancelFunc) {
	job.overdueAt.Store(time.Now().Add(limit).UnixNano())
	return context.WithTimeout(job.ctx, limit)
}

func (job *checkoutObservationJob) endAttempt() { job.overdueAt.Store(0) }

// draining reports an entry that no new request may join: cancelled, or
// still running Git past its attempt limit. Either way its worker may not
// have exited, so it keeps counting against capacity until it does.
func (job *checkoutObservationJob) draining() bool {
	if job.ctx.Err() != nil {
		return true
	}
	at := job.overdueAt.Load()
	return at != 0 && time.Now().UnixNano() > at
}

func (job *checkoutObservationJob) idleFor() time.Duration {
	return time.Since(time.Unix(0, job.lastTouch.Load()))
}

func (job *checkoutObservationJob) setStatus(stage checkoutObservationStage, attempt int, retryAfter time.Duration, reason string) {
	job.status.Store(&checkoutObservationStatus{stage: stage, attempt: attempt, retryAfter: retryAfter, reason: reason})
}

// pendingRefusal is the in_progress refusal for a request that joined job.
func (job *checkoutObservationJob) pendingRefusal(cause error) *CheckoutDiscoveryPendingError {
	err := &CheckoutDiscoveryPendingError{Root: job.root, Family: job.familyID, Reason: checkoutDiscoveryInProgress, cause: cause}
	if status := job.status.Load(); status != nil {
		err.Stage, err.Attempt, err.RetryAfter = status.stage.String(), status.attempt, status.retryAfter
	}
	return err
}

// ObserveCheckoutPath gives a first request in a newly added worktree its
// automatic identity. Only an already known Git family can be observed: this
// is not explicit tracking, and never creates a dedicated graph or config
// entry. Requests wait at most 250ms. The discovery itself is one entry per
// checkout root, owned by the lifecycle: every request in that checkout joins
// it, and it keeps the stages it completed across retryable failures, so
// slow Git delays it but never makes it start over. Graph builds use existing
// activation.
//
// found=false, err=nil means the path has no known family to serve it from;
// that is decided from its .git marker before any discovery work starts. A
// busy/error outcome carries no permission to fall through to another graph.
// Explicit selectors must provide an authorizer for the known primary prefix;
// it runs outside locks and before any catalog observation or build activation.
func (l *CheckoutLifecycle) ObserveCheckoutPath(ctx context.Context, path string, authorize ...func(string) error) (checkout store_sqlite.Checkout, found bool, err error) {
	if l == nil || l.catalog == nil || l.rec == nil || path == "" || !filepath.IsAbs(path) {
		return checkout, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return checkout, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, checkoutObservationTimeout)
	defer cancel()
	var target checkoutObservationTarget
	var joined *checkoutObservationJob
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
			if errors.Is(ctx.Err(), context.Canceled) {
				return
			}
		}
		var pending *CheckoutDiscoveryPendingError
		if err != nil && !errors.As(err, &pending) && (errors.Is(err, context.DeadlineExceeded) || retryableCheckoutRefreshError(err)) {
			if joined != nil {
				err = joined.pendingRefusal(err)
			} else {
				err = &CheckoutDiscoveryPendingError{Root: target.root, Family: target.familyID, Reason: checkoutDiscoveryInProgress, cause: err}
			}
		}
	}()
	path = pathkey.CanonicalExistingRoot(path)
	target, ok := l.observationTarget(path)
	if !ok {
		return checkout, false, nil
	}
	// A discovery running for a checkout nested deeper than the one the
	// marker names now still answers the path, whatever the marker read finds:
	// a nested worktree whose .git vanished mid-discovery is refused for its
	// own checkout, never answered by the enclosing one.
	key, start := target.root, false
	if nested, ok := l.nestedObservation(path, target); ok {
		key, target = nested.key, nested.checkoutObservationTarget
	} else {
		if verdict, cached := l.cachedObservationVerdict(target); cached {
			return checkout, false, verdict.err
		}
		if start, err = l.observationFamilyKnown(ctx, target); err != nil {
			return checkout, false, err
		}
	}
	// The entry is keyed by the checkout root, so every request in one
	// checkout shares it. A discovery already running for this root still
	// answers it, so a binding that changed under its pending proof is
	// reported stale.
	job, err := l.checkoutObservation(key, target, start)
	if err != nil || job == nil {
		return checkout, false, err
	}
	joined = job
	// Refusals from here on name the joined discovery's checkout.
	target = job.checkoutObservationTarget
	select {
	case <-ctx.Done():
		return checkout, false, ctx.Err()
	case <-job.proofReady:
	}
	if job.proofErr != nil || job.proof == nil {
		return checkout, false, job.proofErr
	}
	// Authorizers belong to callers and never run in detached workers. Even a
	// completed shared job cannot expose its result to an unauthorized caller.
	for _, allow := range authorize {
		if allow != nil {
			if err := allow(job.proof.primary.RepoPrefix); err != nil {
				return checkout, false, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return checkout, false, err
	}
	if err := l.approveCheckoutObservation(job); err != nil {
		return checkout, false, err
	}
	select {
	case <-ctx.Done():
		return checkout, false, ctx.Err()
	case <-job.done:
	}
	if job.err != nil || !job.found {
		return checkout, false, job.err
	}
	// Cached completion is not permanent authority: deletion, replacement and
	// primary changes invalidate the proof before any identity is returned.
	if err := l.validateCheckoutObservation(ctx, job.proof); err != nil {
		return checkout, false, job.invalidateStaleProof(err)
	}
	checkout, found, err = l.catalog.GetCheckout(ctx, job.checkout.CheckoutID)
	if err != nil || !found {
		return store_sqlite.Checkout{}, false, err
	}
	if checkout.Incarnation != job.checkout.Incarnation || !sameMutationRoot(checkout.RootPath, job.proof.selected.Path) {
		return store_sqlite.Checkout{}, false, ErrCheckoutMutationStale
	}
	return checkout, true, nil
}

func (job *checkoutObservationJob) invalidateStaleProof(err error) error {
	// Reader timeouts and catalog failures refuse that request, but do not
	// prove the shared identity stale. Leave its bounded completion available
	// for another caller to reauthorize and revalidate; only positive identity
	// invalidation discards it.
	if errors.Is(err, ErrCheckoutMutationStale) {
		job.cancel()
	}
	return err
}

// observationTarget names path's checkout root and family from its .git
// marker alone. A path outside Git has nothing to observe and never takes a
// discovery slot; ordinary scope resolution handles it. The entry's own proof
// still resolves the family.
func (l *CheckoutLifecycle) observationTarget(path string) (checkoutObservationTarget, bool) {
	root, commonDir, ok := gitstate.MarkerCommonDir(path)
	if !ok {
		return checkoutObservationTarget{}, false
	}
	return checkoutObservationTarget{root: pathkey.CanonicalExistingRoot(root), familyID: FamilyIDFor(commonDir)}, true
}

// nestedObservation is the deepest registered entry whose checkout holds
// path and lies below target's root.
func (l *CheckoutLifecycle) nestedObservation(path string, target checkoutObservationTarget) (*checkoutObservationJob, bool) {
	l.observationMu.Lock()
	defer l.observationMu.Unlock()
	var deepest *checkoutObservationJob
	for _, job := range l.observationJobs {
		if job.root == "" || len(job.root) <= len(target.root) || !pathkey.HasPathPrefix(path, job.root) {
			continue
		}
		if deepest == nil || len(job.root) > len(deepest.root) {
			deepest = job
		}
	}
	return deepest, deepest != nil
}

// observationFamilyKnown reports whether the catalog knows target's family,
// remembering an unknown family in the verdict cache.
func (l *CheckoutLifecycle) observationFamilyKnown(ctx context.Context, target checkoutObservationTarget) (bool, error) {
	epoch := l.observation.epoch.Load()
	_, known, err := l.catalog.GetRepositoryFamily(ctx, target.familyID)
	if err == nil && !known {
		l.rememberObservationVerdict(target, checkoutObservationVerdict{epoch: epoch})
	}
	return known, err
}

// cachedObservationVerdict returns a remembered negative for target.
func (l *CheckoutLifecycle) cachedObservationVerdict(target checkoutObservationTarget) (checkoutObservationVerdict, bool) {
	l.observationMu.Lock()
	defer l.observationMu.Unlock()
	verdict, ok := l.observation.verdicts[target.verdictKey()]
	if !ok {
		return checkoutObservationVerdict{}, false
	}
	if verdict.epoch != l.observation.epoch.Load() || !time.Now().Before(verdict.until) {
		delete(l.observation.verdicts, target.verdictKey())
		return checkoutObservationVerdict{}, false
	}
	return verdict, true
}

// rememberObservationVerdict caches a negative read at verdict.epoch. A
// family written since then has moved the epoch, and the verdict is dropped.
func (l *CheckoutLifecycle) rememberObservationVerdict(target checkoutObservationTarget, verdict checkoutObservationVerdict) {
	if target.root == "" || verdict.epoch != l.observation.epoch.Load() {
		return
	}
	verdict.until = time.Now().Add(checkoutObservationVerdictTTL)
	l.observationMu.Lock()
	defer l.observationMu.Unlock()
	if l.observationClosed {
		return
	}
	if l.observation.verdicts == nil {
		l.observation.verdicts = make(map[string]checkoutObservationVerdict)
	}
	now := time.Now()
	for key, old := range l.observation.verdicts {
		if !now.Before(old.until) {
			delete(l.observation.verdicts, key)
		}
	}
	l.observation.verdicts[target.verdictKey()] = verdict
}

// checkoutObservation joins key's running discovery. Without one it starts
// a discovery when start is set and target's family has capacity, and
// otherwise returns no job.
func (l *CheckoutLifecycle) checkoutObservation(key string, target checkoutObservationTarget, start bool) (*checkoutObservationJob, error) {
	l.observationMu.Lock()
	defer l.observationMu.Unlock()
	if l.observationClosed {
		return nil, ErrCheckoutRefreshStopped
	}
	if job := l.observationJobs[key]; job != nil {
		if !job.draining() {
			job.touch()
			if !channelClosed(job.done) {
				viewmetrics.Count(viewmetrics.CheckoutObservationResumesTotal)
			}
			return job, nil
		}
		return nil, job.refusal(checkoutDiscoveryDraining)
	}
	if !start {
		return nil, nil
	}
	if err := l.observationCapacityRefusal(target); err != nil {
		return nil, err
	}
	l.retireRetainedObservations()
	if l.observationJobs == nil {
		l.observationJobs = make(map[string]*checkoutObservationJob)
	}
	if l.observation.ctx == nil {
		l.observation.ctx, l.observation.cancel = context.WithCancel(context.Background())
	}
	ctx, cancel := context.WithCancel(l.observation.ctx)
	job := &checkoutObservationJob{checkoutObservationTarget: target, cancel: cancel, key: key, started: time.Now(),
		proofReady: make(chan struct{}), authorized: make(chan struct{}), done: make(chan struct{})}
	ctx = gitcmd.WithClass(ctx, gitcmd.Interactive)
	if target.root != "" {
		ctx = gitcmd.WithCheckout(ctx, pathkey.IdentityKey(target.root))
	}
	job.ctx = gitcmd.WithSpawnCounter(ctx, &job.spawns)
	job.touch()
	job.setStatus(observationStageStarted, 0, 0, "")
	l.observationJobs[key] = job
	viewmetrics.Count(viewmetrics.CheckoutObservationJobsTotal)
	l.observationWG.Add(1)
	go l.runCheckoutObservation(key, job)
	return job, nil
}

// approveCheckoutObservation lets a proven discovery go on to allocate its
// checkout. Until then it held no slot, so approval needs a free one just as
// starting it did. A refused discovery stays proven, and a later request
// approves it once a slot is free.
func (l *CheckoutLifecycle) approveCheckoutObservation(job *checkoutObservationJob) error {
	l.observationMu.Lock()
	defer l.observationMu.Unlock()
	// A finished or cancelled discovery starts no more Git work; its callers
	// only wait for its result.
	if channelClosed(job.authorized) || channelClosed(job.done) || job.ctx.Err() != nil {
		return nil
	}
	if err := l.observationCapacityRefusal(job.checkoutObservationTarget); err != nil {
		return err
	}
	close(job.authorized)
	return nil
}

// observationCapacityRefusal refuses target when its family has no free
// discovery slot. One family's burst or stall never refuses another family's
// paths. Runs under observationMu, in the critical section that takes the slot.
func (l *CheckoutLifecycle) observationCapacityRefusal(target checkoutObservationTarget) error {
	inFlight, stuck, familyStuck := 0, 0, false
	for _, job := range l.observationJobs {
		if !job.holdsSlot() {
			continue
		}
		expired := job.draining()
		if expired {
			stuck++
		}
		if job.familyID == target.familyID {
			inFlight++
			familyStuck = familyStuck || expired
		}
	}
	if inFlight >= checkoutObservationFamilyCapacity {
		return target.refusal(checkoutDiscoveryFamilyCapacity)
	}
	if familyStuck && stuck >= checkoutObservationStuckCapacity {
		return target.refusal(checkoutDiscoveryStuckCapacity)
	}
	return nil
}

// retireRetainedObservations keeps the completed entries below their cap by
// retiring the least recently used ones. Their workers forget them on exit.
// Runs under observationMu.
func (l *CheckoutLifecycle) retireRetainedObservations() {
	var retained []*checkoutObservationJob
	for _, job := range l.observationJobs {
		if channelClosed(job.done) && job.ctx.Err() == nil {
			retained = append(retained, job)
		}
	}
	limit := checkoutObservationRetainedCapacity
	if l.observation.retainedCapacity > 0 {
		limit = l.observation.retainedCapacity
	}
	for len(retained) >= limit {
		oldest := 0
		for i, job := range retained {
			if job.lastTouch.Load() < retained[oldest].lastTouch.Load() {
				oldest = i
			}
		}
		// Unlist it at once, so its root is not refused as draining while
		// the worker winds down.
		retired := retained[oldest]
		retired.cancel()
		if l.observationJobs[retired.key] == retired {
			delete(l.observationJobs, retired.key)
		}
		retained = append(retained[:oldest], retained[oldest+1:]...)
	}
}

// holdsSlot reports whether job counts against discovery capacity. A finished
// job keeps at most its result, and a proven job that no caller has authorized
// runs no Git work: it only waits for one, and takes a slot when approved.
func (job *checkoutObservationJob) holdsSlot() bool {
	if channelClosed(job.done) {
		return false
	}
	return channelClosed(job.authorized) || !channelClosed(job.proofReady)
}

func (l *CheckoutLifecycle) observationIdleTTL() time.Duration {
	if l.observation.idleTTL > 0 {
		return l.observation.idleTTL
	}
	return checkoutObservationIdleTTL
}

func (l *CheckoutLifecycle) observationAttemptTimeout() time.Duration {
	if l.observationWorkTimeout > 0 {
		return l.observationWorkTimeout
	}
	return checkoutObservationWorkTimeout
}

// runCheckoutObservation is the entry's single writer. It proves the
// checkout, waits for an authorized caller, allocates, and then keeps the
// result for later callers until the entry idles out or is cancelled.
func (l *CheckoutLifecycle) runCheckoutObservation(key string, job *checkoutObservationJob) {
	defer l.observationWG.Done()
	defer job.cancel()
	defer l.forgetCheckoutObservation(key, job)
	var flushed int64
	flush := func() {
		total := job.spawns.Load()
		if total > flushed {
			viewmetrics.Add(viewmetrics.CheckoutObservationGitSpawnsTotal, total-flushed)
			flushed = total
		}
	}
	defer flush()
	l.runCheckoutObservationStages(key, job, flush)
	switch {
	case job.err == nil && job.found:
		// Keep the validated result for callers that timed out or arrive
		// later, until the entry idles out or is retired.
		job.holdUntilIdle(l.observationIdleTTL())
	case errors.Is(job.err, ErrCheckoutMutationStale):
		// Keep answering stale for a while, so retries reuse the refusal
		// instead of admitting a fresh proof straight away.
		timer := time.NewTimer(checkoutObservationStaleHold)
		defer timer.Stop()
		select {
		case <-job.ctx.Done():
		case <-timer.C:
		}
	}
}

// runCheckoutObservationStages drives one entry through its stages and
// closes proofReady and done on every path, after the fields callers read
// behind them are written.
func (l *CheckoutLifecycle) runCheckoutObservationStages(key string, job *checkoutObservationJob, flush func()) {
	proofClosed := false
	end := func(err error) {
		l.finishCheckoutObservation(job, err)
		if !proofClosed {
			close(job.proofReady)
		}
		close(job.done)
	}
	var cp checkoutObservationCheckpoint
	attempt, backoff := 0, l.observationBackoffMin()
	// retry waits out a retryable failure. It reports false when the entry
	// was cancelled or idled out meanwhile.
	retry := func(stage checkoutObservationStage, err error) bool {
		job.setStatus(stage, attempt, backoff, observationFailureReason(err))
		timer := time.NewTimer(backoff)
		defer timer.Stop()
		select {
		case <-job.ctx.Done():
			return false
		case <-timer.C:
		}
		backoff = min(2*backoff, checkoutObservationBackoffMax)
		return job.idleFor() < l.observationIdleTTL()
	}

	// Prove: resolve, list, select and snapshot the checkout.
	var attemptCtx context.Context
	var attemptCancel context.CancelFunc
	for {
		attempt++
		attemptCtx, attemptCancel = job.startAttempt(l.observationAttemptTimeout())
		job.setStatus(cp.stage, attempt, 0, "")
		proof, err := l.proveCheckoutObservation(attemptCtx, key, &cp)
		job.endAttempt()
		flush()
		if err == nil {
			job.proof = proof
			break
		}
		attemptCancel()
		if !retryableObservationError(job.ctx, err) || !retry(cp.stage, err) {
			end(observationTerminalError(job.ctx, err))
			return
		}
	}
	if job.proof == nil {
		// Nothing to discover. No automatic adoption of unknown families.
		attemptCancel()
		job.verdict = &checkoutObservationVerdict{err: cp.negative, epoch: cp.verdictEpoch}
		end(cp.negative)
		return
	}
	close(job.proofReady)
	proofClosed = true
	job.setStatus(observationStageProven, attempt, 0, "")

	// Authorize: an entry started from an explicit-path selector stops here
	// until a caller allowed to use it arrives. Authorization inside the
	// proving attempt keeps that attempt's listing; a later one re-lists.
	sameAttempt := false
	select {
	case <-job.authorized:
		sameAttempt = true
	case <-attemptCtx.Done():
	}
	attemptCancel()
	if !sameAttempt && !job.waitAuthorized(l.observationIdleTTL()) {
		end(observationTerminalError(job.ctx, context.Canceled))
		return
	}

	// Allocate. Every allocation attempt after the proving one re-lists, so
	// the HEAD it records never predates the attempt.
	for {
		if !sameAttempt {
			attempt++
		}
		job.setStatus(observationStageAuthorized, attempt, 0, "")
		ctx, cancel := job.startAttempt(l.observationAttemptTimeout())
		proof := job.proof
		var err error
		if !sameAttempt {
			proof, err = l.relistCheckoutObservation(ctx, key, job.proof)
		}
		if err == nil {
			var action reconcile.CheckoutAction
			job.checkout, job.found, action, err = l.allocateCheckoutObservation(ctx, proof)
			if err == nil && action == reconcile.ActionIdentityAllocated {
				viewmetrics.Observe(viewmetrics.CheckoutFirstSightingSeconds, time.Since(job.started))
			}
		}
		cancel()
		job.endAttempt()
		flush()
		sameAttempt = false
		if err == nil {
			job.setStatus(observationStageAllocated, attempt, 0, "")
			end(nil)
			return
		}
		job.found = false
		if !retryableObservationError(job.ctx, err) || !retry(observationStageAuthorized, err) {
			end(observationTerminalError(job.ctx, err))
			return
		}
	}
}

func (l *CheckoutLifecycle) observationBackoffMin() time.Duration {
	if l.observation.backoffMin > 0 {
		return l.observation.backoffMin
	}
	return checkoutObservationBackoffMin
}

// waitAuthorized waits for an authorized caller, giving up when the entry is
// cancelled or no request has touched it for idle.
func (job *checkoutObservationJob) waitAuthorized(idle time.Duration) bool {
	for {
		remaining := idle - job.idleFor()
		if remaining <= 0 {
			return false
		}
		timer := time.NewTimer(remaining)
		select {
		case <-job.authorized:
			timer.Stop()
			return job.ctx.Err() == nil
		case <-job.ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// holdUntilIdle returns once the entry is cancelled or idle.
func (job *checkoutObservationJob) holdUntilIdle(idle time.Duration) {
	for {
		remaining := idle - job.idleFor()
		if remaining <= 0 {
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-job.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// finishCheckoutObservation records how the entry ended and, for a negative
// verdict, remembers it for its target.
func (l *CheckoutLifecycle) finishCheckoutObservation(job *checkoutObservationJob, err error) {
	if job.proof == nil {
		job.proofErr = err
	}
	job.err = err
	outcome := viewmetrics.ObservationOutcomeNone
	switch {
	case err == nil && job.found:
		outcome = viewmetrics.ObservationOutcomeFound
	case errors.Is(err, ErrCheckoutMutationStale):
		outcome = viewmetrics.ObservationOutcomeStale
		// A positive invalidation: the next request restarts discovery.
		viewmetrics.Count(viewmetrics.CheckoutObservationRestartsTotal)
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		outcome = viewmetrics.ObservationOutcomeCanceled
	case err != nil && !errors.Is(err, ErrCheckoutNotTracked):
		outcome = viewmetrics.ObservationOutcomeError
	}
	viewmetrics.Observe(viewmetrics.CheckoutObservationSeconds, time.Since(job.started), outcome)
	if job.verdict != nil {
		l.rememberObservationVerdict(job.checkoutObservationTarget, *job.verdict)
	}
}

// retryableObservationError reports whether a failed attempt may keep its
// completed stages and try again: a Git slot wait or a Git call that ran out
// of time, SQLite BUSY/LOCKED, and a marker read error other than not-exist.
// Nothing is retryable once the entry itself is cancelled, and positive
// invalidation never is.
func retryableObservationError(entry context.Context, err error) bool {
	if err == nil || entry.Err() != nil || errors.Is(err, ErrCheckoutMutationStale) {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errObservationMarkerRead) || retryableCheckoutRefreshError(err)
}

// observationTerminalError adds the entry's own cancellation to err.
func observationTerminalError(entry context.Context, err error) error {
	if err != nil && entry.Err() != nil && !errors.Is(err, entry.Err()) {
		return errors.Join(entry.Err(), err)
	}
	return err
}

// observationFailureReason classifies a retryable failure for the
// published state. It never carries a path.
func observationFailureReason(err error) string {
	switch {
	case errors.Is(err, errObservationMarkerRead):
		return "marker_read"
	case errors.Is(err, context.DeadlineExceeded):
		return "git_timeout"
	default:
		return "store_busy"
	}
}

func (l *CheckoutLifecycle) forgetCheckoutObservation(key string, job *checkoutObservationJob) {
	l.observationMu.Lock()
	if l.observationJobs[key] == job {
		delete(l.observationJobs, key)
	}
	l.observationMu.Unlock()
}

func (l *CheckoutLifecycle) cancelCheckoutObservations() {
	l.observationMu.Lock()
	l.observationClosed = true
	jobs := make([]*checkoutObservationJob, 0, len(l.observationJobs))
	for _, job := range l.observationJobs {
		jobs = append(jobs, job)
	}
	cancel := l.observation.cancel
	l.observation.verdicts = nil
	l.observationMu.Unlock()
	for _, job := range jobs {
		job.cancel()
	}
	if cancel != nil {
		cancel()
	}
}

func (l *CheckoutLifecycle) closeCheckoutObservations() {
	l.cancelCheckoutObservations()
	l.observationWG.Wait()
}

// errObservationMarkerRead marks a marker that exists but could not be read
// this time. It is retryable; an absent marker is not.
var errObservationMarkerRead = errors.New("checkout marker read failed")

// checkoutObservationCheckpoint is what an entry keeps of its completed
// stages. Only the entry's worker touches it.
type checkoutObservationCheckpoint struct {
	stage        checkoutObservationStage
	family       gitstate.FamilyMarker
	familyID     string
	gitMarker    checkoutObservationMarker
	commonMarker checkoutObservationMarker
	// negative is the error a "nothing to discover" verdict answers with,
	// and verdictEpoch the cache epoch read before the facts behind it.
	negative     error
	verdictEpoch uint64
}

// prepareCheckoutObservation proves path's checkout in one pass with no
// retained stages.
func (l *CheckoutLifecycle) prepareCheckoutObservation(ctx context.Context, path string) (*checkoutObservationProof, error) {
	var cp checkoutObservationCheckpoint
	proof, err := l.proveCheckoutObservation(ctx, path, &cp)
	if err == nil && proof == nil {
		return nil, cp.negative
	}
	return proof, err
}

// proveCheckoutObservation advances cp from the stage it reached to a proof.
// A nil proof with a nil error is a verdict that there is nothing to
// discover; cp.negative carries the error callers receive for it. A proving
// attempt never reuses a listing from an earlier attempt: the listing and the
// snapshots that validate it are taken together.
func (l *CheckoutLifecycle) proveCheckoutObservation(ctx context.Context, path string, cp *checkoutObservationCheckpoint) (*checkoutObservationProof, error) {
	if cp.stage < observationStageResolved {
		epoch := l.observation.epoch.Load()
		negative, err := l.resolveCheckoutObservation(ctx, path, cp)
		if err != nil {
			return nil, err
		}
		if negative {
			cp.negative, cp.verdictEpoch = nil, epoch
			return nil, nil
		}
	}
	// A new attempt keeps the resolved stage and lists again.
	cp.stage = observationStageResolved
	inventory, err := l.listCheckoutObservation(ctx, path, cp.family)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), err)
		}
		// Not a Git checkout; ordinary scope resolution may continue.
		cp.negative, cp.verdictEpoch = nil, l.observation.epoch.Load()
		return nil, nil
	}
	if !sameMutationRoot(cp.family.GitDir, inventory.GitDir) || !sameMutationRoot(cp.family.CommonDir, inventory.CommonDir) {
		return nil, ErrCheckoutMutationStale
	}
	cp.stage = observationStageListed
	selected := selectObservedRecord(inventory, path)
	if selected == nil {
		return nil, fmt.Errorf("%w: Git did not identify the selected working copy", ErrCheckoutMutationStale)
	}
	cp.stage = observationStageSelected
	epoch := l.observation.epoch.Load()
	primary, err := l.observationPrimary(ctx, cp.familyID)
	if errors.Is(err, ErrCheckoutNotTracked) {
		cp.negative, cp.verdictEpoch = err, epoch
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	proof := &checkoutObservationProof{inventory: inventory, familyID: cp.familyID, selected: *selected, primary: primary,
		gitMarker: cp.gitMarker, commonMarker: cp.commonMarker}
	if proof.rootInfo, err = checkoutRootFileInfo(selected.Path); err != nil {
		return nil, err
	}
	if proof.gitInfo, err = checkoutRootFileInfo(inventory.GitDir); err != nil {
		return nil, err
	}
	if proof.commonInfo, err = checkoutRootFileInfo(inventory.CommonDir); err != nil {
		return nil, err
	}
	if !pathkey.SamePathIdentity(selected.Path, cp.family.Root) {
		return nil, ErrCheckoutMutationStale
	}
	// The marker snapshots were taken before the listing. Any change to them
	// since, a rebound .git among them, fails this validation.
	if err := l.validateCheckoutObservation(ctx, proof); err != nil {
		return nil, err
	}
	cp.stage = observationStageProven
	return proof, nil
}

// resolveCheckoutObservation is the resolved stage: the family directories,
// the family's catalog row, and snapshots of the two marker files the proof
// rests on. negative reports a path with nothing to discover.
func (l *CheckoutLifecycle) resolveCheckoutObservation(ctx context.Context, path string, cp *checkoutObservationCheckpoint) (negative bool, err error) {
	spawnCtx, cancel := context.WithTimeout(ctx, checkoutObservationSpawnTimeout)
	defer cancel()
	family, err := gitstate.ResolveFamilyMarker(spawnCtx, path)
	if err != nil {
		if ctx.Err() != nil || spawnCtx.Err() != nil {
			return false, errors.Join(context.DeadlineExceeded, err)
		}
		return true, nil // Not a Git checkout; ordinary scope resolution may continue.
	}
	// Unknown families cannot grant an automatic checkout identity. Avoid
	// listing their unrelated worktrees.
	familyID := FamilyIDFor(family.CommonDir)
	row, known, err := l.catalog.GetRepositoryFamily(ctx, familyID)
	if err != nil {
		return false, err
	}
	if !known {
		return true, nil
	}
	if !sameMutationRoot(row.CommonDirIdentity, family.CommonDir) {
		return false, ErrCheckoutMutationStale
	}
	gitMarker, err := l.readObservationMarker(filepath.Join(family.Root, ".git"))
	if err != nil {
		return false, err
	}
	if gitMarker.absent || !observationMarkerNames(gitMarker, family.Root, family.GitDir) {
		return false, ErrCheckoutMutationStale
	}
	commonMarker, err := l.readObservationMarker(filepath.Join(family.GitDir, "commondir"))
	if err != nil {
		return false, err
	}
	if !observationCommonMarkerNames(commonMarker, family) {
		return false, ErrCheckoutMutationStale
	}
	cp.family, cp.familyID, cp.gitMarker, cp.commonMarker = family, familyID, gitMarker, commonMarker
	return false, nil
}

// listCheckoutObservation is the listed stage: one listing of the family
// that annotates only the selected checkout.
func (l *CheckoutLifecycle) listCheckoutObservation(ctx context.Context, path string, family gitstate.FamilyMarker) (*gitstate.FamilyInventory, error) {
	ctx, cancel := context.WithTimeout(ctx, checkoutObservationSpawnTimeout)
	defer cancel()
	if l.observationInventory != nil {
		return l.observationInventory(ctx, path)
	}
	return gitstate.InventorySelected(ctx, family, path)
}

// relistCheckoutObservation refreshes a proof's listing for an allocation
// attempt later than the proving one. The checkout it selects must be the
// proven one.
func (l *CheckoutLifecycle) relistCheckoutObservation(ctx context.Context, path string, proof *checkoutObservationProof) (*checkoutObservationProof, error) {
	family := gitstate.FamilyMarker{Root: proof.selected.Path, GitDir: proof.inventory.GitDir, CommonDir: proof.inventory.CommonDir, AdminName: proof.selected.AdminName}
	inventory, err := l.listCheckoutObservation(ctx, path, family)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), err)
		}
		return nil, fmt.Errorf("%w: %w", ErrCheckoutMutationStale, err)
	}
	if !sameMutationRoot(proof.inventory.GitDir, inventory.GitDir) || !sameMutationRoot(proof.inventory.CommonDir, inventory.CommonDir) {
		return nil, ErrCheckoutMutationStale
	}
	selected := selectObservedRecord(inventory, path)
	if selected == nil || !sameMutationRoot(selected.Path, proof.selected.Path) || selected.AdminName != proof.selected.AdminName {
		return nil, ErrCheckoutMutationStale
	}
	fresh := *proof
	fresh.inventory, fresh.selected = inventory, *selected
	return &fresh, nil
}

// selectObservedRecord is the working copy holding path whose own Git
// directory is the inventory's: the checkout the listing was taken from.
func selectObservedRecord(inv *gitstate.FamilyInventory, path string) *gitstate.WorktreeRecord {
	for i := range inv.Records {
		record := &inv.Records[i]
		gitDir := inv.CommonDir
		if !record.IsMain {
			gitDir = filepath.Join(inv.CommonDir, "worktrees", record.AdminName)
		}
		if !record.Bare && record.AdminName != "" && sameMutationRoot(gitDir, inv.GitDir) && checkoutObservationContains(path, record.Path) {
			return record
		}
	}
	return nil
}

func (l *CheckoutLifecycle) readObservationMarker(path string) (checkoutObservationMarker, error) {
	read := readCheckoutObservationMarker
	if l.observation.readMarker != nil {
		read = l.observation.readMarker
	}
	marker, err := read(path)
	if err != nil && !errors.Is(err, ErrCheckoutMutationStale) {
		return marker, fmt.Errorf("%w: %w", errObservationMarkerRead, err)
	}
	return marker, err
}

// observationMarkerNames reports whether a .git snapshot names gitDir: the
// directory itself for a main checkout, or a gitfile pointing at it.
func observationMarkerNames(marker checkoutObservationMarker, root, gitDir string) bool {
	if marker.info.IsDir() {
		return sameDirectory(filepath.Join(root, ".git"), gitDir)
	}
	target, ok := strings.CutPrefix(strings.TrimRight(string(marker.bytes), "\r\n"), "gitdir: ")
	if !ok || target == "" {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	return sameDirectory(target, gitDir)
}

// observationCommonMarkerNames reports whether a commondir snapshot names
// family's common directory. A main checkout has none.
func observationCommonMarkerNames(marker checkoutObservationMarker, family gitstate.FamilyMarker) bool {
	if marker.absent {
		return sameDirectory(family.GitDir, family.CommonDir)
	}
	rel := strings.TrimSpace(string(marker.bytes))
	if rel == "" {
		return false
	}
	if !filepath.IsAbs(rel) {
		rel = filepath.Join(family.GitDir, rel)
	}
	return sameDirectory(rel, family.CommonDir)
}

func readCheckoutObservationMarker(path string) (checkoutObservationMarker, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return checkoutObservationMarker{absent: true}, nil
	}
	if err != nil {
		return checkoutObservationMarker{}, err
	}
	defer file.Close()
	return readOpenObservationMarker(file)
}

func readOpenObservationMarker(file *os.File) (checkoutObservationMarker, error) {
	info, err := file.Stat() // Eager physical identity on Windows as well.
	if err != nil {
		return checkoutObservationMarker{}, err
	}
	marker := checkoutObservationMarker{info: info}
	if !info.IsDir() {
		const maxMarkerBytes = 64 * 1024
		marker.bytes, err = io.ReadAll(io.LimitReader(file, maxMarkerBytes+1))
		if len(marker.bytes) > maxMarkerBytes {
			return checkoutObservationMarker{}, ErrCheckoutMutationStale
		}
	}
	return marker, err
}

func checkoutObservationMarkerMatches(path string, expected checkoutObservationMarker) bool {
	actual, err := readCheckoutObservationMarker(path)
	if err != nil || actual.absent != expected.absent {
		return false
	}
	return actual.absent || (os.SameFile(actual.info, expected.info) && bytes.Equal(actual.bytes, expected.bytes))
}

func (l *CheckoutLifecycle) validateCheckoutObservation(ctx context.Context, proof *checkoutObservationProof) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := checkoutRootFileInfo(proof.selected.Path)
	if err != nil || !os.SameFile(root, proof.rootInfo) {
		return ErrCheckoutMutationStale
	}
	gitDir, err := checkoutRootFileInfo(proof.inventory.GitDir)
	if err != nil || !os.SameFile(gitDir, proof.gitInfo) {
		return ErrCheckoutMutationStale
	}
	commonDir, err := checkoutRootFileInfo(proof.inventory.CommonDir)
	if err != nil || !os.SameFile(commonDir, proof.commonInfo) {
		return ErrCheckoutMutationStale
	}
	if !checkoutObservationMarkerMatches(filepath.Join(proof.selected.Path, ".git"), proof.gitMarker) ||
		!checkoutObservationMarkerMatches(filepath.Join(proof.inventory.GitDir, "commondir"), proof.commonMarker) {
		return ErrCheckoutMutationStale
	}
	primary, err := l.observationPrimary(ctx, proof.familyID)
	if err != nil {
		return err
	}
	if primary.GraphID != proof.primary.GraphID || primary.RepoPrefix != proof.primary.RepoPrefix {
		return ErrCheckoutMutationStale
	}
	return nil
}

func (l *CheckoutLifecycle) applyCheckoutObservation(ctx context.Context, proof *checkoutObservationProof) (store_sqlite.Checkout, bool, error) {
	checkout, found, _, err := l.allocateCheckoutObservation(ctx, proof)
	return checkout, found, err
}

// allocateCheckoutObservation is the allocated stage: the guarded catalog
// allocation, rechecked against the proof, and activation of the result.
func (l *CheckoutLifecycle) allocateCheckoutObservation(ctx context.Context, proof *checkoutObservationProof) (store_sqlite.Checkout, bool, reconcile.CheckoutAction, error) {
	if err := l.validateCheckoutObservation(ctx, proof); err != nil {
		return store_sqlite.Checkout{}, false, "", err
	}
	spawnCtx, cancel := context.WithTimeout(ctx, checkoutObservationSpawnTimeout)
	defer cancel()
	entry, err := l.rec.ObserveCheckoutWithAdmission(spawnCtx, proof.familyID, proof.selected.Path, func() error {
		return l.validateCheckoutObservation(ctx, proof)
	}, proof.inventory)
	if err != nil {
		return store_sqlite.Checkout{}, false, "", err
	}
	if !entry.Durable || entry.CheckoutID == "" {
		return store_sqlite.Checkout{}, false, "", fmt.Errorf("%w: %s", ErrCheckoutNotTracked, entry.Detail)
	}
	checkout, found, err := l.catalog.GetCheckout(ctx, entry.CheckoutID)
	if err != nil || !found {
		return checkout, found, "", err
	}
	if checkout.Incarnation != entry.Incarnation || !sameMutationRoot(checkout.RootPath, proof.selected.Path) {
		return store_sqlite.Checkout{}, false, "", ErrCheckoutMutationStale
	}
	if err := l.validateCheckoutObservation(ctx, proof); err != nil {
		return store_sqlite.Checkout{}, false, "", err
	}
	if checkout.State == store_sqlite.CheckoutStateReady && checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic {
		l.ActivateCheckout(checkout.CheckoutID, "first request observed checkout")
	}
	return checkout, true, entry.Action, nil
}

func (l *CheckoutLifecycle) observationPrimary(ctx context.Context, familyID string) (store_sqlite.DedicatedGraph, error) {
	graphs, err := l.catalog.ListDedicatedGraphs(ctx, familyID)
	if err != nil {
		return store_sqlite.DedicatedGraph{}, err
	}
	for _, graph := range graphs {
		if graph.IsPrimaryBase && graph.GraphID != "" {
			return graph, nil
		}
	}
	return store_sqlite.DedicatedGraph{}, fmt.Errorf("%w: known family has no primary graph", ErrCheckoutNotTracked)
}

// Verify both lexical containment and physical root identity. Case folding is
// an identity policy, not proof that two differently spelled directories on a
// case-sensitive volume are the same checkout.
func checkoutObservationContains(path, root string) bool {
	path, root = pathkey.CanonicalExistingRoot(path), pathkey.CanonicalExistingRoot(root)
	if !pathkey.HasPathPrefix(path, root) {
		return false
	}
	for !pathkey.EqualPaths(path, root) {
		parent := filepath.Dir(path)
		if pathkey.EqualPaths(parent, path) {
			return false
		}
		path = parent
	}
	selected, selectedErr := os.Stat(root)
	matched, matchedErr := os.Stat(path)
	return selectedErr == nil && matchedErr == nil && selected.IsDir() && os.SameFile(selected, matched)
}
