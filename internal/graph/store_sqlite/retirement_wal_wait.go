package store_sqlite

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

// ErrWarmupWALPressure marks an AwaitWarmupWAL refusal that came from the WAL
// reclaim not reaching its mark in time, not from the caller's context. It is
// transient by construction: the reclaim is blocked by concurrent warm-up
// readers and writers, so a caller may retry the refused work once they are
// gone. An error AwaitWarmupWAL returns carrying it also matches
// context.DeadlineExceeded.
var ErrWarmupWALPressure = errors.New("warmup WAL reclaim did not reach its mark in time")

// Retirement yields to the WAL reclaim.
//
// A retirement sweep commits one bounded chunk after another with no pause
// between them. Each chunk is small, but back to back they leave the WAL
// reclaim no writer-idle moment: its capped backfill runs out of time, it
// defers and backs off, and the log grows (once from 8 KB to 2.6 GB in seven
// minutes of warm-up rebuilds plus retirement). So before each chunk, while
// the log is over the retirement mark, the sweep asks for the reclaim and
// waits — holding no store lock — for the log to come back under the mark, up to
// retirementWALWaitMax (retirementWALWaitEditingMax while a checkout is being
// edited). Then it proceeds regardless: retirement must always finish, so
// the wait delays a chunk and never refuses it.

// Vars, not consts, only so the in-package cases can shorten them;
// production never assigns them.
var (
	retirementWALWaitMax  = 30 * time.Second
	retirementWALWaitPoll = 100 * time.Millisecond
	// retirementWALWaitEditingMax: while a checkout is being edited the sweep
	// waits this long for the log to come under its mark, not
	// retirementWALWaitMax: the edits' own writes keep the log over the mark
	// for the whole burst, and every chunk the sweep adds then is log the
	// edits' reads pay for and a reset has to copy. Retirement can wait for a
	// burst; it must still finish, so the wait ends here too.
	retirementWALWaitEditingMax = 10 * time.Minute
	// retirementWALYieldWait: how long a WithRetirementWALYield caller waits
	// for the log to come under its mark before it stops. Its caller holds
	// the lane or the sweep mutex, so everything queued behind it waits too;
	// the deferred sweep finishes what it leaves. Unpinned waits in a
	// worktree-churn run took a median of 0.4-3 s but up to 28 s, and a log a
	// reader pins does not reset at all.
	retirementWALYieldWait = 2 * time.Second
	// startupWALWaitCap bounds each wait of a WithStartupWALWait caller,
	// however long checkpoints run.
	startupWALWaitCap = 5 * time.Minute
)

// retirementWALMark is the log size at which a retirement chunk waits for the
// reclaim: the reclaim threshold (256 MiB by default), or the ceiling if that
// is lower. It was four times the threshold (1 GiB): a startup sweep slice
// wrote 772 MB of log in 15 s just before an edit burst, and the burst's
// folds were then refused for minutes over their mark.
func retirementWALMark(threshold, ceiling int64) int64 {
	if threshold > 0 && ceiling > 0 {
		return min(ceiling, threshold)
	}
	return ceiling
}

// retirementWALEpisode is one sweep's over-ceiling state: an episode starts
// when a chunk finds the log over the ceiling and ends at the first chunk that
// finds it under; its line is written once.
type retirementWALEpisode struct {
	active  bool
	started time.Time
}

// walReclaimBounds is the reclaim's resolved threshold and ceiling (zero
// when the reclaim is off or not running).
func (s *Store) walReclaimBounds() (threshold, ceiling int64) {
	if s.coreless() {
		return 0, 0
	}
	s.walReclaim.mu.Lock()
	defer s.walReclaim.mu.Unlock()
	return s.walReclaim.stats.ThresholdBytes, s.walReclaim.stats.CeilingBytes
}

type retirementWALYieldKey struct{}

// WithRetirementWALYield marks ctx for a retirement whose caller holds what
// others wait for — the build lane, the sweep mutex. Over the retirement mark
// its chunks wait only retirementWALYieldWait for the reclaim; a log still
// over the mark then stops the pass at the chunk boundary with
// ErrPayloadSweepBudgetExhausted, its fence in place, for the deferred sweep
// to resume. A log a reader pins would otherwise hold that caller for up to
// retirementWALWaitEditingMax per chunk. An announced write stops the pass the
// same way, at once (yieldToEditWriters).
func WithRetirementWALYield(ctx context.Context) context.Context {
	return context.WithValue(ctx, retirementWALYieldKey{}, true)
}

