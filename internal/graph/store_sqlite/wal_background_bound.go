package store_sqlite

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Background writers wait for the WAL reclaim at the write gate.
//
// The log shrinks only at a reset, and a reset needs one instant at which the
// backfill is complete, no reader holds a WAL read mark and no writer
// appends. Writers never checkpoint in their own commit (the writer DSN runs
// at wal_autocheckpoint(0)), so only the background reclaim can produce that
// instant, and it yields to every writer parked on the gate and refuses to
// reset while a bulk connection is pinned. During warm-up and bulk loads the
// resolver, the deferred passes and the cold drains commit back to back, so
// the reclaim's writer-free copy never converges and the log grew to several
// gigabytes before the last resort or the end of the window.
//
// So while no edit is in flight a foreground writer that is about to take the
// gate while the log is at or over walBoundBytes waits first, holding
// nothing, until the reclaim has reset the log. The producers stop, the
// writer-free copy converges on a fixed target, and the reset needs only the
// existing short open-gate hold. The reclaim may reset while those writers
// wait, including inside a bulk window (wal_reclaim.go: a bound attempt).
//
// The bound is checked when a writer takes the write gate, not at every
// commit and not as a byte quota: one gate hold, which may span several
// commits (a resolver pass reindexing in chunks under one hold), commits
// everything it writes past the bound, and so does one transaction larger
// than the bound (a lazy index build, an index seal). On the gortex
// repository the warm-up peak at the 1 GiB bound was 1.09-1.46 GB (median
// 1.12 GB) for that reason.
//
// It never applies to an edit. A caller waits only when all of these hold,
// checked cheapest first so an edit pays a few atomic loads and no I/O:
//
//  1. the bound is installed (an on-disk store whose reclaim loop runs, not
//     closing);
//  2. no announced mutation, no interactive read, no edit cycle on the build
//     lane;
//  3. no other maintenance job holds the maintenance lane;
//  4. the log, read from the wal-index header, is at or over the bound.
//
// An edit that has ended is no reason to let a writer pass: with many
// checkouts there is one in nearly every minute, and the bound was then never
// in force. The copy keeps its own budget for a while after an edit
// (walCopyEditSession); above the bound it runs at full speed either way.
//
// A waiting writer proceeds at the first of: the log was reset or is under
// the reclaim threshold; 2 or 3 stops holding (every waiting writer proceeds
// then); its context ended; or a miss — the reclaim reported a reader that
// outlasted its wait, or walBoundMaxPark elapsed. One line then names what
// blocked it, and for walBoundMissCooldown writers are paced instead
// (paceWALOverBound): the log still grows while a reader pins it, but slowly.
// The bulk window of a first index has rules of its own (first_load_copy.go).

// Vars, not consts, only so the in-package cases can shorten them;
// production never assigns them.
var (
	// walBoundMaxPark bounds one episode of waiting writers (the reclaim's
	// lane budget).
	walBoundMaxPark = walReclaimLaneBudget
	// The emergency brake shares the lane budget, independently of the bound.
	walReclaimBrakeMaxPark = walReclaimLaneBudget
	// walBoundMissCooldown: after a miss writers are paced for this long
	// instead of waiting for a reset.
	walBoundMissCooldown = 30 * time.Second
	// walBoundPaceBytesPerSecond is how fast paced writers may grow the log.
	walBoundPaceBytesPerSecond int64 = 2 << 20
	// walBoundPaceMax bounds the wait of one paced write. A build commits up to
	// about 36 MiB at once, which no wait of a second or two keeps to the pace.
	walBoundPaceMax = walReclaimLaneBudget
	// walBoundPoll is how often a waiting writer rechecks the log and the
	// edit conditions.
	walBoundPoll = 5 * time.Millisecond
	// walBoundWakeEvery re-wakes the reclaim loop while writers wait.
	walBoundWakeEvery = 100 * time.Millisecond
)

// walBoundEnvWarned keeps the invalid-override warning to one line per
// process.
var walBoundEnvWarned atomic.Bool

// walBoundFactor places the bound in multiples of the reclaim threshold: 1 GiB
// with the default threshold, above the pressure mark, below the ceiling, the
// hard cap and the last resort. At twice the threshold (512 MiB) warm-up of
// the gortex repository took 16% longer than without the bound, because every
// episode stops the producers while the remainder is copied and synced; a
// larger bound means half the episodes.
const walBoundFactor int64 = 4

