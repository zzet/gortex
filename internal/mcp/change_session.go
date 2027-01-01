package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/platform"
)

// Change records remember one change between two calls of the MCP session that
// owns it: what a planned refactor started from, or which diff a partial
// validation was reading. This file holds the bounded store. A record keeps
// its state as one encoded value, so what it retains is exactly what it is
// charged for, and it cannot hold a reader, a context or a lease.

const (
	// changeRecordsPerSession and changeSessionMaxBytes bound one MCP session.
	changeRecordsPerSession = 4
	changeSessionMaxBytes   = 8 << 20
	// changeRecordIdle is how long an unused record is kept.
	changeRecordIdle = 30 * time.Minute
	// changeRecordOverhead is charged per record beside its state.
	changeRecordOverhead = 1 << 10
	// changeOpReserve is charged while an operation runs, for the state it
	// may publish.
	changeOpReserve = 256 << 10

	// changeStoreFallbackBytes and changeStoreMaxBytes bound the daemon-wide
	// ceiling that changeStoreCeiling derives.
	changeStoreFallbackBytes = 32 << 20
	changeStoreMaxBytes      = 256 << 20
)

// changeErrorReason is why a change operation was refused.
type changeErrorReason string

const (
	changeInvalid        changeErrorReason = "invalid_argument"
	changeNoSession      changeErrorReason = "session_required"
	changeUnknown        changeErrorReason = "unknown_change"
	changeBusy           changeErrorReason = "busy"
	changeLimit          changeErrorReason = "limit"
	changeGone           changeErrorReason = "discarded"
	changeOutOfScope     changeErrorReason = "out_of_scope"
	changeWrongCheckout  changeErrorReason = "checkout_conflict"
	changeNoWorkingCopy  changeErrorReason = "unsupported_view"
	changeBaselineUnsure changeErrorReason = "incomplete_baseline"
	changeHeadMoved      changeErrorReason = "head_changed"
	changeInputsMoved    changeErrorReason = "inputs_changed"
)

// changeError is a refusal the caller can act on. Recovery says how.
type changeError struct {
	Reason   changeErrorReason
	Message  string
	Recovery string
}

func (e *changeError) Error() string { return e.Message + ": " + e.Recovery }

var (
	errChangeUnknown = &changeError{changeUnknown,
		"no change record with this id in this session",
		"records end with their session, after 30 idle minutes, when discarded, or closed ones when room is needed; validate the edits on disk or begin again"}
	errChangeBusy = &changeError{changeBusy,
		"another call is working on this change record", "retry when it has answered"}
	errChangeGone = &changeError{changeGone,
		"the change record was discarded, expired or lost its session while this call ran", "nothing was saved"}
	errChangeSessionFull = &changeError{changeLimit,
		"this session has no room for another open change record", "finish or discard one of its records"}
	errChangeStoreFull = &changeError{changeLimit,
		"open change records use all the memory reserved for them", "retry later, or use the change operations that keep no record"}
	errChangeClosing = &changeError{changeGone, "the server is shutting down", "nothing was saved"}
)

// changeStore holds the change records of every session. The zero value is
// ready; a server that is never asked for a record allocates nothing and runs
// no timer. Its lock is never held while an operation works.
type changeStore struct {
	mu      sync.Mutex
	owners  map[string]map[string]*changeRecord
	bytes   int64
	closed  bool
	timer   *time.Timer
	ceiling int64            // replaces the derived limit when set
	now     func() time.Time // time.Now when nil
}

type changeRecord struct {
	id     string
	used   time.Time
	closed bool
	state  []byte // replaced as a whole, never modified; nil until first published
	bytes  int64  // what the store is charged for this record
	op     *changeOp
}

// changeOp is one operation's exclusive claim on a record. Its context ends
// when the record is removed.
type changeOp struct {
	store  *changeStore
	owner  string
	rec    *changeRecord
	cancel context.CancelCauseFunc
	id     string
	state  []byte // the record's state when the operation began
	closed bool
}

// changeStoreCeiling is the daemon-wide limit: 1/64 of an installed memory
// limit, or 1/256 of the host's memory without one. A small explicit limit is
// never raised to a minimum.
func changeStoreCeiling(memoryLimit int64, hostMemory uint64) int64 {
	if memoryLimit <= 0 || memoryLimit >= 1<<60 {
		return max(int64(min(hostMemory/256, changeStoreMaxBytes)), changeStoreFallbackBytes)
	}
	return max(1, min(memoryLimit/64, changeStoreMaxBytes))
}

// limit follows a memory limit that changes while the daemon runs.
func (cs *changeStore) limit() int64 {
	if cs.ceiling != 0 {
		return cs.ceiling
	}
	return changeStoreCeiling(debug.SetMemoryLimit(-1), platform.HostPhysicalMemoryBytes())
}

func (cs *changeStore) clock() time.Time {
	if cs.now != nil {
		return cs.now()
	}
	return time.Now()
}

func newChangeRecord() (*changeRecord, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	return &changeRecord{id: "cs_" + hex.EncodeToString(raw[:])}, nil
}

