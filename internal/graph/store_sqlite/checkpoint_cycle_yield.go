package store_sqlite

import (
	"context"
	"errors"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Background checkpoints yield to mutation cycles.
//
// The periodic PASSIVE loop and the bounded WAL reclaim are background work:
// neither is needed for an edit to publish, and on a large log a PASSIVE pass
// is seconds of CPU (page copies plus wal-index lookups). Under a daemon
// running with few cores that CPU comes straight out of the edit cycle that
// holds the build lane. So, once the daemon installs a build-lane predicate
// (SetBuildLaneBusy):
//
//   - no background checkpoint attempt starts while the lane is held; the
//     loops retry at their next poll, which lands in an idle window;
//   - an attempt already running when a cycle takes the lane is cancelled
//     (cause errWALCheckpointYieldedToCycle) within
//     walCheckpointCycleYieldPoll: its PASSIVE or TRUNCATE is interrupted, a
//     reader wait ends, the writer is released;
//   - deferral is bounded for the PASSIVE loop only, by WAL progress: once
//     a busy lane has kept it off for walCheckpointMaxCycleDeferral (Ts)
//     during which the log made no progress (no PASSIVE advanced the
//     backfill, no reset restarted the log) and the WAL is above its
//     pressure threshold, ONE PASSIVE runs anyway, without yielding. It takes
//     no writer, never pauses for the lane, and its page copy is paced by the
//     editing copy budget (wal_copy_pause.go), so its CPU stays bounded while
//     a lane that never goes idle can no longer grow the log without
//     backfill. It runs even where the PASSIVE would stand aside for the
//     reclaim (the log over the reclaim's threshold): the reclaim is refused
//     on a busy lane below its pressure mark, so "the reclaim owns it" would
//     leave nothing running. A forced run starts a new episode, so forced
//     runs are at least Ts apart. The reclaim (whose reset takes the writer
//     and a TRUNCATE) does not run during a cycle below its pressure mark;
//     over its hard cap one attempt runs despite the lane (wal_reclaim.go).
//
// Nothing else changes: the open-read gate, TRUNCATE-first, the writer hold
// cap and the bulk-lease coordination behave exactly as before whenever the
// lane is idle, and a store without a predicate (tests, CLI, in-memory) never
// defers.

// errWALCheckpointInFlight refuses a background attempt while another one
// (the periodic PASSIVE or the reclaim) runs.
var errWALCheckpointInFlight = errors.New("store_sqlite: wal checkpoint: another background checkpoint is in flight")

var errWALCheckpointYieldedToCycle = errors.New("store_sqlite: wal checkpoint yielded to a mutation cycle holding the build lane")

// Vars, not consts, only so the in-package cases can shorten the cadence;
// production never assigns them.
var (
	// walCheckpointCycleYieldPoll is how often a running background attempt
	// checks the build lane.
	walCheckpointCycleYieldPoll = 20 * time.Millisecond
	// defaultWALCheckpointMaxCycleDeferral bounds how long the PASSIVE loop
	// may be kept off a busy lane without WAL progress before one attempt
	// runs anyway (when the WAL is above its threshold). Override with
	// GORTEX_SQLITE_WAL_CHECKPOINT_CYCLE_DEFER_MS (0 disables the yield).
	defaultWALCheckpointMaxCycleDeferral = 10 * time.Second
)

const walCheckpointMaxCycleDeferralCap = 30 * time.Minute

// checkpointCyclePolicy is how a background checkpoint attempt treats the
// build lane.
type checkpointCyclePolicy uint8

const (
	// checkpointYieldsToCycle: refused while the lane is held, cancelled when
	// a cycle takes it.
	checkpointYieldsToCycle checkpointCyclePolicy = iota
	// checkpointIgnoresCycle: ignores the lane — the bounded-deferral PASSIVE,
	// and a reclaim over the WAL ceiling (still under the writer-hold cap and
	// the open-read gate).
	checkpointIgnoresCycle
	// checkpointOverridesLease: the reclaim over the WAL ceiling while a
	// generation bulk window holds the checkpoint lease. It ignores the lease
	// and the lane (never another attempt in flight), runs under the
	// writer-hold cap, and is rate-limited (walReclaimLeaseOverrideSpacing).
	checkpointOverridesLease
	// checkpointOverridesLeaseAndCycle: the lease override over the WAL hard
	// cap, which also ignores the lane (see reclaimWALAttempt).
	checkpointOverridesLeaseAndCycle
)

// checkpointCycleYield is the build-lane predicate and its counters. It lives
// on the shared core (inside walReclaimState) so every handle sees one.
type checkpointCycleYield struct {
	busy              atomic.Pointer[func() bool]
	withdrawalWaiting atomic.Int64 // interactive checkout between writes, awaiting the reclaim

	deferrals atomic.Int64 // PASSIVE attempts not started: lane held
	yields    atomic.Int64 // attempts (PASSIVE or reclaim) cancelled by a cycle
	forced    atomic.Int64 // PASSIVE attempts forced past the starvation bound
	refusals  atomic.Int64 // reclaim attempts not started: lane held
	ceiling   atomic.Int64 // reclaim attempts run despite the lane: WAL over the hard cap
	// lastHardCap is the unix nanos of the last of those.
	lastHardCap atomic.Int64

	// loopThreshold is the running reclaim loop's threshold (0 when no loop
	// runs): over it the periodic PASSIVE stands aside.
	loopThreshold atomic.Int64

	leaseOverrides    atomic.Int64 // reclaim attempts run inside a bulk window: WAL over the ceiling
	lastLeaseOverride atomic.Int64 // unix nanos of the last one

	retirementWaits    atomic.Int64 // retirement chunks that waited for the reclaim (retirement_wal_wait.go)
	retirementTimeouts atomic.Int64 // of those, waits that ran out and proceeded

	retirementEditYields        atomic.Int64 // retirement chunks that waited for an edit-path writer
	retirementEditYieldTimeouts atomic.Int64 // of those, waits that ran out and proceeded

	maxDeferralOnce sync.Once
	maxDeferral     time.Duration
}

// SetBuildLaneBusy installs the predicate the background checkpoints consult:
// it reports whether a derived build (a mutation cycle) holds the daemon's
// build lane. It must be cheap and must not block; it is called every
// walCheckpointCycleYieldPoll while an attempt runs. nil removes it.
func (s *Store) SetBuildLaneBusy(busy func() bool) {
	if s.coreless() {
		return
	}
	if busy == nil {
		s.walReclaim.cycle.busy.Store(nil)
		return
	}
	s.walReclaim.cycle.busy.Store(&busy)
}

// buildLaneBusy reports the installed predicate's answer (false without one).
func (s *Store) buildLaneBusy() bool {
	if s.coreless() {
		return false
	}
	p := s.walReclaim.cycle.busy.Load()
	// An announced mutation (edit or undo, admission to route flip) counts
	// as a held lane: background work stands down for all of it.
	if s.walReclaim.cycle.withdrawalWaiting.Load() > 0 && !s.CompetingWriteWanted() {
		// The lane owner has stopped writing and awaits a producer reset.
		// Actual queued writers and ordinary edit announcements still win.
		return false
	}
	busy := p != nil && ((*p)() || s.editIntentActive())
	if busy {
		s.walCopy.sawBusy(time.Now())
	}
	return busy
}

func (s *Store) hasBuildLanePredicate() bool {
	return !s.coreless() && s.walReclaim.cycle.busy.Load() != nil
}

// maxCycleDeferral resolves GORTEX_SQLITE_WAL_CHECKPOINT_CYCLE_DEFER_MS once
// per store. 0 disables the yield altogether (attempts ignore the lane).
func (s *Store) maxCycleDeferral() time.Duration {
	c := &s.walReclaim.cycle
	c.maxDeferralOnce.Do(func() {
		c.maxDeferral = defaultWALCheckpointMaxCycleDeferral
		if raw := strings.TrimSpace(os.Getenv("GORTEX_SQLITE_WAL_CHECKPOINT_CYCLE_DEFER_MS")); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
				c.maxDeferral = min(time.Duration(ms)*time.Millisecond, walCheckpointMaxCycleDeferralCap)
			}
		}
	})
	return c.maxDeferral
}