// resolveWALBoundBytes is the bound for a reclaim configuration:
// walBoundFactor x the threshold, or GORTEX_SQLITE_WAL_BOUND_MB, clamped to
// [threshold, ceiling]. 0 (also the result for GORTEX_SQLITE_WAL_BOUND_MB=0)
// installs no bound.
func resolveWALBoundBytes(cfg walReclaimConfig) int64 {
	if cfg.thresholdBytes <= 0 {
		return 0
	}
	bound := walBoundFactor * cfg.thresholdBytes
	if raw := strings.TrimSpace(os.Getenv("GORTEX_SQLITE_WAL_BOUND_MB")); raw != "" {
		mb, err := strconv.ParseInt(raw, 10, 64)
		switch {
		case err != nil || mb < 0:
			if walBoundEnvWarned.CompareAndSwap(false, true) {
				log.Printf("store_sqlite: WARN GORTEX_SQLITE_WAL_BOUND_MB=%q is not a non-negative number of MiB; using the default bound (%d bytes); 0 turns the bound off", raw, max(min(bound, cfg.ceilingBytes), cfg.thresholdBytes))
			}
		case mb == 0:
			return 0
		default:
			bound = min(mb, 1<<22) << 20
		}
	}
	if cfg.ceilingBytes > 0 {
		bound = min(bound, cfg.ceilingBytes)
	}
	return max(bound, cfg.thresholdBytes)
}

// walBoundState is the store's bound: its size, the writers waiting on it
// and its counters.
type walBoundState struct {
	bytes     atomic.Int64 // the installed bound, 0 when none
	threshold atomic.Int64 // the reclaim threshold it was installed with
	waiting   atomic.Int32 // writers waiting now (mirror of count)
	cooldown  atomic.Int64 // unix nanos until which writers are paced after a miss

	parks, resets, misses atomic.Int64
	paced                 atomic.Int64 // acquisitions slowed during a cool-down
	parkWait              durationHistogram
	// logReads counts the wal-index reads admission made (test witness that
	// an edit's acquisition reads nothing).
	logReads atomic.Int64
	brake    walReclaimBrake

	mu      sync.Mutex
	count   int32
	episode *walBoundEpisode
	// waited is how long episodes that an edit ended have waited since the
	// last reset or miss: with an edit every few seconds no single one reaches
	// walBoundMaxPark, and a reader that blocks the reset would go unreported.
	waited time.Duration
	// paceAt and paceFrom: when the last paced writer was admitted, and the
	// log then.
	paceAt   time.Time
	paceFrom WALWriteMark
}

// walBoundEpisode is one stretch of waiting writers, from the first that
// waits to the reset, release or miss that lets them all go.
type walBoundEpisode struct {
	started  time.Time
	released chan struct{}
	ended    bool
}

// installWALBound installs the bound for the running reclaim loop.
func (s *Store) installWALBound(cfg walReclaimConfig) {
	bound := resolveWALBoundBytes(cfg)
	b := &s.walBound
	b.threshold.Store(cfg.thresholdBytes)
	b.bytes.Store(bound)
	if bound <= 0 {
		return
	}
	admit := s.admitWALBound
	s.writeMu.admit.Store(&admit)
}

// uninstallWALBound removes the bound; every waiting writer proceeds.
func (s *Store) uninstallWALBound() {
	if s.coreless() {
		return
	}
	b := &s.walBound
	b.bytes.Store(0)
	s.writeMu.admit.Store(nil)
	b.mu.Lock()
	ep := b.episode
	b.mu.Unlock()
	if ep != nil {
		b.end(ep)
	}
	s.releaseWALReclaimBrake(nil)
}

// A brake episode is immutable once published. Only the current episode can
// close its release channel; replacing it or shutting down releases its waiters.
type walReclaimBrakeEpisode struct {
	deadline            time.Time
	allowEdits          bool
	lastResort          bool
	interactiveOverride bool
	released            chan struct{}
}

