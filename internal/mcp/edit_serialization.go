package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/runtimeactivity"
	"github.com/zzet/gortex/internal/viewmetrics"
)

const (
	defaultMutationReindexWait = 3 * time.Second
	mutationReceiptRetention   = 10 * time.Minute
)

var mutationReceiptSequence = epochMutationSequence()
var mutationLockSequence atomic.Uint64

var (
	errMutationLockBusy          = errors.New("exclusive file lock busy: held past half its max hold")
	errMutationLockForcedRelease = errors.New("exclusive file lock forcibly released after exceeding maximum hold time")
)

// mutationPathLocks serializes read-modify-write tool calls per on-disk path.
// MCP requests can run concurrently, and atomic rename only makes each write
// indivisible; without this lock two handlers can still read the same snapshot
// and silently overwrite one another. Entries are reference-counted so a large
// daemon does not retain one lock for every file ever edited.
var mutationPathLocks = struct {
	sync.Mutex
	byPath map[string]*mutationPathLock
}{byPath: make(map[string]*mutationPathLock)}

type mutationPathLock struct {
	mu      sync.Mutex
	holder  *mutationLockLease
	changed chan struct{}
	refs    int
}

func (l *mutationPathLock) isHeld() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.holder != nil
}

func (l *mutationPathLock) holderSnapshotLocked() mutationLockHolderSnapshot {
	if l.holder == nil {
		return mutationLockHolderSnapshot{}
	}
	return l.holder.snapshotLocked()
}

type mutationLockMetaKey struct{}

type mutationLockMeta struct {
	operation   string
	mutationID  string
	mutationSeq uint64
	maxHold     time.Duration
	logger      *zap.Logger
	note        *mutationCommitNote
}

func mutationLockMetaFrom(ctx context.Context) mutationLockMeta {
	meta, _ := ctx.Value(mutationLockMetaKey{}).(mutationLockMeta)
	return meta
}

func (s *Server) withMutationLockMeta(ctx context.Context, operation, mutationID string) context.Context {
	existing := mutationLockMetaFrom(ctx)
	if (operation == "" || operation == existing.operation) && (mutationID == "" || mutationID == existing.mutationID) &&
		(existing.logger != nil || s == nil || s.logger == nil) &&
		(existing.note != nil || mutationCommitNoteFrom(ctx) == nil) && existing.maxHold > 0 {
		return ctx
	}
	if operation != "" {
		existing.operation = operation
	}
	if mutationID != "" {
		existing.mutationID = mutationID
		existing.mutationSeq = 0
	}
	if existing.logger == nil && s != nil && s.logger != nil {
		existing.logger = s.logger
	}
	if existing.note == nil {
		existing.note = mutationCommitNoteFrom(ctx)
	}
	if existing.maxHold <= 0 {
		if timeout := s.toolCallTimeout(); timeout > 0 {
			existing.maxHold = timeout
		} else if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining > 0 {
				existing.maxHold = remaining
			}
		}
	}
	return context.WithValue(ctx, mutationLockMetaKey{}, existing)
}

func (s *Server) withMutationLockMetaPreset(ctx context.Context, operation string, maxHold time.Duration, note *mutationCommitNote) context.Context {
	existing := mutationLockMetaFrom(ctx)
	if operation != "" {
		existing.operation = operation
	}
	if existing.logger == nil && s != nil {
		existing.logger = s.logger
	}
	if existing.note == nil {
		existing.note = note
	}
	if existing.maxHold <= 0 {
		existing.maxHold = maxHold
	}
	return context.WithValue(ctx, mutationLockMetaKey{}, existing)
}

func effectiveMutationLockMaxHold(ctx context.Context, meta mutationLockMeta, now time.Time) time.Duration {
	maxHold := meta.maxHold
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := deadline.Sub(now); remaining > 0 && (maxHold <= 0 || remaining < maxHold) {
			maxHold = remaining
		}
	}
	return maxHold
}

type mutationLockHolderSnapshot struct {
	Operation   string
	MutationID  string
	MutationSeq uint64
	AcquiredAt  time.Time
	MaxHold     time.Duration
}

func (h mutationLockHolderSnapshot) operationLabel() string {
	if h.Operation == "" {
		return "unknown"
	}
	return h.Operation
}

func (h mutationLockHolderSnapshot) mutationIDLabel() string {
	if h.MutationID != "" {
		return h.MutationID
	}
	if h.MutationSeq > 0 {
		return fmt.Sprintf("lock-%d", h.MutationSeq)
	}
	return "none"
}

func formatHoldDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d == 0 {
		return "0s"
	}
	if d < time.Millisecond {
		return d.Round(time.Microsecond).String()
	}
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(10 * time.Millisecond).String()
}

type mutationLockWaitError struct {
	err     error
	holder  mutationLockHolderSnapshot
	elapsed time.Duration
}

func (e *mutationLockWaitError) Error() string {
	return fmt.Sprintf("%s (held by operation=%s mutation_id=%s for %s)",
		e.err.Error(), e.holder.operationLabel(), e.holder.mutationIDLabel(), formatHoldDuration(e.elapsed))
}

func (e *mutationLockWaitError) Unwrap() error { return e.err }

type mutationLockBusyError struct {
	path              string
	holder            mutationLockHolderSnapshot
	elapsed           time.Duration
	diskWriteInFlight bool
}

func (e *mutationLockBusyError) Error() string {
	if e.diskWriteInFlight {
		return fmt.Sprintf("%s; disk write in flight (operation=%s mutation_id=%s held_for=%s max_hold=%s)",
			errMutationLockBusy.Error(), e.holder.operationLabel(), e.holder.mutationIDLabel(),
			formatHoldDuration(e.elapsed), formatHoldDuration(e.holder.MaxHold))
	}
	return fmt.Sprintf("%s (operation=%s mutation_id=%s held_for=%s max_hold=%s)",
		errMutationLockBusy.Error(), e.holder.operationLabel(), e.holder.mutationIDLabel(),
		formatHoldDuration(e.elapsed), formatHoldDuration(e.holder.MaxHold))
}

func (e *mutationLockBusyError) Unwrap() error { return errMutationLockBusy }

type mutationLockForcedReleaseError struct {
	path    string
	holder  mutationLockHolderSnapshot
	elapsed time.Duration
}

func (e *mutationLockForcedReleaseError) Error() string {
	return fmt.Sprintf("%s (operation=%s mutation_id=%s held_for=%s max_hold=%s)",
		errMutationLockForcedRelease.Error(), e.holder.operationLabel(), e.holder.mutationIDLabel(),
		formatHoldDuration(e.elapsed), formatHoldDuration(e.holder.MaxHold))
}

func (e *mutationLockForcedReleaseError) Unwrap() error { return errMutationLockForcedRelease }

type mutationLockLease struct {
	path        string
	entry       *mutationPathLock
	operation   string
	mutationID  string
	mutationSeq uint64
	acquiredAt  time.Time
	maxHold     time.Duration
	logger      *zap.Logger
	note        *mutationCommitNote
	admission   *mutationPathAdmission

	// Protected by entry.mu.
	committing      int
	forcedErr       error
	deferredForce   bool
	diskWriteWarned bool
	released        bool
	timer           *time.Timer

	dropRefOnce sync.Once
}

func (l *mutationLockLease) snapshotLocked() mutationLockHolderSnapshot {
	if l.mutationID == "" && l.mutationSeq == 0 {
		l.mutationSeq = mutationLockSequence.Add(1)
	}
	return mutationLockHolderSnapshot{
		Operation:   l.operation,
		MutationID:  l.mutationID,
		MutationSeq: l.mutationSeq,
		AcquiredAt:  l.acquiredAt,
		MaxHold:     l.maxHold,
	}
}

func (l *mutationLockLease) dropRef() {
	l.dropRefOnce.Do(func() {
		releaseMutationPathRef(l.path, l.entry)
	})
}

func (l *mutationLockLease) release() {
	l.entry.mu.Lock()
	timer := l.timer
	l.timer = nil
	evicted := false
	if l.entry.holder == l && !l.released {
		l.entry.holder = nil
		l.released = true
		if l.entry.changed != nil {
			close(l.entry.changed)
			l.entry.changed = nil
		}
		evicted = true
	}
	l.entry.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if evicted {
		l.dropRef()
	}
}