// cycleYieldEnabled reports whether background attempts consult the lane.
func (s *Store) cycleYieldEnabled() bool {
	return s.hasBuildLanePredicate() && s.maxCycleDeferral() > 0
}

// watchBuildLane cancels a yielding attempt once a cycle holds the lane. It
// runs on the attempt's own watcher goroutine (beginBackgroundCheckpointAttempt)
// and returns when the attempt ends, shutdown begins, or it cancelled.
func (s *Store) watchBuildLane(attempt *backgroundCheckpointAttempt, stop <-chan struct{}) {
	ticker := time.NewTicker(walCheckpointCycleYieldPoll)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			attempt.cancel(context.Canceled)
			return
		case <-attempt.done:
			return
		case <-ticker.C:
			if s.cycleYieldEnabled() && s.buildLaneBusy() {
				if attempt.copy != nil && attempt.copy.copying.Load() {
					// A paced pass waits in its page writes instead: an
					// interrupt would discard every page it copied.
					continue
				}
				s.walReclaim.cycle.yields.Add(1)
				attempt.cancel(errWALCheckpointYieldedToCycle)
				return
			}
		}
	}
}

// cycleDeferral is the PASSIVE loop's goroutine-local deferral state.
type cycleDeferral struct {
	since  time.Time // first deferral, yield or stand-aside since the last attempt that ran
	logged bool      // the episode's deferral line was written
	// progressAt is when the episode last saw the WAL make progress; mark is
	// the observation the next one is compared with.
	progressAt time.Time
	mark       walProgressMark
}