type walReclaimBrake struct {
	mu      sync.Mutex // leaf: never held across gate acquisition, I/O, or channel waits
	episode *walReclaimBrakeEpisode
	parks   atomic.Int64
}

func (s *Store) walReclaimBrakeAllowEdits(res *walReclaimResult) bool {
	if res.hardCap {
		return false
	}
	return !res.lastResort || (!res.pressure && s.cycleYieldEnabled()) || !s.hardCapDue(time.Now())
}

// engageWALReclaimBrake parks subsequent foreground acquisitions, not the
// writer already holding the gate. The caller must defer the release.
func (s *Store) engageWALReclaimBrake(allowEdits, lastResort, interactiveOverride bool) func() {
	ep := &walReclaimBrakeEpisode{
		deadline:            time.Now().Add(walReclaimBrakeMaxPark),
		allowEdits:          allowEdits,
		lastResort:          lastResort,
		interactiveOverride: interactiveOverride,
		released:            make(chan struct{}),
	}
	b := &s.walBound.brake
	b.mu.Lock()
	if b.episode != nil {
		close(b.episode.released)
	}
	b.episode = ep
	admit := s.admitWALReclaimBrake
	s.writeMu.emergencyAdmit.Store(&admit)
	b.mu.Unlock()
	return func() { s.releaseWALReclaimBrake(ep) }
}

// A nil episode releases whichever brake is installed, during shutdown.
func (s *Store) releaseWALReclaimBrake(ep *walReclaimBrakeEpisode) {
	b := &s.walBound.brake
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.episode != nil && (ep == nil || b.episode == ep) {
		close(b.episode.released)
		b.episode = nil
		s.writeMu.emergencyAdmit.Store(nil)
	}
}

func (s *Store) walReclaimBrakeBypass(ep *walReclaimBrakeEpisode) bool {
	// A maintenance job holding the lane may need the writer. Check again
	// while parked in case it got the lane after this writer parked.
	if s.maintenanceOtherJobs.Load() > 0 || s.interactiveReadYieldActiveFor(ep.lastResort, ep.interactiveOverride) {
		return true
	}
	// Don't let a leaked edit announcement disable the brake indefinitely.
	return ep.allowEdits && ((s.foldWriteIntents.Load() > 0 && s.editIntentActive()) || s.buildLaneBusy())
}

func (s *Store) admitWALReclaimBrake(ctx context.Context) error {
	b := &s.walBound.brake
	b.mu.Lock()
	ep := b.episode
	b.mu.Unlock()
	if ep == nil || ctx.Err() != nil || s.walReclaimBrakeBypass(ep) {
		return ctx.Err()
	}
	remaining := time.Until(ep.deadline)
	if remaining <= 0 {
		return ctx.Err()
	}
	b.parks.Add(1)
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	poll := time.NewTicker(walBoundPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ep.released:
			return ctx.Err()
		case <-s.stopCheckpoint:
			return ctx.Err()
		case <-timer.C:
			return ctx.Err()
		case <-poll.C:
			if s.walReclaimBrakeBypass(ep) {
				return ctx.Err()
			}
		}
	}
}

// walBoundEditInFlight reports an announced mutation, an interactive read or
// an edit cycle on the build lane. Atomic loads first; the lane predicate only
// when nothing is announced.
func (s *Store) walBoundEditInFlight() bool {
	return s.writeIntents.Load() > 0 || s.walReclaim.interactive.active.Load() > 0 || s.buildLaneBusy()
}

// walBoundQuiet reports conditions 2 and 3: no edit in flight, no other
// maintenance job.
func (s *Store) walBoundQuiet() bool {
	return s.maintenanceOtherJobs.Load() == 0 && !s.walBoundEditInFlight()
}

// walBoundAttempt reports a reclaim attempt that serves waiting writers.
func (s *Store) walBoundAttempt() bool {
	if s.coreless() || s.walBound.bytes.Load() <= 0 || s.walBound.waiting.Load() <= 0 {
		return false
	}
	return !s.walBoundEditInFlight()
}

func walMarkBytes(mark WALWriteMark) int64 {
	return int64(mark.MxFrame) * (int64(mark.PageSize) + walFrameHeaderBytes)
}