func (l *mutationLockLease) evictOrDefer(forcedErr error) {
	l.entry.mu.Lock()
	timer := l.timer
	l.timer = nil
	if l.entry.holder != l || l.released {
		l.entry.mu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		return
	}
	if l.forcedErr == nil {
		l.forcedErr = forcedErr
	}
	if l.committing > 0 {
		l.deferredForce = true
		if l.entry.changed != nil {
			close(l.entry.changed)
			l.entry.changed = nil
		}
		l.entry.mu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		return
	}
	l.entry.holder = nil
	l.released = true
	if l.entry.changed != nil {
		close(l.entry.changed)
		l.entry.changed = nil
	}
	l.entry.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	l.dropRef()
}

func (l *mutationLockLease) forceRelease() {
	var (
		forcedErr    error
		logger       *zap.Logger
		note         *mutationCommitNote
		admission    *mutationPathAdmission
		warnInFlight bool
		elapsed      time.Duration
	)
	l.entry.mu.Lock()
	if l.entry.holder != l || l.released {
		l.entry.mu.Unlock()
		return
	}
	elapsed = time.Since(l.acquiredAt)
	if elapsed < 0 {
		elapsed = 0
	}
	snap := l.snapshotLocked()
	if l.forcedErr == nil {
		l.forcedErr = &mutationLockForcedReleaseError{
			path:    l.path,
			holder:  snap,
			elapsed: elapsed,
		}
	}
	forcedErr = l.forcedErr
	logger = l.logger
	if l.committing > 0 {
		l.deferredForce = true
		if !l.diskWriteWarned {
			l.diskWriteWarned = true
			warnInFlight = true
		}
		// Keep the lock while the OS disk write is in flight, but wake any
		// queued waiters so they receive an immediate retryable busy refusal.
		if l.entry.changed != nil {
			close(l.entry.changed)
			l.entry.changed = nil
		}
		l.entry.mu.Unlock()
		if warnInFlight && logger != nil {
			logger.Warn("mcp: exclusive file lock held past max_hold while disk write is in flight; keeping lock until write finishes",
				zap.String("path", l.path),
				zap.String("operation", snap.operationLabel()),
				zap.String("mutation_id", snap.mutationIDLabel()),
				zap.Duration("held_for", elapsed),
				zap.Duration("max_hold", l.maxHold))
		}
		return
	}
	l.entry.holder = nil
	l.released = true
	l.timer = nil
	if l.entry.changed != nil {
		close(l.entry.changed)
		l.entry.changed = nil
	}
	note = l.note
	admission = l.admission
	l.entry.mu.Unlock()

	l.dropRef()
	if note != nil {
		note.recordForcedLockRelease(forcedErr)
	}
	if logger != nil {
		logger.Warn("mcp: exclusive file lock forcibly released after exceeding max_hold",
			zap.String("path", l.path),
			zap.String("operation", snap.operationLabel()),
			zap.String("mutation_id", snap.mutationIDLabel()),
			zap.Duration("held_for", elapsed),
			zap.Duration("max_hold", l.maxHold))
	}
	if admission != nil {
		admission.markForced(forcedErr, l)
	}
}

// mutationReindexOutcome is the complete freshness state produced after a disk
// mutation. A receipt identifies admitted publication work that can outlive the
// request, either on a watcher or on the selected checkout's coordinator.
type mutationReindexOutcome struct {
	Reindexed bool
	Pending   bool
	Receipt   string
	// Same existing receipt ID retained internally when full ACK omits it.
	publicationReceipt string
	Generation         uint64
	AppliedGeneration  uint64
	Err                error

	coalescedByOwnedPublication bool
	graphReason                 string

	// tiers is the immutable snapshot from the existing ticket owner. Never
	// expose a mutable receipt (and its mutex/history) through an outcome.
	tiers indexer.MutationTierState
	// DerivedFanout is the completeness fact for the bounded derived passes
	// the reindex ran. Additive and independent of Reindexed: the graph can
	// have read these bytes while the affected-by re-resolution over them was
	// cut, which leaves named dependants holding edges and persisted
	// reference facts derived against the pre-edit shape. Its zero value says
	// "not observed", never "complete".
	DerivedFanout indexer.DerivedFanoutCompleteness
	// A checkout generation is not reflected in the canonical syntax-health
	// reader. Do not attach another checkout's parse errors to this result.
	checkoutScoped      bool
	checkoutID          string
	checkoutIncarnation string
}

// All canonical publications share the numeric order used by receipt IDs.
// A watcher generation and a disk commit sequence are not comparable.
func newMutationReceipt(path, repo string) *mutationReceipt {
	seq := mutationReceiptSequence.Add(1)
	return &mutationReceipt{
		id: fmt.Sprintf("mutation-%d", seq), sequence: seq, repo: repo, path: path,
		done: make(chan struct{}),
	}
}

type mutationReceipt struct {
	id                         string
	sequence                   uint64
	repo                       string
	path                       string
	generation                 uint64
	done                       chan struct{}
	mu                         sync.RWMutex
	result                     indexer.MutationResult
	completed                  bool
	ticket                     *indexer.MutationTicket
	reconcileCommitSeq         uint64 // canonical fallback, never a watcher generation
	reconcileBlob              string
	reconcilePathKey           string
	graphReason                string
	checkoutScoped             bool
	checkoutID                 string
	checkoutIncarnation        string
	session                    string // MCP session whose edit admitted it; "" when none (contract reads wait only on their own)
	barrierRecoveredGeneration uint64
	batchPending               *mutationReceipt // immutable pending observation, non-nil only for batch reconciles
	reconciled                 bool             // a later repair closed this batch's freshness gap
	// viewPin is the requesting call's hold on the view the admitted work was
	// admitted against. Publication runs on a coordinator or watcher loop the
	// request does not wait for, so the request's own lease is long gone by
	// the time the ticket reports; this keeps the generations pinned for
	// exactly as long as the detached work is outstanding. Released once,
	// just before done closes.
	viewPin *requestViewPin
}

// pinView attaches the caller's handed-off view lease to this receipt, so the
// pin lives exactly as long as the admitted work does.
//
// Safe against a ticket that has already reported: the pin is released inline
// rather than stored where nothing would ever look at it again.
func (r *mutationReceipt) pinView(pin *requestViewPin) {
	if pin == nil {
		return
	}
	if r == nil {
		pin.release()
		return
	}
	r.mu.Lock()
	if r.completed {
		r.mu.Unlock()
		pin.release()
		return
	}
	r.viewPin = pin
	r.mu.Unlock()
}

// releaseViewPin drops the receipt's hold on the request's view. Idempotent.
func (r *mutationReceipt) releaseViewPin() {
	if r == nil {
		return
	}
	r.mu.Lock()
	pin := r.viewPin
	r.viewPin = nil
	r.mu.Unlock()
	pin.release()
}

type mutationScheduler interface {
	EnqueueToolMutation(context.Context, string) (*indexer.MutationTicket, error)
}

// mutationSetScheduler optionally admits a complete primary file frontier.
// Nil tickets mean unsupported scope with no admission, preserving point fallback.
type mutationSetScheduler interface {
	EnqueueFileMutations(context.Context, []string) (map[string]*indexer.MutationTicket, error)
}

type mutationPathAdmissionKey struct{}

// A context proves ownership only while the captured lock set is held. The
// release bit is shared with every derived context, so saved contexts cannot
// authorize a later write after their owner returned the token.
type mutationPathAdmission struct {
	singleKey   string
	singleLease *mutationLockLease
	keys        map[string]struct{}
	parent      *mutationPathAdmission
	released    atomic.Bool
	mu          sync.Mutex
	leases      []*mutationLockLease
	cancel      context.CancelCauseFunc
	forcedErr   atomic.Pointer[error]
}

func (a *mutationPathAdmission) addLease(lease *mutationLockLease) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	a.leases = append(a.leases, lease)
	forced := a.forcedErr.Load()
	a.mu.Unlock()
	if forced != nil {
		lease.release()
		return *forced
	}
	return nil
}