// walProgressMark is the part of the wal-index header that moves only when
// the log makes progress: the backfilled prefix (a checkpoint copied frames)
// and the salt (the log was reset or restarted). Appends move neither.
type walProgressMark struct {
	valid    bool
	salt     [8]byte
	backfill uint32
}

// observe starts (or continues) the episode and notes WAL progress since the
// previous observation. An unreadable wal-index is no evidence either way.
func (d *cycleDeferral) observe(now time.Time, mark walProgressMark) {
	if d.since.IsZero() {
		d.since = now
	}
	if !mark.valid {
		return
	}
	if d.mark.valid && mark != d.mark {
		d.progressAt = now
	}
	d.mark = mark
}

// starvedFor is how long the episode has gone without WAL progress.
func (d *cycleDeferral) starvedFor(now time.Time) time.Duration {
	from := d.since
	if d.progressAt.After(from) {
		from = d.progressAt
	}
	return now.Sub(from)
}

// decide reports whether the loop's due attempt may run now and, if so,
// whether it is the forced one. While a cycle holds the lane the attempt is
// deferred until the episode has gone maxDeferral without WAL progress
// (progress is read on every deferred poll); then, if the WAL is over its
// pressure threshold (overThreshold), one forced PASSIVE runs.
func (d *cycleDeferral) decide(now time.Time, busy bool, maxDeferral time.Duration, progress func() walProgressMark, overThreshold func() bool) (run, forced bool) {
	if !busy {
		return true, false
	}
	d.observe(now, progress())
	if maxDeferral > 0 && d.starvedFor(now) >= maxDeferral && overThreshold() {
		return true, true
	}
	return false, false
}

// starvedPast is consulted where the PASSIVE would stand aside for the
// reclaim. While the lane is busy the stand-aside belongs to the deferral
// episode; it reports whether the episode has gone the bound without WAL
// progress, i.e. the reclaim was refused (or never reset the log) all along.
// Then the PASSIVE stops standing aside and decide forces it. An idle lane
// never starves: the reclaim is free to run.
func (d *cycleDeferral) starvedPast(now time.Time, lane cycleLane) bool {
	if !lane.busy() {
		return false
	}
	d.observe(now, lane.progressMark())
	return d.starvedFor(now) >= lane.maxDeferral
}

// ran resets the episode after an attempt that was not cut short by a cycle.
func (d *cycleDeferral) ran() { *d = cycleDeferral{} }

// yielded starts (or continues) an episode after an attempt a cycle cut short.
func (d *cycleDeferral) yielded(now time.Time) {
	if d.since.IsZero() {
		d.since = now
	}
}

func logCycleDeferral(d *cycleDeferral, now time.Time) {
	if d.logged {
		return
	}
	d.logged = true
	log.Printf("store_sqlite: wal checkpoint deferred mode=PASSIVE reason=build_lane_busy deferred_for=%s", now.Sub(d.since).Round(time.Millisecond))
}

func logCycleForced(d *cycleDeferral, now time.Time) {
	log.Printf("store_sqlite: wal checkpoint forced mode=PASSIVE reason=cycle_deferral_bound deferred_for=%s no_progress_for=%s",
		now.Sub(d.since).Round(time.Millisecond), d.starvedFor(now).Round(time.Millisecond))
}