// awaitWALUnderCeiling runs before a retirement chunk. It returns at once
// when the log is under the ceiling (or no ceiling is known), else nudges the
// reclaim and waits up to retirementWALWaitMax for the log to fall under it.
// A timeout or a cancelled context only ends the wait (the caller checks ctx
// itself); only a WithRetirementWALYield caller's timeout is an error.
func (s *Store) awaitWALUnderCeiling(ctx context.Context, generationID int64, episode *retirementWALEpisode) error {
	threshold, ceiling := s.walReclaimBounds()
	ceiling = retirementWALMark(threshold, ceiling)
	if ceiling <= 0 || s.dbPath == "" {
		return nil
	}
	size := s.retirementLogBytes()
	if size < ceiling {
		if episode.active {
			log.Printf("store_sqlite: retirement resumed generation=%d wal_bytes=%d ceiling=%d episode=%s",
				generationID, size, ceiling, time.Since(episode.started).Round(time.Millisecond))
			*episode = retirementWALEpisode{}
		}
		return nil
	}
	if !episode.active {
		*episode = retirementWALEpisode{active: true, started: time.Now()}
		log.Printf("store_sqlite: retirement waiting for the wal reclaim generation=%d wal_bytes=%d ceiling=%d max_wait=%s",
			generationID, size, ceiling, retirementWALWaitMax)
	}
	s.walReclaim.cycle.retirementWaits.Add(1)
	s.RequestWALReclaim()
	yield, _ := ctx.Value(retirementWALYieldKey{}).(bool)
	waitMax := retirementWALWaitMax
	switch {
	case yield:
		waitMax = retirementWALYieldWait
	case s.buildLaneBusy() || s.walCopy.editing(time.Now()):
		waitMax = retirementWALWaitEditingMax
	}
	if err := s.waitForWALReclaim(ctx, waitMax, func() bool { return s.retirementLogBytes() < ceiling }); err != nil && ctx.Err() == nil {
		s.walReclaim.cycle.retirementTimeouts.Add(1)
		if yield {
			return fmt.Errorf("%w: generation %d: wal_bytes=%d still over the retirement mark %d after %s",
				ErrPayloadSweepBudgetExhausted, generationID, s.retirementLogBytes(), ceiling, waitMax)
		}
	}
	return nil
}

// AnnounceRefreshWALWait keeps reclaim serving a blocked producer between
// attempts. It grants no build-lane exemption. Release it when the timer
// expires (even if build admission is closed) or the checkout stops.
func (s *Store) AnnounceRefreshWALWait() func() {
	if s.coreless() {
		return func() {}
	}
	s.warmupWALWaiters.Add(1)
	s.RequestWALReclaim()
	return func() { s.warmupWALWaiters.Add(-1) }
}

// RefreshWALReady checks withdrawal headroom without starting a wait or
// acquiring the writer. Each withdrawal still checks again before writing.
func (s *Store) RefreshWALReady() bool {
	threshold, ceiling := s.walReclaimBounds()
	mark := retirementWALMark(threshold, ceiling)
	if mark <= 0 || s.dbPath == "" {
		return true
	}
	return s.warmupWALReady(walFileSize(s.dbPath+"-wal"), mark, ceiling)
}

// AwaitWarmupWAL guards bounded startup-restage and background generation
// chunks. It holds no store lock while reclaim runs, even if the generation
// keeps its bulk lease. Unlike retirement's best-effort wait, refusal stops
// the next chunk.
// A reset allocation below half the ceiling remains reusable; a logical reset
// alone cannot admit a physical file that has consumed that chunk headroom.
// This early pressure boundary is not an arbitrary-transaction byte quota.
func (s *Store) AwaitWarmupWAL(ctx context.Context) error {
	return s.awaitWarmupWAL(ctx, retirementWALWaitMax)
}