// admitWALBound is the write gate's admission hook.
func (s *Store) admitWALBound(ctx context.Context) error {
	b := &s.walBound
	limit := b.bytes.Load()
	if limit <= 0 {
		return nil
	}
	if s.writeIntents.Load() > 0 || s.walReclaim.interactive.active.Load() > 0 {
		return nil
	}
	// The reserved bulk durability TRUNCATE refuses the reclaim a park waits
	// for and is itself the reset: parking it would only run out the park
	// cap, record a miss and switch the bound off for its cool-down. Other
	// writers still park; the TRUNCATE's reset releases them.
	if durabilityCheckpointContext(ctx) {
		return nil
	}
	if !s.walBoundQuiet() {
		return nil
	}
	b.logReads.Add(1)
	mark := s.WALWriteMark()
	if !mark.Valid || walMarkBytes(mark) < limit {
		return nil
	}
	cooling := false
	if until := b.cooldown.Load(); until != 0 {
		cooling = time.Now().UnixNano() < until
	}
	if s.firstLoadWindowOpen() {
		if cooling || (s.firstLoadCopy.owned.Load() && !s.firstLoadCopyBlocked(time.Now())) {
			return nil
		}
		return s.waitForWALBound(ctx, mark)
	}
	if cooling {
		return s.paceWALOverBound(ctx, mark)
	}
	return s.waitForWALBound(ctx, mark)
}

// paceWALOverBound makes the next write wait until the log's growth since the
// last paced write fits walBoundPaceBytesPerSecond. It holds nothing and ends
// at once for an edit, a reset, shutdown or the end of ctx.
func (s *Store) paceWALOverBound(ctx context.Context, mark WALWriteMark) error {
	b := &s.walBound
	now := time.Now()
	b.mu.Lock()
	due := now
	if !b.paceAt.IsZero() && b.paceFrom.Salt == mark.Salt {
		grown := max(walMarkBytes(mark)-walMarkBytes(b.paceFrom), 0)
		due = b.paceAt.Add(time.Duration(float64(grown) / float64(walBoundPaceBytesPerSecond) * float64(time.Second)))
	}
	due = now.Add(min(due.Sub(now), walBoundPaceMax))
	b.paceAt, b.paceFrom = now, mark
	if due.After(now) {
		b.paceAt = due
	}
	b.mu.Unlock()
	if !due.After(now) {
		return nil
	}
	b.paced.Add(1)
	poll := time.NewTicker(walBoundPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case at := <-poll.C:
			if !at.Before(due) || b.bytes.Load() <= 0 || !s.walBoundQuiet() {
				return nil
			}
			if m := s.WALWriteMark(); !m.Valid || m.Salt != mark.Salt {
				return nil
			}
		}
	}
}

// join enters the current episode (or starts one); nil during a cool-down.
func (b *walBoundState) join(now time.Time) *walBoundEpisode {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until := b.cooldown.Load(); until != 0 && now.UnixNano() < until {
		return nil
	}
	if b.episode == nil {
		b.episode = &walBoundEpisode{started: now.Add(-b.waited), released: make(chan struct{})}
	}
	b.count++
	b.waiting.Store(b.count)
	return b.episode
}

// leave ends one writer's wait; the last to leave closes its episode.
func (b *walBoundState) leave(ep *walBoundEpisode) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.count--
	b.waiting.Store(b.count)
	if b.count == 0 && b.episode == ep && !ep.ended {
		ep.ended = true
		close(ep.released)
		b.episode = nil
	}
}

func (b *walBoundState) setWaited(d time.Duration) {
	b.mu.Lock()
	b.waited = d
	b.mu.Unlock()
}

// end releases every writer of ep. It reports whether this call ended it.
func (b *walBoundState) end(ep *walBoundEpisode) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ep == nil || ep.ended {
		return false
	}
	ep.ended = true
	close(ep.released)
	if b.episode == ep {
		b.episode = nil
	}
	return true
}