func (a *mutationPathAdmission) markForced(forcedErr error, trigger *mutationLockLease) {
	if a == nil {
		return
	}
	a.released.Store(true)
	errCopy := forcedErr
	first := a.forcedErr.CompareAndSwap(nil, &errCopy)
	if first && a.cancel != nil {
		a.cancel(forcedErr)
	}
	if a.singleKey != "" {
		if a.singleLease != nil && a.singleLease != trigger {
			a.singleLease.evictOrDefer(forcedErr)
		}
		return
	}
	a.mu.Lock()
	siblings := append([]*mutationLockLease(nil), a.leases...)
	a.mu.Unlock()
	for _, sibling := range siblings {
		if sibling != trigger {
			sibling.evictOrDefer(forcedErr)
		}
	}
}

func mutationLockForcedErr(ctx context.Context) error {
	admission, _ := ctx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
	for ; admission != nil; admission = admission.parent {
		if errPtr := admission.forcedErr.Load(); errPtr != nil {
			return *errPtr
		}
	}
	var forced *mutationLockForcedReleaseError
	if cause := context.Cause(ctx); errors.As(cause, &forced) {
		return cause
	}
	return nil
}

func mutationPathAdmitted(ctx context.Context, key string) bool {
	admission, _ := ctx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
	for ; admission != nil; admission = admission.parent {
		if !admission.released.Load() {
			if admission.singleKey != "" && admission.singleKey == key {
				return true
			}
			if _, ok := admission.keys[key]; ok {
				return true
			}
		}
	}
	return false
}

func leaveSingleMutationDiskCommit(lease *mutationLockLease) {
	lease.entry.mu.Lock()
	lease.committing--
	var timer *time.Timer
	evicted := false
	if lease.committing == 0 && lease.deferredForce && lease.entry.holder == lease && !lease.released {
		lease.entry.holder = nil
		lease.released = true
		timer = lease.timer
		lease.timer = nil
		if lease.entry.changed != nil {
			close(lease.entry.changed)
			lease.entry.changed = nil
		}
		evicted = true
	}
	lease.entry.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if evicted {
		lease.dropRef()
		if lease.note != nil && lease.forcedErr != nil {
			lease.note.recordForcedLockRelease(lease.forcedErr)
		}
		if lease.admission != nil && lease.forcedErr != nil {
			lease.admission.markForced(lease.forcedErr, lease)
		}
	}
}

// enterMutationDiskCommit marks every lease in ctx's admission chain as
// non-preemptible while OS disk writes or rollbacks are in flight. Entry locks
// are taken in the same sorted lexical path order as acquireMutationPaths so
// multi-file commits are atomic against forced release and cannot deadlock.
// If any lease was already forcibly released, no leases remain marked and the
// forced release error is returned so the caller aborts before touching disk.
func enterMutationDiskCommit(ctx context.Context) (func(), error) {
	admission, _ := ctx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
	if admission == nil {
		return func() {}, nil
	}
	if admission.parent == nil {
		if errPtr := admission.forcedErr.Load(); errPtr != nil {
			return nil, *errPtr
		}
		single := admission.singleLease
		if single == nil {
			admission.mu.Lock()
			n := len(admission.leases)
			if n == 1 {
				single = admission.leases[0]
			}
			admission.mu.Unlock()
			if n == 0 {
				return func() {}, nil
			}
		}
		if single != nil {
			single.entry.mu.Lock()
			if single.entry.holder != single || single.released {
				evictErr := single.forcedErr
				single.entry.mu.Unlock()
				if evictErr == nil {
					evictErr = mutationLockForcedErr(ctx)
				}
				if evictErr == nil {
					evictErr = errMutationLockForcedRelease
				}
				return nil, evictErr
			}
			single.committing++
			single.entry.mu.Unlock()
			var left atomic.Bool
			return func() {
				if left.CompareAndSwap(false, true) {
					leaveSingleMutationDiskCommit(single)
				}
			}, nil
		}
	}
	seen := make(map[*mutationPathLock]struct{})
	var leases []*mutationLockLease
	for a := admission; a != nil; a = a.parent {
		if errPtr := a.forcedErr.Load(); errPtr != nil {
			return nil, *errPtr
		}
		if lease := a.singleLease; lease != nil {
			if _, dup := seen[lease.entry]; !dup {
				seen[lease.entry] = struct{}{}
				leases = append(leases, lease)
			}
		}
		a.mu.Lock()
		for _, lease := range a.leases {
			if _, dup := seen[lease.entry]; dup {
				continue
			}
			seen[lease.entry] = struct{}{}
			leases = append(leases, lease)
		}
		a.mu.Unlock()
	}
	if len(leases) == 0 {
		return func() {}, nil
	}
	sort.Slice(leases, func(i, j int) bool { return leases[i].path < leases[j].path })

	for i, lease := range leases {
		lease.entry.mu.Lock()
		if lease.entry.holder != lease || lease.released {
			evictErr := lease.forcedErr
			for j := i; j >= 0; j-- {
				leases[j].entry.mu.Unlock()
			}
			if evictErr == nil {
				evictErr = mutationLockForcedErr(ctx)
			}
			if evictErr == nil {
				evictErr = errMutationLockForcedRelease
			}
			return nil, evictErr
		}
	}
	for _, lease := range leases {
		lease.committing++
	}
	for i := len(leases) - 1; i >= 0; i-- {
		leases[i].entry.mu.Unlock()
	}

	var left atomic.Bool
	return func() {
		if !left.CompareAndSwap(false, true) {
			return
		}
		var evicted []*mutationLockLease
		for _, lease := range leases {
			lease.entry.mu.Lock()
			lease.committing--
			var timer *time.Timer
			if lease.committing == 0 && lease.deferredForce && lease.entry.holder == lease && !lease.released {
				lease.entry.holder = nil
				lease.released = true
				timer = lease.timer
				lease.timer = nil
				if lease.entry.changed != nil {
					close(lease.entry.changed)
					lease.entry.changed = nil
				}
				evicted = append(evicted, lease)
			}
			lease.entry.mu.Unlock()
			if timer != nil {
				timer.Stop()
			}
		}
		for _, lease := range evicted {
			lease.dropRef()
			if lease.note != nil && lease.forcedErr != nil {
				lease.note.recordForcedLockRelease(lease.forcedErr)
			}
			if lease.admission != nil && lease.forcedErr != nil {
				lease.admission.markForced(lease.forcedErr, lease)
			}
		}
	}, nil
}

// acquireMutationPath waits for exclusive mutation access and returns the
// context proving ownership of that captured path identity until release.
func acquireMutationPath(ctx context.Context, path string) (context.Context, func(), error) {
	return acquireMutationPaths(ctx, []string{path})
}

// acquireMutationPathRead serializes a read-only lookup behind any active
// writer for path without creating a mutation admission, lease timer, or child
// cancel context.
func acquireMutationPathRead(ctx context.Context, path string) (func(), error) {
	if err := guardGitMetadataMutation(ctx, path); err != nil {
		return nil, err
	}
	if err := guardCheckoutMutationPath(ctx, path); err != nil {
		return nil, err
	}
	key := pathkey.MutationKey(path)
	if mutationPathAdmitted(ctx, key) {
		return func() {}, nil
	}
	return acquireMutationPathKeyWithMeta(ctx, key, mutationLockMetaFrom(ctx))
}

// acquireMutationPathKey acquires an already-admitted, captured path identity.
// Keeping that key through acquisition also keeps release independent of any
// later symlink change.
func acquireMutationPathKey(ctx context.Context, path string) (func(), error) {
	return acquireMutationPathKeyWithMeta(ctx, path, mutationLockMetaFrom(ctx))
}

func acquireMutationPathKeyWithMeta(ctx context.Context, path string, meta mutationLockMeta) (func(), error) {
	lease, err := acquireMutationLease(ctx, path, meta, nil)
	if err != nil {
		return nil, err
	}
	return lease.release, nil
}