func logPassiveReclaimStandAside(skips *walReclaimSkipLog, now time.Time, policyBytes, threshold int64) {
	skips.count++
	if skips.last.IsZero() || now.Sub(skips.last) >= walReclaimSkipLogInterval {
		log.Printf("store_sqlite: wal checkpoint stood aside mode=PASSIVE reason=reclaim_owns n=%d policy_bytes=%d threshold_bytes=%d",
			skips.count, policyBytes, threshold)
		skips.count, skips.last = 0, now
	}
}

// cycleLane is the PASSIVE schedule's view of the build lane. The zero value
// (no store, or the yield disabled) is never busy.
type cycleLane struct {
	store       *Store
	maxDeferral time.Duration
}

// cycleLane returns the lane view for this store's PASSIVE loop. The
// predicate is read on every poll, so one installed after Open (the daemon
// wires it once the build gate exists) takes effect at the next attempt.
func (s *Store) cycleLane() cycleLane {
	if s.coreless() {
		return cycleLane{}
	}
	return cycleLane{store: s, maxDeferral: s.maxCycleDeferral()}
}

func (l cycleLane) busy() bool {
	return l.store != nil && l.maxDeferral > 0 && l.store.buildLaneBusy()
}

// progressMark reads the log's progress mark (walProgressMark) from the
// wal-index header: one small read of the -shm file, no SQL, no lock.
func (l cycleLane) progressMark() walProgressMark {
	if l.store == nil {
		return walProgressMark{}
	}
	backfill, mark := passiveBackfillMark(l.store.dbPath)
	return walProgressMark{valid: mark.Valid, salt: mark.Salt, backfill: backfill}
}

func (l cycleLane) noteDeferral() {
	if l.store != nil {
		l.store.walReclaim.cycle.deferrals.Add(1)
	}
}

func (l cycleLane) noteForced() {
	if l.store != nil {
		l.store.walReclaim.cycle.forced.Add(1)
	}
}

// over reports whether the -wal file is above the pressure threshold (a stat
// failure counts as over, like due's: pressure control must not turn off).
func (g *walPressureGate) over(walPath string) bool {
	if g.thresholdBytes <= 0 {
		return false
	}
	state, found, err := readSQLiteWALFileState(walPath)
	if err != nil {
		return true
	}
	return found && state.size > g.thresholdBytes
}

// cycleCancelled reports an attempt a mutation cycle cut short.
func cycleCancelled(attempt *backgroundCheckpointAttempt) bool {
	return attempt != nil && errors.Is(context.Cause(attempt.ctx), errWALCheckpointYieldedToCycle)
}

// reclaimOwns reports a log whose policy (live) bytes are over the running
// reclaim's threshold: the reclaim owns it and the periodic PASSIVE stands
// aside (wal_reclaim_converge.go). Using policy bytes matches the reclaim
// loop's own admission (walShrinkState), so a physical dead tail whose live
// frames stay under threshold does not keep PASSIVE standing aside while
// reclaim declines to run.
func (l cycleLane) reclaimOwns(walPath string) bool {
	owned, _, _ := l.reclaimOwner(walPath)
	return owned
}

func (l cycleLane) reclaimOwner(walPath string) (owned bool, policyBytes, threshold int64) {
	if l.store == nil {
		return false, 0, 0
	}
	threshold = l.store.walReclaim.cycle.loopThreshold.Load()
	if threshold <= 0 {
		return false, 0, 0
	}
	policyBytes = l.store.walReclaimPolicyBytes(walPath)
	return policyBytes > threshold, policyBytes, threshold
}

// cancelOnEditCycle cancels an in-flight maintenance statement (through
// cancel) when an edit-driven cycle takes the build lane, polling at
// walCheckpointCycleYieldPoll. yielded reports whether it fired; stop ends the
// watch and must be called when the statement returns. Without a predicate it
// watches nothing.
func (s *Store) cancelOnEditCycle(cancel context.CancelFunc) (stop func(), yielded *atomic.Bool) {
	yielded = new(atomic.Bool)
	if !s.hasBuildLanePredicate() {
		return func() {}, yielded
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(walCheckpointCycleYieldPoll)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if s.buildLaneBusy() {
					yielded.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			<-finished
		})
	}, yielded
}