// start claims a new record. It is listed, and counts against the limits, only
// once the operation has published into it or while it runs.
func (cs *changeStore) start(ctx context.Context, owner string) (*changeOp, context.Context, error) {
	rec, err := newChangeRecord()
	if err != nil {
		return nil, nil, err
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if err := cs.insertLocked(ctx, owner, rec, changeOpReserve); err != nil {
		return nil, nil, err
	}
	op, opCtx := cs.claimLocked(ctx, owner, rec)
	return op, opCtx, nil
}

// saveClosed admits immutable evidence in one step, charging its exact size.
// Preparing the ID and rendering the answer do not evict prior snapshots.
func (cs *changeStore) saveClosed(ctx context.Context, owner string, rec *changeRecord) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	rec.closed = true
	return cs.insertLocked(ctx, owner, rec, 0)
}

func (cs *changeStore) insertLocked(ctx context.Context, owner string, rec *changeRecord, reserve int64) error {
	if cs.closed {
		return errChangeClosing
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cost := changeRecordOverhead + int64(len(rec.state))
	if cost+reserve > cs.limit() {
		return errChangeStoreFull
	}
	cs.expireLocked()
	if err := cs.admitLocked(owner, nil, cost+reserve, 1); err != nil {
		return err
	}
	if cs.owners == nil {
		cs.owners = make(map[string]map[string]*changeRecord)
	}
	if cs.owners[owner] == nil {
		cs.owners[owner] = make(map[string]*changeRecord, changeRecordsPerSession)
	}
	rec.used = cs.clock()
	cs.owners[owner][rec.id] = rec
	cs.chargeLocked(rec, cost)
	cs.armLocked()
	return nil
}

// resume claims an existing record. A record another session owns answers like
// one that does not exist.
func (cs *changeStore) resume(ctx context.Context, owner, id string) (*changeOp, context.Context, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	rec, err := cs.lookupLocked(owner, id)
	if err != nil {
		return nil, nil, err
	}
	if rec.op != nil {
		return nil, nil, errChangeBusy
	}
	if err := cs.admitLocked(owner, rec, changeOpReserve, 0); err != nil {
		return nil, nil, err
	}
	op, opCtx := cs.claimLocked(ctx, owner, rec)
	return op, opCtx, nil
}

func (cs *changeStore) claimLocked(ctx context.Context, owner string, rec *changeRecord) (*changeOp, context.Context) {
	opCtx, cancel := context.WithCancelCause(ctx)
	rec.op = &changeOp{store: cs, owner: owner, rec: rec, cancel: cancel, id: rec.id, state: rec.state, closed: rec.closed}
	rec.used = cs.clock()
	cs.chargeLocked(rec, changeOpReserve)
	return rec.op, opCtx
}

// publish replaces the record's state and ends the claim. It fails, leaving
// the previous state, when the record is gone or the new state does not fit.
func (op *changeOp) publish(state []byte, closed bool) error {
	cs := op.store
	cs.mu.Lock()
	defer cs.mu.Unlock()
	// Expired records go before closed ones that are still in use. This record
	// can be among them, so its claim is checked afterwards.
	cs.expireLocked()
	if op.rec.op != op {
		return errChangeGone
	}
	grown := changeRecordOverhead + int64(len(state)) - op.rec.bytes
	if grown > 0 {
		if err := cs.admitLocked(op.owner, op.rec, grown, 0); err != nil {
			return err
		}
	}
	cs.chargeLocked(op.rec, grown)
	op.rec.state, op.rec.closed, op.rec.op = state, closed, nil
	op.rec.used = cs.clock()
	return nil
}

// release ends a claim that did not publish. A record that never held a state
// goes with it. It does nothing after publish or after the record was removed.
func (op *changeOp) release() {
	cs := op.store
	cs.mu.Lock()
	defer cs.mu.Unlock()
	defer op.cancel(nil)
	if op.rec.op != op {
		return
	}
	if op.rec.state == nil {
		cs.removeLocked(op.owner, op.rec, nil)
		return
	}
	op.rec.op = nil
	cs.chargeLocked(op.rec, -changeOpReserve)
}

// changeSnapshot is a record's last published state.
type changeSnapshot struct {
	ID     string
	Closed bool
	Busy   bool
	state  []byte
}

func (rec *changeRecord) snapshot() changeSnapshot {
	return changeSnapshot{ID: rec.id, Closed: rec.closed, Busy: rec.op != nil, state: rec.state}
}

// read returns a record's last published state, also while an operation works
// on the next one.
func (cs *changeStore) read(owner, id string) (changeSnapshot, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	rec, err := cs.lookupLocked(owner, id)
	if err != nil {
		return changeSnapshot{}, err
	}
	if rec.state == nil {
		return changeSnapshot{}, errChangeBusy
	}
	rec.used = cs.clock()
	return rec.snapshot(), nil
}

// list returns the session's records that hold a state, last used first. It
// does not extend their lifetime.
func (cs *changeStore) list(owner string) []changeSnapshot {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.expireLocked()
	records := make([]*changeRecord, 0, len(cs.owners[owner]))
	for _, rec := range cs.owners[owner] {
		if rec.state != nil {
			records = append(records, rec)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if !records[i].used.Equal(records[j].used) {
			return records[i].used.After(records[j].used)
		}
		return records[i].id < records[j].id
	})
	out := make([]changeSnapshot, len(records))
	for i, rec := range records {
		out[i] = rec.snapshot()
	}
	return out
}

// discard removes a record and cancels the operation working on it.
func (cs *changeStore) discard(owner, id string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	rec, err := cs.lookupLocked(owner, id)
	if err != nil {
		return err
	}
	cs.removeLocked(owner, rec, errChangeGone)
	return nil
}

// drop removes every record of a session that ended.
func (cs *changeStore) drop(owner string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for _, rec := range cs.owners[owner] {
		cs.removeLocked(owner, rec, errChangeGone)
	}
}

// close removes every record and refuses new ones.
func (cs *changeStore) close() {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.closed = true
	for owner, records := range cs.owners {
		for _, rec := range records {
			cs.removeLocked(owner, rec, errChangeClosing)
		}
	}
	if cs.timer != nil {
		cs.timer.Stop()
		cs.timer = nil
	}
}

func (cs *changeStore) lookupLocked(owner, id string) (*changeRecord, error) {
	if cs.closed {
		return nil, errChangeClosing
	}
	cs.expireLocked()
	rec := cs.owners[owner][id]
	if rec == nil {
		return nil, errChangeUnknown
	}
	return rec, nil
}

// admitLocked makes room for more bytes and records of owner, reclaiming
// closed records, oldest first. keep is never reclaimed, and neither is an
// open record: the call fails instead. Callers expire idle records first.
func (cs *changeStore) admitLocked(owner string, keep *changeRecord, bytes int64, records int) error {
	for {
		held := int64(0)
		for _, rec := range cs.owners[owner] {
			held += rec.bytes
		}
		if len(cs.owners[owner])+records <= changeRecordsPerSession && held+bytes <= changeSessionMaxBytes {
			break
		}
		if !cs.reclaimLocked(keep, owner) {
			return errChangeSessionFull
		}
	}
	for ceiling := cs.limit(); cs.bytes+bytes > ceiling; {
		owners := make([]string, 0, len(cs.owners))
		for name := range cs.owners {
			owners = append(owners, name)
		}
		if !cs.reclaimLocked(keep, owners...) {
			return errChangeStoreFull
		}
	}
	return nil
}

// reclaimLocked removes the closed record of owners that was used longest ago.
func (cs *changeStore) reclaimLocked(keep *changeRecord, owners ...string) bool {
	var oldest *changeRecord
	var oldestOwner string
	for _, owner := range owners {
		for _, rec := range cs.owners[owner] {
			if rec != keep && rec.closed && rec.op == nil && (oldest == nil || rec.used.Before(oldest.used)) {
				oldest, oldestOwner = rec, owner
			}
		}
	}
	if oldest == nil {
		return false
	}
	cs.removeLocked(oldestOwner, oldest, nil)
	return true
}

func (cs *changeStore) chargeLocked(rec *changeRecord, bytes int64) {
	rec.bytes += bytes
	cs.bytes += bytes
}

func (cs *changeStore) removeLocked(owner string, rec *changeRecord, cause error) {
	delete(cs.owners[owner], rec.id)
	if len(cs.owners[owner]) == 0 {
		delete(cs.owners, owner)
	}
	cs.chargeLocked(rec, -rec.bytes)
	rec.state = nil
	if rec.op != nil {
		rec.op.cancel(cause)
		rec.op = nil
	}
}

func (cs *changeStore) expireLocked() {
	now := cs.clock()
	for owner, records := range cs.owners {
		for _, rec := range records {
			if now.Sub(rec.used) >= changeRecordIdle {
				cs.removeLocked(owner, rec, errChangeGone)
			}
		}
	}
}

// armLocked keeps one timer running while there are records, so an abandoned
// one does not wait for the next call to be freed.
func (cs *changeStore) armLocked() {
	if cs.timer != nil || cs.closed || len(cs.owners) == 0 {
		return
	}
	next, now := changeRecordIdle, cs.clock()
	for _, records := range cs.owners {
		for _, rec := range records {
			next = min(next, changeRecordIdle-now.Sub(rec.used))
		}
	}
	cs.timer = time.AfterFunc(max(next, time.Second), func() {
		cs.mu.Lock()
		defer cs.mu.Unlock()
		cs.timer = nil
		cs.expireLocked()
		cs.armLocked()
	})
}

// changeContextError is the error of an operation whose context ended: the
// removal of its record when that is what ended it, the caller's otherwise.
func changeContextError(ctx context.Context) error {
	var gone *changeError
	if cause := context.Cause(ctx); errors.As(cause, &gone) {
		return gone
	}
	return ctx.Err()
}