func acquireMutationLease(ctx context.Context, path string, meta mutationLockMeta, admission *mutationPathAdmission) (*mutationLockLease, error) {
	mutationPathLocks.Lock()
	entry := mutationPathLocks.byPath[path]
	if entry == nil {
		entry = &mutationPathLock{}
		mutationPathLocks.byPath[path] = entry
	}
	entry.refs++
	mutationPathLocks.Unlock()

	seq := meta.mutationSeq
	note := meta.note
	if note == nil {
		note = mutationCommitNoteFrom(ctx)
	}

	for {
		entry.mu.Lock()
		if entry.holder == nil {
			if err := ctx.Err(); err != nil {
				entry.mu.Unlock()
				releaseMutationPathRef(path, entry)
				return nil, err
			}
			now := time.Now()
			maxHold := effectiveMutationLockMaxHold(ctx, meta, now)
			lease := &mutationLockLease{
				path:        path,
				entry:       entry,
				operation:   meta.operation,
				mutationID:  meta.mutationID,
				mutationSeq: seq,
				acquiredAt:  now,
				maxHold:     maxHold,
				logger:      meta.logger,
				note:        note,
				admission:   admission,
			}
			entry.holder = lease
			if admission != nil && admission.singleKey != "" {
				admission.singleLease = lease
			}
			if admission != nil && maxHold > 0 {
				lease.timer = time.AfterFunc(maxHold, lease.forceRelease)
			}
			entry.mu.Unlock()
			return lease, nil
		}

		now := time.Now()
		elapsed := now.Sub(entry.holder.acquiredAt)
		if elapsed < 0 {
			elapsed = 0
		}
		if err := ctx.Err(); err != nil {
			snap := entry.holderSnapshotLocked()
			entry.mu.Unlock()
			releaseMutationPathRef(path, entry)
			return nil, &mutationLockWaitError{err: err, holder: snap, elapsed: elapsed}
		}
		diskWriteInFlight := entry.holder.committing > 0
		if entry.holder.deferredForce || (entry.holder.maxHold > 0 && elapsed >= entry.holder.maxHold/2) {
			snap := entry.holderSnapshotLocked()
			entry.mu.Unlock()
			releaseMutationPathRef(path, entry)
			return nil, &mutationLockBusyError{
				path:              path,
				holder:            snap,
				elapsed:           elapsed,
				diskWriteInFlight: diskWriteInFlight,
			}
		}
		if entry.changed == nil {
			entry.changed = make(chan struct{})
		}
		changed := entry.changed
		entry.mu.Unlock()

		select {
		case <-changed:
		case <-ctx.Done():
			waitErr := ctx.Err()
			entry.mu.Lock()
			var snap mutationLockHolderSnapshot
			var heldFor time.Duration
			hasHolder := entry.holder != nil
			if hasHolder {
				snap = entry.holderSnapshotLocked()
				heldFor = time.Since(entry.holder.acquiredAt)
				if heldFor < 0 {
					heldFor = 0
				}
			}
			entry.mu.Unlock()
			releaseMutationPathRef(path, entry)
			if hasHolder {
				return nil, &mutationLockWaitError{err: waitErr, holder: snap, elapsed: heldFor}
			}
			return nil, waitErr
		}
	}
}