// maxWait bounds only the reclaim wait. A timeout of our own is pressure;
// cancellation of the caller is not, even when both deadlines race.
func (s *Store) awaitWarmupWAL(ctx context.Context, maxWait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	threshold, ceiling := s.walReclaimBounds()
	mark := retirementWALMark(threshold, ceiling)
	if mark <= 0 || s.dbPath == "" {
		return nil
	}
	ready := func() bool {
		return s.warmupWALReady(walFileSize(s.dbPath+"-wal"), mark, ceiling)
	}
	if ready() {
		return nil
	}
	s.warmupWALWaiters.Add(1)
	defer s.warmupWALWaiters.Add(-1)
	if own, _ := ctx.Value(checkoutWithdrawalKey{}).(bool); own {
		s.walReclaim.cycle.withdrawalWaiting.Add(1)
		defer s.walReclaim.cycle.withdrawalWaiting.Add(-1)
	}
	var err error
	if startup := startupWALWaitOf(ctx); startup != nil {
		err = s.waitForStartupWAL(ctx, maxWait, startup.editWaiting, ready)
	} else {
		err = s.waitForWALReclaim(ctx, maxWait, ready)
	}
	if err != nil {
		if ctx.Err() == nil {
			return fmt.Errorf("%w (wal_bytes=%d mark=%d %s): %w",
				ErrWarmupWALPressure, s.retirementLogBytes(), mark, s.walReclaimActivity(), err)
		}
		return ctx.Err()
	}
	return nil
}

// walReclaimActivity says what kept the log over its mark: the attempt that
// runs now and its age, else the last finished one (a reader, an edit burst, a
// busy lane), and the longest-active reader.
func (s *Store) walReclaimActivity() string {
	return fmt.Sprintf("%s reader=%q", s.walReclaimAttemptActivity(), s.walBoundOldestReader(time.Now()))
}

func (s *Store) walReclaimAttemptActivity() string {
	c := &s.backgroundCheckpoint
	c.mu.Lock()
	active := c.active
	c.mu.Unlock()
	if active != nil {
		kind := "checkpoint"
		if active.reclaim {
			kind = "reclaim"
		}
		return fmt.Sprintf("running=%s age=%s", kind, time.Since(active.started).Round(time.Millisecond))
	}
	st := s.WALReclaimStats()
	return fmt.Sprintf("reclaim_last=%s/%s", st.LastOutcome, st.LastReason)
}

func (s *Store) checkpointRunning() bool {
	c := &s.backgroundCheckpoint
	if c.foregroundReserved.Load() {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active != nil
}

type startupWALWaitKey struct{}

type startupWALWait struct{ editWaiting func() bool }

// WithStartupWALWait marks ctx for the AwaitWarmupWAL of a startup reconcile, of
// a checkout's background build or of its commit layer. A refusal there throws
// away the whole reconcile or build, so while a checkpoint runs the wait goes
// on: a slow disk needed 57 s for one copy. Only time in which none runs counts
// towards the usual limit, and startupWALWaitCap bounds the whole.
//
// The reconcile holds its repository's lane meanwhile, and the build holds the
// build lane. An announced edit, or one editWaiting reports queued for that
// lane, therefore ends the wait and lets the caller write its next chunk over
// the mark instead of refusing it.
func WithStartupWALWait(ctx context.Context, editWaiting func() bool) context.Context {
	return context.WithValue(ctx, startupWALWaitKey{}, &startupWALWait{editWaiting: editWaiting})
}

// startupWALWaitOf is what WithStartupWALWait put into ctx, nil without it.
func startupWALWaitOf(ctx context.Context) *startupWALWait {
	wait, _ := ctx.Value(startupWALWaitKey{}).(*startupWALWait)
	return wait
}

func (s *Store) waitForStartupWAL(ctx context.Context, maxIdle time.Duration, editWaiting, ready func() bool) error {
	started := time.Now()
	last, idle := started, time.Duration(0)
	warned := false
	poll := time.NewTicker(retirementWALWaitPoll)
	defer poll.Stop()
	for {
		if ready() || s.foldWriteIntents.Load() > 0 || (editWaiting != nil && editWaiting()) {
			return nil
		}
		if idle >= maxIdle || time.Since(started) >= startupWALWaitCap {
			return context.DeadlineExceeded
		}
		if !warned && time.Since(started) >= maxIdle {
			warned = true
			log.Printf("store_sqlite: WARN background work still waits for the wal reclaim waited=%s max_wait=%s wal_bytes=%d %s",
				time.Since(started).Round(time.Millisecond), startupWALWaitCap, s.retirementLogBytes(), s.walReclaimActivity())
		}
		s.RequestWALReclaim()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
		now := time.Now()
		if !s.checkpointRunning() {
			idle += now.Sub(last)
		}
		last = now
	}
}

// warmupWALReady is shared by producers and the reclaim loop: a valid
// ceiling can require physical headroom before the live WAL reaches its mark.
func (s *Store) warmupWALReady(fileBytes, mark, ceiling int64) bool {
	return mark <= 0 || s.dbPath == "" || (fileBytes <= ceiling/2 && s.retirementLogBytes() < mark)
}

func (s *Store) waitForWALReclaim(ctx context.Context, maxWait time.Duration, ready func() bool) error {
	if ready() {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	s.RequestWALReclaim()
	// A withdrawal may need several resets in one short allowance. Notice
	// completed resets at the writer gate's cadence without nudging reclaim
	// more often or changing long retirement and warmup polls.
	interval := retirementWALWaitPoll
	if maxWait <= withdrawalWaitBudget {
		interval = min(interval, walBoundPoll)
	}
	nextNudge := time.Now().Add(retirementWALWaitPoll)
	poll := time.NewTicker(interval)
	defer poll.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return waitCtx.Err()
		case now := <-poll.C:
			if ready() {
				return nil
			}
			if !now.Before(nextNudge) {
				s.RequestWALReclaim()
				nextNudge = now.Add(retirementWALWaitPoll)
			}
		}
	}
}