// waitForWALBound waits, holding nothing, until the reclaim resets the log,
// an edit arrives, ctx ends or the episode misses.
func (s *Store) waitForWALBound(ctx context.Context, at WALWriteMark) error {
	b := &s.walBound
	started := time.Now()
	ep := b.join(started)
	if ep == nil {
		return nil
	}
	b.parks.Add(1)
	defer func() {
		b.parkWait.observe(time.Since(started))
		b.leave(ep)
	}()
	s.wakeWALReclaimForBound()
	poll := time.NewTicker(walBoundPoll)
	defer poll.Stop()
	lastWake := started
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ep.released:
			return nil
		case <-poll.C:
		}
		now := time.Now()
		if b.bytes.Load() <= 0 {
			return nil
		}
		if !s.walBoundQuiet() {
			// An edit arrived, or another maintenance job. A waiting writer
			// may hold what it needs, so every one proceeds.
			if b.end(ep) {
				b.setWaited(now.Sub(ep.started))
			}
			return nil
		}
		mark := s.WALWriteMark()
		if !mark.Valid || mark.Salt != at.Salt || walMarkBytes(mark) < b.threshold.Load() {
			return nil
		}
		if s.firstLoadCopy.owned.Load() && s.firstLoadWindowOpen() && !s.firstLoadCopyBlocked(now) {
			return nil // the loader's next copy gets through
		}
		if now.Sub(ep.started) >= walBoundMaxPark {
			s.walBoundMiss(ep, "park_cap", s.walBoundOldestReader(now))
			return nil
		}
		if now.Sub(lastWake) >= walBoundWakeEvery {
			s.wakeWALReclaimForBound()
			lastWake = now
		}
	}
}

// walBoundOldestReader names the longest-active pool reader, the usual
// reason a reset could not happen within the park cap ("" when none).
func (s *Store) walBoundOldestReader(now time.Time) string {
	reader, ok := s.readGate.oldestOlderThan(math.MaxUint64, now)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%s (age %s)", reader.Label, reader.Age.Round(time.Millisecond))
}

// wakeWALReclaimForBound asks the loop for an attempt now. It does not go
// through RequestWALReclaim: a request opens the pressure window, which
// would change the reclaim's policy inside an edit session that starts just
// after warm-up.
func (s *Store) wakeWALReclaimForBound() {
	s.walReclaimNudged.Store(true)
	if wake := s.walReclaimWake.Load(); wake != nil {
		select {
		case *wake <- struct{}{}:
		default:
		}
	}
}

// walBoundMiss ends ep for a miss: every waiting writer proceeds, writers are
// paced for walBoundMissCooldown, and one line says why.
func (s *Store) walBoundMiss(ep *walBoundEpisode, cause, blocker string) {
	b := &s.walBound
	b.mu.Lock()
	if ep == nil || ep.ended {
		b.mu.Unlock()
		return
	}
	// The cool-down starts before the episode ends, under the same lock join
	// takes, so no writer can start a new episode in between.
	b.cooldown.Store(time.Now().Add(walBoundMissCooldown).UnixNano())
	parked := b.count
	b.waited = 0
	ep.ended = true
	close(ep.released)
	if b.episode == ep {
		b.episode = nil
	}
	b.mu.Unlock()
	b.misses.Add(1)
	st := s.WALReclaimStats()
	log.Printf("store_sqlite: wal bound missed cause=%s parked=%d waited=%s wal_bytes=%d bound=%d reclaim_last=%s/%s blocker=%q cooldown=%s",
		cause, parked, time.Since(ep.started).Round(time.Millisecond), s.retirementLogBytes(), b.bytes.Load(),
		st.LastOutcome, st.LastReason, blocker, walBoundMissCooldown)
}

// noteWALBoundAttempt hands a bound attempt's outcome to the waiting
// writers: a reset lets them go, a reader that outlasted the attempt's wait
// is a miss.
func (s *Store) noteWALBoundAttempt(res walReclaimResult) {
	b := &s.walBound
	b.mu.Lock()
	ep := b.episode
	b.mu.Unlock()
	switch {
	case res.outcome == walReclaimReset:
		b.resets.Add(1)
		b.setWaited(0)
		if ep != nil {
			b.end(ep)
		}
	case res.hasBlocker && ep != nil && s.walBoundAttempt():
		// Only while the attempt's conditions still hold: an edit that cut
		// the attempt short releases the writers itself and is no miss.
		s.walBoundMiss(ep, "reader", fmt.Sprintf("%s (age %s)", res.blocker.Label, res.blocker.Age.Round(time.Millisecond)))
	}
}