// acquireMutationPaths locks a mutation set in lexical path order. A stable
// order prevents deadlock between overlapping batches; cancellation while
// waiting releases every previously acquired path in reverse order.
func acquireMutationPaths(ctx context.Context, paths []string) (context.Context, func(), error) {
	if len(paths) == 1 {
		if err := guardGitMetadataMutation(ctx, paths[0]); err != nil {
			return ctx, nil, err
		}
		if err := guardCheckoutMutationPath(ctx, paths[0]); err != nil {
			return ctx, nil, err
		}
		key := pathkey.MutationKey(paths[0])
		if mutationPathAdmitted(ctx, key) {
			return ctx, func() {}, nil
		}
		meta := mutationLockMetaFrom(ctx)
		parent, _ := ctx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
		heldCtx := ctx
		var cancel context.CancelCauseFunc
		if _, hasDeadline := ctx.Deadline(); meta.maxHold > 0 || hasDeadline {
			heldCtx, cancel = context.WithCancelCause(ctx)
		}
		admission := &mutationPathAdmission{singleKey: key, parent: parent, cancel: cancel}
		heldCtx = context.WithValue(heldCtx, mutationPathAdmissionKey{}, admission)
		lease, err := acquireMutationLease(heldCtx, key, meta, admission)
		if err != nil {
			admission.released.Store(true)
			if cancel != nil {
				cancel(nil)
			}
			if forced := mutationLockForcedErr(heldCtx); forced != nil {
				return ctx, nil, forced
			}
			return ctx, nil, err
		}
		return heldCtx, func() {
			if admission.released.CompareAndSwap(false, true) {
				lease.release()
			}
		}, nil
	}
	unique := make(map[string]struct{}, len(paths))
	ordered := make([]string, 0, len(paths))
	for _, path := range paths {
		// Admission applies to every spelling, even when two names resolve
		// to the same lock. A denied alias must never disappear in dedupe.
		// Every source mutation is admitted here (commitFileMutation refuses
		// an unadmitted path), which makes this the choke point for the Git
		// metadata refusal as well.
		if err := guardGitMetadataMutation(ctx, path); err != nil {
			return ctx, nil, err
		}
		if err := guardCheckoutMutationPath(ctx, path); err != nil {
			return ctx, nil, err
		}
		key := pathkey.MutationKey(path)
		if _, exists := unique[key]; exists || mutationPathAdmitted(ctx, key) {
			continue
		}
		unique[key] = struct{}{}
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	if len(ordered) == 0 {
		return ctx, func() {}, nil
	}
	meta := mutationLockMetaFrom(ctx)
	if meta.mutationID == "" && meta.mutationSeq == 0 && len(ordered) > 1 {
		meta.mutationSeq = mutationLockSequence.Add(1)
	}
	parent, _ := ctx.Value(mutationPathAdmissionKey{}).(*mutationPathAdmission)
	heldCtx, cancel := context.WithCancelCause(ctx)
	admission := &mutationPathAdmission{
		keys:   unique,
		parent: parent,
		cancel: cancel,
	}
	heldCtx = context.WithValue(heldCtx, mutationPathAdmissionKey{}, admission)

	leases := make([]*mutationLockLease, 0, len(ordered))
	rollbackAcquired := func() {
		admission.released.Store(true)
		for i := len(leases) - 1; i >= 0; i-- {
			leases[i].release()
		}
		cancel(nil)
	}
	for _, key := range ordered {
		lease, err := acquireMutationLease(heldCtx, key, meta, admission)
		if err != nil {
			forced := mutationLockForcedErr(heldCtx)
			rollbackAcquired()
			if forced != nil {
				return ctx, nil, forced
			}
			return ctx, nil, err
		}
		leases = append(leases, lease)
		if err := admission.addLease(lease); err != nil {
			rollbackAcquired()
			return ctx, nil, err
		}
	}
	var once sync.Once
	return heldCtx, func() {
		once.Do(func() {
			admission.released.Store(true)
			for i := len(leases) - 1; i >= 0; i-- {
				leases[i].release()
			}
			admission.mu.Lock()
			admission.leases = nil
			admission.mu.Unlock()
		})
	}, nil
}

func releaseMutationPathRef(path string, entry *mutationPathLock) {
	mutationPathLocks.Lock()
	defer mutationPathLocks.Unlock()
	entry.refs--
	if entry.refs == 0 && mutationPathLocks.byPath[path] == entry {
		delete(mutationPathLocks.byPath, path)
	}
}

func (s *Server) trackMutationTicket(ticket *indexer.MutationTicket) *mutationReceipt {
	return s.trackSessionMutationTicket(ticket, "")
}

// trackSessionMutationTicket is trackMutationTicket for an MCP call's edit:
// the receipt remembers the calling session.
func (s *Server) trackSessionMutationTicket(ticket *indexer.MutationTicket, session string) *mutationReceipt {
	repo := ""
	if s.multiIndexer != nil {
		repo = s.multiIndexer.RepoForFile(ticket.Path)
	}
	return s.trackScopedMutationTicket(ticket, repo, "", "", session, true, nil, s.canonicalProjectionRetirement(ticket.Path))
}

func (s *Server) trackCheckoutRefreshTicket(ticket *indexer.CheckoutRefreshTicket) *mutationReceipt {
	return s.trackSessionCheckoutRefreshTicket(ticket, "")
}

// trackSessionCheckoutRefreshTicket is trackCheckoutRefreshTicket for an MCP
// call's edit in a checkout: the receipt remembers the calling session.
func (s *Server) trackSessionCheckoutRefreshTicket(ticket *indexer.CheckoutRefreshTicket, session string) *mutationReceipt {
	return s.trackScopedMutationTicket(ticket.Ticket, ticket.RepoPrefix, ticket.CheckoutID, ticket.Incarnation, session, true, nil)
}

// trackCheckoutRecoveryTicket lets verified whole-checkout recovery retire
// historical freshness gaps without rewriting their original result/error.
// eligible must be captured before RequestCheckoutRefresh starts sampling.
func (s *Server) trackCheckoutRecoveryTicket(ticket *indexer.CheckoutRefreshTicket, eligible map[string]struct{}) *mutationReceipt {
	var captured map[string]struct{}
	if ticket.ContentHash == "" && filepath.Clean(ticket.Ticket.Path) == filepath.Clean(ticket.Root) {
		captured = make(map[string]struct{}, len(eligible))
		for id := range eligible {
			captured[id] = struct{}{}
		}
	}
	return s.trackScopedMutationTicket(ticket.Ticket, ticket.RepoPrefix, ticket.CheckoutID, ticket.Incarnation, "", false, captured)
}

// trackScopedMutationTicket records a receipt for ticket. edit marks an MCP
// edit's receipt: from here to its terminal consumer it counts as
// interactive pressure, so background producers back off while the edit's
// publication is still pending, even after the edit call itself returned.
// Whole-checkout recovery is background and passes false.
func (s *Server) trackScopedMutationTicket(ticket *indexer.MutationTicket, repo, checkoutID, incarnation, session string, edit bool, recoveryCandidates map[string]struct{}, retirements ...*sourceProjectionRetirement) *mutationReceipt {
	receipt := newMutationReceipt(ticket.Path, repo)
	receipt.session = session
	receipt.ticket = ticket
	receipt.generation = ticket.Generation
	receipt.checkoutScoped = checkoutID != ""
	receipt.checkoutID, receipt.checkoutIncarnation = checkoutID, incarnation
	// Canonical admission already bound this record before waking the watcher.
	// Keep only this existing consumer's local hold until Done reports; do not
	// add completed timing history to the TTL receipt map.
	publication := ticket.PublicationRecord
	if checkoutID != "" {
		publication = nil // checkout publication retains its existing lifecycle
	}
	if publication != nil {
		indexer.DefaultPublicationPhases().Rekey(publication.Key(), receipt.id)
	}
	if edit {
		runtimeactivity.BeginEditReceipt()
	}
	s.mutationReceipts.Store(receipt.id, receipt)
	go func() {
		result, ok := <-ticket.Done
		if !ok {
			result = indexer.MutationResult{
				RequestedGeneration: ticket.Generation,
				Err:                 fmt.Errorf("mutation ticket generation %d closed without a result", ticket.Generation),
			}
		}
		receipt.mu.Lock()
		receipt.result = result
		receipt.completed = true
		receipt.mu.Unlock()
		completeCanonicalPublication(publication, result)
		if result.Err == nil && result.Reindexed && !receipt.checkoutScoped {
			s.resolveSupersededFailedReceipts(receipt, result)
		}
		if result.Err == nil && result.Reindexed && result.AppliedGeneration > 0 && receipt.checkoutScoped {
			s.resolveCheckoutRecoveryReceipts(receipt, recoveryCandidates, result.AppliedGeneration)
		}
		// Publication truth outlives recovery-receipt TTL and ledger eviction.
		s.pendingSourcePaths(receipt.checkoutID, receipt.checkoutIncarnation)
		// The admitted work has reported, so the payload it was admitted
		// against no longer has to be held for it. Released before done
		// closes, so a caller that waited on the receipt observes a drained
		// lease rather than racing this goroutine for it.
		receipt.releaseViewPin()
		retention := mutationReceiptRetention
		if receipt.checkoutScoped {
			// A commit receipt can be queried long after publication finished.
			// Its freshness ticket must outlive that ledger's polling window.
			retention = mutationCommitRetention
		}
		s.scheduleMutationReceiptExpiry(receipt, retention)
		if edit {
			runtimeactivity.EndEditReceipt()
		}
		close(receipt.done)
		// Read-only content verification is outside ACK completion and the
		// repository lane. Canonical backend ownership needs no departed view pin.
		// A successful notification merely triggers verification, never proves it.
		if result.Err == nil && len(retirements) == 1 {
			retirements[0].run()
		}
	}()
	return receipt
}

// Only failures already terminal before recovery admission are eligible. An
// in-flight edit which fails later, or a newer edit, must retain its own gate.
func (s *Server) failedCheckoutRefreshReceiptsBefore(checkoutID, incarnation string) map[string]struct{} {
	eligible := make(map[string]struct{})
	s.mutationReceipts.Range(func(_, value any) bool {
		receipt, ok := value.(*mutationReceipt)
		if !ok || !receipt.checkoutScoped || receipt.checkoutID != checkoutID || receipt.checkoutIncarnation != incarnation {
			return true
		}
		receipt.mu.RLock()
		failed := receipt.completed && (receipt.result.Err != nil || !receipt.result.Reindexed) && receipt.barrierRecoveredGeneration == 0
		receipt.mu.RUnlock()
		if failed {
			eligible[receipt.id] = struct{}{}
		}
		return true
	})
	s.captureFailedSourceVersions(eligible, checkoutID, incarnation, "", false)
	return eligible
}

func (s *Server) resolveCheckoutRecoveryReceipts(recovery *mutationReceipt, eligible map[string]struct{}, generation uint64) {
	for id := range eligible {
		value, ok := s.mutationReceipts.Load(id)
		if !ok {
			continue
		}
		receipt, ok := value.(*mutationReceipt)
		if !ok || !receipt.checkoutScoped || receipt.checkoutID != recovery.checkoutID || receipt.checkoutIncarnation != recovery.checkoutIncarnation || receipt.generation >= recovery.generation {
			continue
		}
		receipt.mu.Lock()
		if receipt.completed && (receipt.result.Err != nil || !receipt.result.Reindexed) {
			receipt.barrierRecoveredGeneration = generation
		}
		receipt.mu.Unlock()
	}
	s.resolveCapturedSourceVersions(eligible, recovery.checkoutID, recovery.checkoutIncarnation, "")
}

// resolveSupersededFailedReceipts resolves terminally failed receipts for a
// path once a later generation of the same path has been applied
// successfully. The graph then reflects newer bytes than the failed
// generation ever wrote, so the stale failure no longer describes a real
// freshness gap — keeping it would only fail freshness barriers that waiting
// cannot heal, because a terminal error never completes differently.
//
// The failed receipt is resolved in place rather than deleted: the
// mutation-commit ledger refreshes its graph half from that evidence. Losing
// the receipt would instead settle an unobserved outcome as receipt_lost.
// Stamping the superseding apply mirrors how
// completeMutationWaiters resolves earlier waiters with the later apply's
// result. Pending receipts and failures at or above the succeeded
// generation are left untouched. The succeeded result is passed by value so
// the sweep holds no lock besides the receipt it is stamping.
func (s *Server) resolveSupersededFailedReceipts(succeeded *mutationReceipt, applied indexer.MutationResult) {
	cleanPath := filepath.Clean(succeeded.path)
	succeededGeneration := succeeded.generation
	eligible := make(map[string]struct{})
	s.mutationReceipts.Range(func(_, value any) bool {
		other, ok := value.(*mutationReceipt)
		if !ok || other.checkoutScoped || other.reconcileCommitSeq != 0 {
			return true
		}
		// Use the existing watcher sweep, not a second walk of retained receipts.
		if other.batchPending != nil {
			if other.path == cleanPath {
				s.repairBatchReceipt(other, succeeded.sequence)
			}
			return true
		}
		if other.generation >= succeededGeneration || filepath.Clean(other.path) != cleanPath {
			return true
		}
		other.mu.RLock()
		if other.completed && (other.result.Err != nil || !other.result.Reindexed) {
			eligible[other.id] = struct{}{}
		}
		other.mu.RUnlock()
		return true
	})
	// Supersession proves only the older failed tickets above, unlike an
	// explicit scoped reparse which captures all existing failed versions.
	s.captureFailedSourceVersions(eligible, "", "", cleanPath, true)
	for id := range eligible {
		value, ok := s.mutationReceipts.Load(id)
		if !ok {
			continue
		}
		other, ok := value.(*mutationReceipt)
		if !ok || other.checkoutScoped || other.reconcileCommitSeq != 0 || other.batchPending != nil || other.generation >= succeededGeneration || filepath.Clean(other.path) != cleanPath {
			continue
		}
		other.mu.Lock()
		if other.completed && (other.result.Err != nil || !other.result.Reindexed) {
			other.result = indexer.MutationResult{
				RequestedGeneration: other.generation,
				AppliedGeneration:   applied.AppliedGeneration,
				Reindexed:           true,
			}
		}
		other.mu.Unlock()
	}
	s.resolveCapturedSourceVersions(eligible, "", "", cleanPath)
}

// resolveReindexedPathReceipts resolves terminally failed freshness receipts
// for a path that an explicit reindex has just re-parsed. A failed ingest
// fail-closes change.detect for the whole repository until retention lapses,
// and reindex_repository was the obvious recovery that did not work: it
// re-reads the file into the graph but never touched this map, so the barrier
// kept reporting a gap the graph no longer had.
//
// The evidence a failed receipt is waiting for is exactly "the graph has read
// the current bytes of this path", which a successful scoped re-parse
// provides. Pending receipts are left alone: they describe work still in
// flight, not a dead generation, and clearing one would hide a real gap.
// failedReceiptsBefore snapshots the failed freshness receipts a reindex pass
// is entitled to resolve. It MUST be called before the pass starts: a receipt
// that fails its own ingest while the pass is running was never read by it, so
// resolving it would certify bytes the graph never saw. Receipt IDs are the
// bound rather than a timestamp because receipts carry no completion time.
//
// A nil result resolves nothing, which is the correct reading of "no snapshot
// was taken".
func (s *Server) failedReceiptsBefore(paths []string, root string) map[string]struct{} {
	candidate, ok := reindexCandidatePath(paths, root)
	if !ok {
		return nil
	}
	eligible := make(map[string]struct{})
	s.mutationReceipts.Range(func(_, value any) bool {
		receipt, ok := value.(*mutationReceipt)
		if !ok || receipt.checkoutScoped || receipt.reconcileCommitSeq != 0 || filepath.Clean(receipt.path) != candidate {
			return true
		}
		receipt.mu.RLock()
		failed := receipt.completed && (receipt.result.Err != nil || !receipt.result.Reindexed)
		receipt.mu.RUnlock()
		if failed {
			eligible[receipt.id] = struct{}{}
		}
		return true
	})
	s.captureFailedSourceVersions(eligible, "", "", candidate, false)
	return eligible
}

func (s *Server) captureWatcherTierRepair(paths []string, root string) func() {
	path, ok := reindexCandidatePath(paths, root)
	if !ok {
		return nil
	}
	watcher, ok := s.currentWatcher().(interface{ CaptureTierRepair(string) func() })
	if !ok {
		return nil
	}
	return watcher.CaptureTierRepair(path)
}

func (s *Server) resolveReindexedPathReceipts(reindexedPath string, eligible map[string]struct{}) {
	cleanPath := filepath.Clean(reindexedPath)
	s.mutationReceipts.Range(func(_, value any) bool {
		receipt, ok := value.(*mutationReceipt)
		if !ok || receipt.checkoutScoped || receipt.reconcileCommitSeq != 0 || filepath.Clean(receipt.path) != cleanPath {
			return true
		}
		if _, wasFailingBeforeThePass := eligible[receipt.id]; !wasFailingBeforeThePass {
			return true
		}
		receipt.mu.Lock()
		if receipt.completed && (receipt.result.Err != nil || !receipt.result.Reindexed) {
			if receipt.batchPending != nil {
				s.retireBatchCandidateLocked(receipt)
				receipt.mu.Unlock()
				return true
			}
			// The repaired result deliberately carries no DerivedFanout: the
			// pass that repaired this path was a different mutation, and its
			// bounded-derived verdict is not this receipt's to publish. The
			// consumer then renders no fan-out key, which is an absent verdict
			// rather than a wrong one.
			receipt.result = indexer.MutationResult{
				RequestedGeneration: receipt.generation,
				AppliedGeneration:   receipt.generation,
				Reindexed:           true,
			}
		}
		receipt.mu.Unlock()
		return true
	})
	s.resolveCapturedSourceVersions(eligible, "", "", cleanPath)
	s.pendingSourcePaths("", "")
}

func (r *mutationReceipt) outcome(pending bool) mutationReindexOutcome {
	r.mu.RLock()
	defer r.mu.RUnlock()
	outcome := mutationReindexOutcome{
		Pending:             pending,
		Receipt:             r.id,
		publicationReceipt:  r.id,
		Generation:          r.generation,
		checkoutScoped:      r.checkoutScoped,
		checkoutID:          r.checkoutID,
		checkoutIncarnation: r.checkoutIncarnation,
	}
	if r.ticket != nil {
		outcome.tiers = r.ticket.TierState()
	}
	if r.completed {
		outcome.Reindexed = r.result.Reindexed
		outcome.AppliedGeneration = r.result.AppliedGeneration
		outcome.Err = r.result.Err
		outcome.graphReason = r.graphReason
		// A mutation that failed, or that never applied, carries no
		// bounded-derived verdict to publish. The watcher already refuses to
		// stamp one on those arms; refusing it again here is what keeps a
		// future producer — or a receipt repaired by another path — from
		// certifying derived work over bytes the graph never accepted.
		if r.result.Err == nil && r.result.Reindexed {
			outcome.DerivedFanout = r.result.DerivedFanout
			outcome.coalescedByOwnedPublication = r.result.CoalescedByOwnedPublication &&
				!r.checkoutScoped && r.result.RequestedGeneration == r.generation &&
				r.result.AppliedGeneration > r.generation
		}
		outcome.Pending = false
	}
	return outcome
}

type noDispatchSlotReleaseKey struct{}

// withoutDispatchSlotRelease marks a wait that heavy work follows, such as a
// multi-file rename's next write, so the wait keeps its dispatch slot.
func withoutDispatchSlotRelease(ctx context.Context) context.Context {
	return context.WithValue(ctx, noDispatchSlotReleaseKey{}, true)
}

func noDispatchSlotRelease(ctx context.Context) bool {
	marked, _ := ctx.Value(noDispatchSlotReleaseKey{}).(bool)
	return marked
}

// releaseDispatchSlotForWait returns mutation capacity and admits a passive
// post-commit wait to the slow lane. False leaves the committed receipt pending;
// it must never become a retryable busy result. Embedded calls are unchanged.
func (s *Server) releaseDispatchSlotForWait(ctx context.Context, published <-chan struct{}) bool {
	if noDispatchSlotRelease(ctx) {
		return true
	}
	if s.releaseDispatchSlot != nil {
		return s.releaseDispatchSlot(ctx, published)
	}
	return daemon.MoveMCPDispatchToSlowLane(ctx, published) == nil
}

func (s *Server) mutationWaitDuration() time.Duration {
	if s.mutationReindexWait > 0 {
		return s.mutationReindexWait
	}
	return defaultMutationReindexWait
}

// sourceMutationAdmission separates committing/admitting under the path lock
// from passive graph waiting after the lock has been returned.
type sourceMutationAdmission struct {
	policy     sourceAckPolicy
	receipt    *mutationReceipt
	immediate  mutationReindexOutcome
	inlinePath string
	inlineSeq  uint64
	checkout   *checkoutMutationState
	move       *moveObservation
}

// admitSourceMutations captures publication ownership before another writer
// can commit this path. It never waits for a queued watcher publication.
func (s *Server) admitSourceMutations(ctx context.Context, absPath string) sourceMutationAdmission {
	return s.admitSourceMutationsWithReconcile(ctx, absPath, committedSourceReconcile{})
}

func (s *Server) admitSourceMutationsWithReconcile(ctx context.Context, absPath string, fallback committedSourceReconcile) (admission sourceMutationAdmission) {
	defer func() { admission.policy = s.sourceAckPolicy(ctx) }()
	if state := checkoutMutationFromContext(ctx); state != nil {
		if _, queued := state.mutation.(checkoutMutationScheduler); queued {
			return sourceMutationAdmission{immediate: s.refreshCheckoutMutation(ctx, absPath, state)}
		}
		return sourceMutationAdmission{inlinePath: absPath, checkout: state}
	}
	if scheduler, ok := s.currentWatcher().(mutationScheduler); ok {
		pin := handoffRequestView(ctx, viewmetrics.HandoffFileMutation)
		publication := s.committedPublicationRecord(ctx, absPath)
		admissionLap := s.beginAcknowledgementLap(ctx, editAckTicketAdmission)
		ticket, err := scheduler.EnqueueToolMutation(indexer.WithPublicationRecord(context.WithoutCancel(ctx), publication), absPath)
		admissionLap.finish()
		if err != nil {
			failMutationPhases(publication)
			pin.release()
			return sourceMutationAdmission{immediate: mutationReindexOutcome{Err: err}}
		}
		if ticket != nil {
			receipt := s.trackSessionMutationTicket(ticket, SessionIDFromContext(ctx))
			s.bindReadRepairAdmission(absPath, ticket.PublicationRecord, receipt)
			receipt.pinView(pin)
			return sourceMutationAdmission{receipt: receipt}
		}
		failMutationPhases(publication)
		pin.release()
	}
	if s.untrackedSourcePath(ctx, absPath, fallback) {
		// No tracked repository indexes this path: never reindex the parent
		// for it, and never hold the edit on that work.
		return s.admitUntrackedSourcePath(ctx, absPath)
	}
	if fallback.repo != "" {
		receipt, err := s.admitCommittedSourceReconcile(ctx, absPath, fallback)
		return sourceMutationAdmission{receipt: receipt, immediate: mutationReindexOutcome{Err: err}}
	}
	return sourceMutationAdmission{inlinePath: absPath, inlineSeq: mutationReceiptSequence.Add(1)}
}

// awaitSourceMutations performs only the admitted publication wait for a live
// watcher. Embedded adapters retain their synchronous refresh after unlocking.
func (s *Server) awaitSourceMutations(ctx context.Context, admission sourceMutationAdmission) mutationReindexOutcome {
	checkoutID, _ := mutationCheckoutScope(ctx)
	finishWait := indexer.BeginPublicationWait(ctx, checkoutID, "graph_refresh")
	defer finishWait()
	if admission.receipt == nil {
		if admission.checkout != nil {
			return s.refreshCheckoutMutation(ctx, admission.inlinePath, admission.checkout)
		}
		if admission.inlinePath == "" {
			outcome := admission.immediate
			if outcome.checkoutScoped {
				// A queued checkout publication is asynchronous: the
				// acknowledgement never waits on it, as a local ACK does not.
				s.recordUnwaitedReindex(ctx)
			}
			if outcome.Err == nil && outcome.Receipt != "" {
				outcome.Err = editGateCheckoutACKSeed(ctx, s)
			}
			return outcome
		}
		if err := ctx.Err(); err != nil {
			return mutationReindexOutcome{Err: err}
		}
		retirement := s.canonicalProjectionRetirement(admission.inlinePath)
		var reindexed bool
		if admission.move != nil {
			reindexed = admission.move.reindex(ctx, admission.inlinePath)
		} else {
			result := s.reindexFileResult(admission.inlinePath, nil)
			reindexed = result != nil
			if reindexed && batchPathRepaired(result, admission.inlinePath) {
				s.repairOlderBatchFailures(admission.inlinePath, admission.inlineSeq)
			}
		}
		if reindexed {
			retirement.run()
		}
		return mutationReindexOutcome{Reindexed: reindexed}
	}
	receipt := admission.receipt
	resumeIntent := suspendSourceMutationWriteIntent(ctx)
	defer resumeIntent()
	if admission.policy.freshness.requireFresh {
		err := s.awaitSourceAckTier(ctx, admission.policy, []string{receipt.path}, receipt.done, receipt)
		outcome := receipt.outcome(true)
		if err != nil {
			outcome.Err = err
		}
		return outcome
	}
	if admission.policy.local() {
		// The committed source call took the local path without a publication wait.
		s.recordUnwaitedReindex(ctx)
		outcome := receipt.outcome(true)
		if err := editGateCheckoutACKSeed(ctx, s); err != nil {
			outcome.Err = err
		}
		return outcome
	}
	waitLap := s.beginAcknowledgementLap(ctx, editAckReindexWait)
	if err := editGateACKSeed(ctx, s); err != nil {
		waitLap.finish()
		outcome := receipt.outcome(true)
		outcome.Err = err
		return outcome
	}
	waitCtx, cancel := context.WithTimeout(ctx, s.mutationWaitDuration())
	defer cancel()
	if !s.releaseDispatchSlotForWait(waitCtx, receipt.done) {
		waitLap.finish()
		return receipt.outcome(true)
	}
	select {
	case <-receipt.done:
		waitLap.finish()
		outcome := receipt.outcome(false)
		outcome.Receipt = ""
		return outcome
	case <-waitCtx.Done():
		waitLap.finish()
		return receipt.outcome(true)
	}
}

// Keep the combined entry for callers that have no source path lock. Source
// handlers admit first and explicitly release their locks before awaiting.
func (s *Server) mutationReindexState(ctx context.Context, absPath string) mutationReindexOutcome {
	return s.awaitSourceMutations(ctx, s.admitSourceMutations(ctx, absPath))
}

// mutationCheckoutScope is metadata-only so receipts remain inspectable while
// the selected checkout has no materialized graph. An unselected request is
// canonical; sharing a repository prefix does not give it sibling receipts.
func mutationCheckoutScope(ctx context.Context) (checkoutID, incarnation string) {
	if state := checkoutMutationFromContext(ctx); state != nil {
		return state.checkoutID, state.incarnation
	}
	if control := checkoutControlFromContext(ctx); control != nil {
		if !control.CheckoutScoped {
			return "", ""
		}
		return control.Checkout.CheckoutID, control.Checkout.Incarnation
	}
	if view := requestViewFromContext(ctx); view != nil && view.rider != nil {
		return view.rider.CheckoutID, ""
	}
	return "", ""
}

func mutationCheckoutScopeMatches(checkoutID, incarnation, candidateID, candidateIncarnation string) bool {
	if checkoutID != candidateID {
		return false
	}
	return incarnation == "" || incarnation == candidateIncarnation
}

// mutationReceiptsForRepos selects the same coherent checkout view as the
// request. Unknown repository ownership remains in scope within that view.
func (s *Server) mutationReceiptsForRepos(ctx context.Context, repos ...string) []*mutationReceipt {
	checkoutID, incarnation := mutationCheckoutScope(ctx)
	repoScope := make(map[string]struct{}, len(repos))
	for _, repo := range repos {
		if repo != "" {
			repoScope[repo] = struct{}{}
		}
	}

	var receipts []*mutationReceipt
	s.mutationReceipts.Range(func(_, value any) bool {
		receipt, ok := value.(*mutationReceipt)
		if !ok {
			return true
		}
		if !mutationCheckoutScopeMatches(checkoutID, incarnation, receipt.checkoutID, receipt.checkoutIncarnation) {
			return true
		}
		if len(repoScope) > 0 && receipt.repo != "" {
			if _, included := repoScope[receipt.repo]; !included {
				return true
			}
		}
		// Superseded content and failures covered by verified root recovery
		// remain historical receipts, not current-view freshness gaps. This
		// never marks an original result fresh; exact route readiness remains
		// the authority for the current view.
		receipt.mu.RLock()
		historical := receipt.completed && (receipt.reconciled || (receipt.checkoutScoped && (errors.Is(receipt.result.Err, indexer.ErrCheckoutRefreshSuperseded) || receipt.barrierRecoveredGeneration > 0)) ||
			(receipt.reconcileCommitSeq != 0 && settledCommittedReconcileWithoutPublication(receipt.graphReason)))
		receipt.mu.RUnlock()
		if historical {
			return true
		}
		receipts = append(receipts, receipt)
		return true
	})
	return receipts
}

// mutationFreshnessSummaryForRepos is a non-blocking version of the freshness
// barrier for partial diagnostic results. It uses the same checkout and repo
// scope as the waiting path, but never turns a pending ticket into a failure.
func (s *Server) mutationFreshnessSummaryForRepos(ctx context.Context, repos ...string) (pending bool, err error) {
	var failures []error
	for _, receipt := range s.mutationReceiptsForRepos(ctx, repos...) {
		outcome := receipt.outcome(true)
		if outcome.Pending {
			pending = true
			continue
		}
		if outcome.Err != nil {
			failures = append(failures, fmt.Errorf("failed receipt=%s path=%q: %w", receipt.id, receipt.path, outcome.Err))
		} else if !outcome.Reindexed {
			failures = append(failures, fmt.Errorf("failed receipt=%s path=%q: reindex not confirmed", receipt.id, receipt.path))
		}
	}
	return pending, errors.Join(failures...)
}

// derivedFanoutKeyComplete is the wire spelling of the bounded-derived-pass
// completeness half of a mutation's graph verdict. Keep the key names stable:
// a client that polls change.receipt reads them next to graph_status.
const (
	derivedFanoutKeyComplete = "derived_fanout_complete"
	derivedFanoutKeyDropped  = "derived_fanout_stale_files"
	derivedFanoutKeyPasses   = "derived_fanout_bounded_passes"
	derivedFanoutKeyNote     = "derived_fanout_note"
)

// attachDerivedFanout renders the completeness fact for the bounded derived
// passes a reindex ran.
//
// graph_status answers "has the graph read these bytes". It does NOT answer
// "is the graph coherent with them": the affected-by re-resolution that
// rebinds the edited symbol's dependants is bounded, and when that bound fires
// the named files keep edges and persisted reference facts derived against the
// pre-edit shape while graph_status still reads "fresh". The two facts are
// therefore published side by side, and a complete fan-out is published as a
// positive answer rather than as an absent key — a caller must be able to tell
// "the pass finished" from "this path never measured it".
//
// An unobserved fact renders nothing at all: a mutation that never reached the
// graph (admission failure, a storm batch, a checkout refresh) has no fan-out
// verdict, and rendering one would be an invented certification.
func attachDerivedFanout(resp map[string]any, fanout indexer.DerivedFanoutCompleteness) {
	if resp == nil || !fanout.Observed {
		return
	}
	resp[derivedFanoutKeyComplete] = fanout.Complete
	if fanout.Complete {
		return
	}
	if fanout.Dropped > 0 {
		resp[derivedFanoutKeyDropped] = fanout.Dropped
	}
	if len(fanout.Passes) > 0 {
		resp[derivedFanoutKeyPasses] = append([]string(nil), fanout.Passes...)
	}
	resp[derivedFanoutKeyNote] = "the graph read these bytes, but a bounded derived pass stopped at its cap: " +
		"the files it dropped still hold edges and reference facts derived from the PRE-edit shape. " +
		"Waiting does not fix it — re-read or re-resolve a dependant before trusting its call graph, " +
		"or raise index.affected_by_reresolve_max"
}

// derivedFanoutForMutation recovers the bounded-fan-out completeness fact for
// one recorded mutation from the freshness receipt its graph half was stamped
// from.
//
// The lookup is by (path, generation) rather than by receipt id on purpose:
// mutationReindexState deliberately blanks outcome.Receipt once the ticket has
// already reported, because there is then nothing left for a client to poll —
// so the commit ledger keeps no id for exactly the common case. The pair is
// just as identifying: the watcher allocates one generation per admitted
// mutation of a path (indexer scheduleFileMutation), and it is what the ledger
// does retain. Receipts age out sooner than commit records, so an old record
// simply carries no fan-out verdict, which is the honest answer.
func (s *Server) derivedFanoutForMutation(absPath string, generation uint64) (indexer.DerivedFanoutCompleteness, bool) {
	if absPath == "" || generation == 0 {
		return indexer.DerivedFanoutCompleteness{}, false
	}
	clean := filepath.Clean(absPath)
	var found indexer.DerivedFanoutCompleteness
	var ok bool
	s.mutationReceipts.Range(func(_, value any) bool {
		receipt, isReceipt := value.(*mutationReceipt)
		if !isReceipt || receipt.generation != generation || filepath.Clean(receipt.path) != clean {
			return true
		}
		receipt.mu.RLock()
		if receipt.completed && receipt.result.Err == nil && receipt.result.Reindexed &&
			receipt.result.DerivedFanout.Observed {
			found = receipt.result.DerivedFanout
			ok = true
		}
		receipt.mu.RUnlock()
		return !ok
	})
	return found, ok
}

func (s *Server) mutationReceiptState(id string) (mutationReindexOutcome, bool) {
	value, ok := s.mutationReceipts.Load(id)
	if !ok {
		return mutationReindexOutcome{}, false
	}
	receipt, ok := value.(*mutationReceipt)
	if !ok {
		return mutationReindexOutcome{}, false
	}
	select {
	case <-receipt.done:
		return receipt.outcome(false), true
	default:
		return receipt.outcome(true), true
	}
}

// attachMutationFreshness records mutually exclusive freshness states. Syntax
// health is only authoritative after completed reindex; reading it while a
// watcher patch is pending would surface stale parse errors and provoke an
// unnecessary source re-read.
func attachMutationFreshnessFields(resp map[string]any, outcome mutationReindexOutcome) {
	for _, key := range []string{"reindex_pending", "reindex_error", "reindex_receipt", "reindex_generation", "applied_generation", "syntax_health", "derived_fanout"} {
		delete(resp, key)
	}
	resp["reindexed"] = outcome.Reindexed
	// graph_status is the freshness half of the mutation contract, named so it
	// reads next to disk_status (mutation_commit.go) rather than having to be
	// inferred from the reindexed / reindex_pending / reindex_error triple.
	resp["graph_status"] = graphStatusFor(outcome)
	if outcome.graphReason != "" {
		resp["reason"] = outcome.graphReason
	}
	if outcome.Err != nil {
		resp["reindex_error"] = outcome.Err.Error()
	}
	if outcome.Pending {
		resp["reindex_pending"] = true
	}
	attachMutationTierState(resp, outcome.tiers)
	attachDerivedFanout(resp, outcome.DerivedFanout)
	if outcome.Generation > 0 {
		resp["reindex_generation"] = outcome.Generation
	}
	if outcome.AppliedGeneration > 0 {
		resp["applied_generation"] = outcome.AppliedGeneration
	}
	if outcome.Receipt != "" {
		resp["reindex_receipt"] = outcome.Receipt
	}
}

func (s *Server) attachMutationFreshness(resp map[string]any, relPath, absPath string, outcome mutationReindexOutcome) {
	attachMutationFreshnessFields(resp, outcome)
	if outcome.Pending {
		resp["reindex_pending"] = true
		return
	}
	if outcome.Reindexed && !outcome.checkoutScoped {
		if health := s.fileSyntaxHealth(relPath, absPath); health != nil {
			resp["syntax_health"] = health
		}
	}
}

// plannedSource retains the bytes used to calculate a multi-file rewrite.
// Admission verifies the complete set before the first physical effect.
type plannedSource struct {
	path    string
	before  []byte
	existed bool
}

func lockPlannedSources(ctx context.Context, plans []plannedSource) (context.Context, func(), error) {
	paths := make([]string, 0, len(plans))
	for _, plan := range plans {
		paths = append(paths, plan.path)
	}
	ctx, release, err := acquireMutationPaths(ctx, paths)
	if err != nil {
		return ctx, nil, err
	}
	for _, plan := range plans {
		current, readErr := readRegularFile(plan.path)
		if !plan.existed && errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil || !plan.existed || !bytes.Equal(current, plan.before) {
			release()
			return ctx, nil, fmt.Errorf("%w: planned source changed before admission: %s", errMutationNotApplied, plan.path)
		}
	}
	if err := ctx.Err(); err != nil {
		release()
		return ctx, nil, err
	}
	return ctx, release, nil
}