// retirementLogBytes is the log as the reclaim measures it: its frames since
// the last reset (a log reset in place keeps its file's size until it is
// shrunk, which the file's size would read as over the mark).
func (s *Store) retirementLogBytes() int64 {
	mark := s.WALWriteMark()
	if !mark.Valid {
		return walFileSize(s.dbPath + "-wal")
	}
	return int64(mark.MxFrame) * (int64(mark.PageSize) + walFrameHeaderBytes)
}

// Retirement yields the write gate to the edit path.
//
// An edit's mutation announces itself (AnnounceWrite) before it waits on
// anything and holds the announcement until it has committed or failed; its
// writes (the receipt's route-withdrawal row, the delta's payload write, the
// publish) are separate transactions. A retirement sweep commits a chunk,
// takes the gate again for the next one, and lands between those
// transactions, so each of them waited for a whole chunk (one measured wait
// 154 ms). At its next chunk boundary the sweep now waits while a mutation is
// announced or a writer is parked on the gate, up to retirementEditYieldMax
// per chunk, then proceeds regardless — retirement must always finish.

// Vars, not consts, only so the in-package cases can change them.
var (
	retirementEditYieldMax  = 5 * time.Second
	retirementEditYieldPoll = time.Millisecond
)

// yieldToEditWriters runs before a retirement chunk, holding no store lock.
//
// A WithRetirementWALYield caller stops instead of waiting: the announced write
// may be a checkout refresh that waits for the lane this caller holds, or for
// the very cycle it runs in. Such a write stays announced until the caller is
// done, so every chunk would wait retirementEditYieldMax in vain, and the pass
// its whole budget, with every other build behind the lane.
func (s *Store) yieldToEditWriters(ctx context.Context) error {
	if s.coreless() || !s.writeWanted() {
		return nil
	}
	s.walReclaim.cycle.retirementEditYields.Add(1)
	if yield, _ := ctx.Value(retirementWALYieldKey{}).(bool); yield {
		return fmt.Errorf("%w: a write is waiting", ErrPayloadSweepBudgetExhausted)
	}
	if !yieldToEditWritersWhile(ctx, s.writeWanted, retirementEditYieldMax) {
		s.walReclaim.cycle.retirementEditYieldTimeouts.Add(1)
	}
	return nil
}

// A checkout's own refresh ticket must not stand down the build it awaits.
// Retirement and private builders therefore share the wait, not the predicate.
func yieldToEditWritersWhile(ctx context.Context, wanted func() bool, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for wanted() && ctx.Err() == nil {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		time.Sleep(min(remaining, retirementEditYieldPoll))
	}
	return true
}
