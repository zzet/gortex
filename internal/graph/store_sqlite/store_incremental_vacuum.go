package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// FreelistSample is a past observation of reusable main-file pages, not WAL
// space, a live count, or a promise to return bytes to the filesystem.
type FreelistSample struct {
	Bytes           int64 `json:"bytes"`
	SampledAtUnixMS int64 `json:"sampled_at_unix_ms"`
}

func (s *Store) noteFreelist(bytes int64) {
	s.freelistSample.Store(&FreelistSample{Bytes: bytes, SampledAtUnixMS: time.Now().UnixMilli()})
}

// CachedFreelist returns the immutable last sample, nil before the first.
func (s *Store) CachedFreelist() *FreelistSample {
	if s.coreless() {
		return nil
	}
	return s.freelistSample.Load()
}

// Incremental space reclamation.
//
// Retiring a generation deletes its rows, and SQLite puts the freed pages on
// its freelist. With auto_vacuum=NONE nothing short of a full VACUUM returns
// them to the filesystem, and a full VACUUM copies the whole database into a
// temporary file: on a 46 GiB store that needs more free disk than the volume
// has, so the store can never compact itself again.
//
// A store whose page 1 says auto_vacuum=INCREMENTAL (every fresh or rebuilt
// file-backed store, and every legacy store after its next VACUUM) can instead
// run PRAGMA incremental_vacuum(N): it moves up to N pages from the end of the
// file into freelist slots and commits a smaller page count. Once a checkpoint
// backfills that commit, SQLite truncates the main file in place. No
// temporary copy, and each slice holds the writer only briefly.
//
// The methods here are the store's half: one bounded slice
// (IncrementalVacuumSliceContext), the end-of-pass Windows truncation
// (TruncateReclaimedFileContext), and the end-of-pass WAL drain request
// (ScheduleWALDrainIfOver). The policy (when to start, how many slices, how
// long to pause between them) lives with the daemon.
//
// Every entry runs through the maintenance lane as a pre-emptible job, so a
// TRUNCATE checkpoint, VACUUM or WAL reclaim cancels it at once. It also gives
// way to interactive work: it refuses to start while an edit, a build or a
// bulk window wants the writer, waits for the writer only briefly and as
// background demand (never as a foreground waiter that would make the WAL
// reclaim yield), and cancels its statement when an edit cycle takes the
// build lane. Each sub-step's context derives from the lane's run context, so
// a pre-emption ends whatever step is in flight.

const (
	// defaultIncrementalVacuumSlicePages is the slice used when the caller
	// passes none: 4 MiB at 4 KiB pages, a short writer hold.
	defaultIncrementalVacuumSlicePages = 1024

	// autoVacuumIncremental is PRAGMA auto_vacuum's INCREMENTAL value.
	autoVacuumIncremental = 2
)

// incrementalVacuumBeforeSliceLock is a test seam that runs after the WAL
// budget step and before a slice takes the writer: where a foreground commit
// can still grow the log. Nil in production.
var incrementalVacuumBeforeSliceLock func()

// incrementalVacuumTruncateCheckpoint runs the final PASSIVE checkpoint in
// truncateReclaimedFile. Overridden only by tests to simulate SQLite's
// winTruncate swallowing ERROR_USER_MAPPED_FILE (checkpoint reports success
// while the physical file size stays unchanged) on every OS.
var incrementalVacuumTruncateCheckpoint = checkpointWALOnceOn

// incrementalVacuumWALBudgetBytes is the log size above which a slice first
// drains the WAL instead of adding frames to it: every moved page is written to
// the WAL, and a reader pinning an old snapshot would otherwise let a long pass
// grow the log without bound. A var only so tests can lower it.
var incrementalVacuumWALBudgetBytes int64 = 64 << 20

// reclaimReadPool is the pool reclamation reads through: the background
// readers, so a probe never queues behind interactive requests, and every
// read is bounded by its caller's context so shutdown never waits on a busy
// pool.
func (s *Store) reclaimReadPool() *sql.DB {
	if s.backgroundDB != nil {
		return s.backgroundDB
	}
	return s.db
}

// AutoVacuumModeContext reports PRAGMA auto_vacuum for the main database:
// 0 NONE, 1 FULL, 2 INCREMENTAL. It reads on the background pool and stops
// when ctx ends.
func (s *Store) AutoVacuumModeContext(ctx context.Context) (int, error) {
	if ctx == nil {
		return 0, errors.New("store_sqlite: auto_vacuum mode: nil context")
	}
	return s.autoVacuumModeContext(ctx)
}

// autoVacuumModeContext is AutoVacuumModeContext. A read transaction is opened
// first so a pooled connection re-reads page 1 after a VACUUM on another
// connection changed the mode.
func (s *Store) autoVacuumModeContext(ctx context.Context) (int, error) {
	if s == nil || s.coreless() || s.db == nil {
		return 0, errMaintenanceNoCore
	}
	conn, err := s.reclaimReadPool().Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	var one int
	if err := conn.QueryRowContext(ctx, `SELECT 1 FROM sqlite_schema LIMIT 1`).Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var mode int
	if err := conn.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return 0, err
	}
	return mode, nil
}

// AutoVacuumMode reports the store's PRAGMA auto_vacuum (0 NONE, 1 FULL,
// 2 INCREMENTAL), or 0 when it cannot be read within a few seconds.
func (s *Store) AutoVacuumMode() int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mode, err := s.autoVacuumModeContext(ctx)
	if err != nil {
		return 0
	}
	return mode
}

// CompactPageStatsContext reads page_size, page_count and freelist_count on
// the background pool, bounded by ctx. Unlike CompactStats it reports a failed
// read instead of zeros, so a caller can tell "nothing to reclaim" from
// "could not tell" and retry.
func (s *Store) CompactPageStatsContext(ctx context.Context) (pageSize, totalPages, freePages int64, err error) {
	if ctx == nil {
		return 0, 0, 0, errors.New("store_sqlite: compact stats: nil context")
	}
	if s == nil || s.coreless() || s.db == nil {
		return 0, 0, 0, errMaintenanceNoCore
	}
	conn, err := s.reclaimReadPool().Conn(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	defer conn.Close()
	pageSize, totalPages, freePages, err = pageCounts(ctx, conn)
	if err == nil {
		s.noteFreelist(freePages * pageSize)
	}
	return pageSize, totalPages, freePages, err
}

// CompactStatsContext is CompactStats on the background pool, bounded by ctx:
// freeBytes is the freelist and totalBytes the main file's page count, in
// bytes. Unlike CompactStats it reports a failed read instead of zeros, so a
// caller can tell "nothing to reclaim" from "could not tell" and retry.
func (s *Store) CompactStatsContext(ctx context.Context) (freeBytes, totalBytes int64, err error) {
	pageSize, totalPages, freePages, err := s.CompactPageStatsContext(ctx)
	if err != nil {
		return 0, 0, err
	}
	return freePages * pageSize, totalPages * pageSize, nil
}

// ForegroundWriteActivity reports whether an announced foreground write is
// active and the latest instant store-level foreground write activity was
// observed. Lock-free so daemon quiet-window checks add zero hot-path cost.
func (s *Store) ForegroundWriteActivity() (active bool, last time.Time) {
	if s == nil || s.coreless() {
		return false, time.Time{}
	}
	if nanos := s.walCopy.lastBusy.Load(); nanos != 0 {
		last = time.Unix(0, nanos)
	}
	return s.editIntentActive(), last
}

// incrementalVacuumUnsupported reports a store with no separate file-backed
// writer: in-memory stores and pathless handles have nothing to truncate.
func (s *Store) incrementalVacuumUnsupported() bool {
	return s.dbPath == "" || isMemoryPath(s.dbPath) || s.db == s.writerDB
}

// ScheduleWALDrainIfOver asks for the bounded follow-up WAL drain when the log
// is larger than thresholdBytes. A log the reclaim owns (an in-place shrink
// pending, a kept journal limit, or a size from which the reclaim resets in
// place) is handed to the reclaim instead: the drain's whole-file TRUNCATE
// must never be given a multi-GiB log. A reclamation pass calls it once, at
// its end, never per slice: a drain is a priority job and would pre-empt the
// next slice.
func (s *Store) ScheduleWALDrainIfOver(boundary string, thresholdBytes int64) {
	if s == nil || s.coreless() || s.incrementalVacuumUnsupported() {
		return
	}
	walBytes := s.observedWALFileSize(s.dbPath + "-wal")
	if walBytes <= 0 || walBytes <= thresholdBytes {
		return
	}
	if s.walShrinkPending.Load() || s.walLimitKept.Load() != nil || walBytes >= walShrinkInPlaceBytes {
		s.wakeWALReclaimForBound()
		return
	}
	s.scheduleWALDrain(boundary)
}

// incrementalVacuumBusy wraps a refusal as the lane's deferral.
func incrementalVacuumBusy(reason string) error {
	return fmt.Errorf("%w: %s: %s", ErrMaintenanceBusy, maintenanceIncrementalVacuum, reason)
}

// classifyIncrementalVacuumErr turns a sub-step's error into what the caller
// sees: the caller's own cancellation as itself; a yield, a pre-emption, a
// budget expiry or SQLite contention as a deferral; anything else as-is.
func classifyIncrementalVacuumErr(ctx, runCtx context.Context, yielded bool, step string, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if yielded || runCtx.Err() != nil || isSQLiteBusyErr(err) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %s: %s: %w", ErrMaintenanceBusy, maintenanceIncrementalVacuum, step, err)
	}
	return err
}

// IncrementalVacuumWALOverBudget reports whether the WAL is currently owned by
// the WAL reclaimer or exceeds incrementalVacuumWALBudgetBytes. Read-only: it
// performs no checkpoint I/O and does not wake the WAL reclaimer, so pending
// daemon turns can defer before entering the maintenance lane.
func (s *Store) IncrementalVacuumWALOverBudget() bool {
	if s == nil || s.coreless() || s.incrementalVacuumUnsupported() {
		return false
	}
	walPath := s.dbPath + "-wal"
	if s.walOwnedByReclaim(walPath) {
		return true
	}
	return max(s.retirementLogBytes(), s.observedWALFileSize(walPath)) > incrementalVacuumWALBudgetBytes
}

// cancelOnInteractiveDemand cancels an in-flight maintenance step when
// foreground write demand arrives (AnnounceWrite or a foreground waiter on
// writeMu) or an edit-driven cycle takes the build lane, polling at
// walCheckpointCycleYieldPoll. yielded reports whether it fired; stop ends the
// watch and must be called when the step returns.
func (s *Store) cancelOnInteractiveDemand(cancel context.CancelFunc) (stop func(), yielded *atomic.Bool) {
	yielded = new(atomic.Bool)
	if s.writeWanted() || s.buildLaneBusy() {
		yielded.Store(true)
		cancel()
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
				if s.writeWanted() || s.buildLaneBusy() {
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

// boundedStep runs fn under a context derived from runCtx, limited to timeout
// and cancelled when foreground write demand or an edit cycle arrives. It
// reports whether the interactive-demand watch fired.
func (s *Store) boundedStep(runCtx context.Context, timeout time.Duration, fn func(context.Context) error) (yielded bool, err error) {
	stepCtx, cancel := context.WithTimeout(runCtx, timeout)
	stopWatch, fired := s.cancelOnInteractiveDemand(cancel)
	err = fn(stepCtx)
	stopWatch()
	cancel()
	return fired.Load(), err
}

// lockWriterForReclaim takes writeMu as background demand, waiting at most
// walReclaimWriterWait. It returns the caller's cancellation as itself and any
// other failure to get the writer as a deferral.
func (s *Store) lockWriterForReclaim(ctx, runCtx context.Context) error {
	_, err := s.boundedStep(runCtx, walReclaimWriterWait, func(lockCtx context.Context) error {
		return s.writeMu.lockContext(lockCtx, false)
	})
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("%w: %s: write gate: %w", ErrMaintenanceBusy, maintenanceIncrementalVacuum, err)
}

// writerContendedLocked reports work that must not wait behind a slice. The
// caller holds writeMu.
func (s *Store) writerContendedLocked() bool {
	return s.bulkConn != nil || s.writeWanted() || s.buildLaneBusy()
}

// walOwnedByReclaim reports a log the WAL reclaim must handle: an in-place
// shrink pending, a kept journal limit, or a size it resets in place.
func (s *Store) walOwnedByReclaim(walPath string) bool {
	return s.walShrinkPending.Load() || s.walLimitKept.Load() != nil ||
		s.observedWALFileSize(walPath) >= walShrinkInPlaceBytes
}

// passiveBackfill runs one writer-free PASSIVE checkpoint on a transient
// checkpoint connection, closed before it returns.
func (s *Store) passiveBackfill(runCtx context.Context) (walCheckpointResult, bool, error) {
	ckpt, err := openWALReclaimCheckpointDB(s.dbPath)
	if err != nil {
		return walCheckpointResult{}, false, fmt.Errorf("open checkpoint db: %w", err)
	}
	var result walCheckpointResult
	yielded, err := s.boundedStep(runCtx, walCheckpointTimeout, func(passiveCtx context.Context) error {
		var err error
		result, err = checkpointWALOnceOn(passiveCtx, ckpt, "PASSIVE")
		return err
	})
	_ = ckpt.Close()
	return result, yielded, err
}

// IncrementalVacuumSliceResult is the exact page-level accounting of one
// committed PRAGMA incremental_vacuum slice.
type IncrementalVacuumSliceResult struct {
	PageSize           int64
	BeforeTotalPages   int64
	BeforeFreePages    int64
	AfterTotalPages    int64
	AfterFreePages     int64
	ReclaimedBytes     int64
	RemainingFreeBytes int64
}

// IncrementalVacuumSliceContext moves at most maxPages pages (a default slice
// when maxPages <= 0) from the end of the file into freelist slots, commits
// the smaller page count and backfills it, so the main file shrinks in place.
// It reports the bytes the commit removed from the file and the freelist bytes
// still left. A store that is not file-backed or not in INCREMENTAL mode does
// nothing and reports zeros.
//
// ErrMaintenanceBusy is a deferral: the store was busy, interactive work
// wanted the writer, the WAL was over its budget and could not be drained
// yet, or a priority maintenance job pre-empted the slice. Nothing was lost,
// and the next call continues from whatever freelist is left.
func (s *Store) IncrementalVacuumSliceContext(ctx context.Context, maxPages int) (reclaimedBytes int64, remainingFreeBytes int64, err error) {
	res, err := s.IncrementalVacuumSliceDetailContext(ctx, maxPages, 0, true)
	if err != nil {
		return 0, 0, err
	}
	return res.ReclaimedBytes, res.RemainingFreeBytes, nil
}

// IncrementalVacuumSliceDetailContext is IncrementalVacuumSliceContext with
// exact before/after page accounting, an optional writer-locked freelist floor
// (when minFreeBytes > 0 and the freelist has already dropped to or below
// minFreeBytes under writeMu, the slice returns without running
// PRAGMA incremental_vacuum), and control over whether an over-budget WAL may
// be reset by this call (true for boot/drain; false for pending backlog turns,
// which defer with ErrMaintenanceBusy instead of running WAL resets).
func (s *Store) IncrementalVacuumSliceDetailContext(ctx context.Context, maxPages int, minFreeBytes int64, allowWALReset bool) (IncrementalVacuumSliceResult, error) {
	if ctx == nil {
		return IncrementalVacuumSliceResult{}, errors.New("store_sqlite: incremental vacuum: nil context")
	}
	if err := ctx.Err(); err != nil {
		return IncrementalVacuumSliceResult{}, err
	}
	if s == nil || s.coreless() {
		return IncrementalVacuumSliceResult{}, errMaintenanceNoCore
	}
	if s.incrementalVacuumUnsupported() {
		return IncrementalVacuumSliceResult{}, nil
	}
	mode, err := s.autoVacuumModeContext(ctx)
	if err != nil {
		return IncrementalVacuumSliceResult{}, err
	}
	if mode != autoVacuumIncremental {
		return IncrementalVacuumSliceResult{}, nil
	}
	if maxPages <= 0 {
		maxPages = defaultIncrementalVacuumSlicePages
	}
	var res IncrementalVacuumSliceResult
	err = s.runMaintenance(ctx, maintenanceIncrementalVacuum, true, func(runCtx context.Context) error {
		if s.bulkWindowOpen.Load() || s.writeWanted() || s.buildLaneBusy() {
			return incrementalVacuumBusy("interactive demand active")
		}
		if allowWALReset {
			if err := s.boundIncrementalVacuumWAL(ctx, runCtx); err != nil {
				return err
			}
		} else if s.IncrementalVacuumWALOverBudget() {
			return incrementalVacuumBusy("wal budget exceeded")
		}
		var sliceErr error
		res, sliceErr = s.incrementalVacuumSlice(ctx, runCtx, maxPages, minFreeBytes, allowWALReset)
		if sliceErr != nil {
			return sliceErr
		}
		// Backfill the commit that carries the smaller page count: a full
		// PASSIVE truncates the main file to it (on Windows only once no
		// connection maps the file; see TruncateReclaimedFileContext). A
		// failure here loses nothing: the next checkpoint backfills it.
		if res.ReclaimedBytes > 0 && runCtx.Err() == nil && !s.writeWanted() && !s.buildLaneBusy() {
			_, _, _ = s.passiveBackfill(runCtx)
		}
		return nil
	})
	if err != nil {
		return IncrementalVacuumSliceResult{}, err
	}
	return res, nil
}

// boundIncrementalVacuumWAL keeps a slice from adding frames to a log over
// incrementalVacuumWALBudgetBytes: it backfills without the writer, then
// resets the log under a briefly held writer (PASSIVE never resets mxFrame,
// and the reclaim leaves logs below its threshold alone, so without the reset a
// log between the budget and that threshold would defer every slice forever).
// A log the reclaim owns is handed to it.
func (s *Store) boundIncrementalVacuumWAL(ctx, runCtx context.Context) error {
	if s.walShrinkPending.Load() || s.walLimitKept.Load() != nil {
		s.wakeWALReclaimForBound()
		return incrementalVacuumBusy("wal shrink pending")
	}
	walPath := s.dbPath + "-wal"
	walBytes := max(s.retirementLogBytes(), s.observedWALFileSize(walPath))
	if walBytes <= incrementalVacuumWALBudgetBytes {
		return nil
	}
	passiveRes, _, passiveErr := s.passiveBackfill(runCtx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if passiveErr != nil || passiveRes.incomplete() {
		s.wakeWALReclaimForBound()
		if passiveErr != nil && !isSQLiteBusyErr(passiveErr) && runCtx.Err() == nil &&
			!errors.Is(passiveErr, context.DeadlineExceeded) && !errors.Is(passiveErr, context.Canceled) {
			return fmt.Errorf("%w: %s: wal budget exceeded: %w", ErrMaintenanceBusy, maintenanceIncrementalVacuum, passiveErr)
		}
		return incrementalVacuumBusy("wal budget exceeded")
	}
	if s.observedWALFileSize(walPath) >= walShrinkInPlaceBytes && s.walReclaimWake.Load() == nil {
		// resetWALForReclaim would take the in-place path and lift the
		// writer's journal_size_limit, and with no reclaim loop running
		// nothing would ever shrink the log and restore the limit.
		return incrementalVacuumBusy("wal above shrink threshold with reclaim disabled")
	}
	if err := s.lockWriterForReclaim(ctx, runCtx); err != nil {
		return err
	}
	var (
		resetRes walCheckpointResult
		resetErr error
		refusal  error
		handOff  bool
	)
	func() {
		defer s.writeMu.Unlock()
		if s.writerContendedLocked() {
			refusal = incrementalVacuumBusy("writer wanted")
			return
		}
		// Re-checked under the writer: a reclaim outside the lane may have
		// started a shrink, or a writer may have pushed the log past the
		// in-place threshold, while this step waited.
		if s.walShrinkPending.Load() || s.walLimitKept.Load() != nil {
			handOff = true
			refusal = incrementalVacuumBusy("wal shrink pending")
			return
		}
		if s.observedWALFileSize(walPath) >= walShrinkInPlaceBytes && s.walReclaimWake.Load() == nil {
			refusal = incrementalVacuumBusy("wal above shrink threshold with reclaim disabled")
			return
		}
		_, resetErr = s.boundedStep(runCtx, walResidueTruncateBudget, func(resetCtx context.Context) error {
			var err error
			resetRes, err = s.resetWALForReclaim(resetCtx)
			return err
		})
	}()
	if handOff {
		s.wakeWALReclaimForBound()
	}
	if refusal != nil {
		return refusal
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.walShrinkPending.Load() {
		// The reset took the in-place path: the reclaim shrinks the file.
		s.wakeWALReclaimForBound()
		return incrementalVacuumBusy("wal shrink pending")
	}
	if resetErr != nil || resetRes.incomplete() || s.retirementLogBytes() > incrementalVacuumWALBudgetBytes {
		s.wakeWALReclaimForBound()
		return incrementalVacuumBusy("wal budget exceeded")
	}
	return nil
}

// incrementalVacuumSlice runs the slice's statement on the writer connection
// under a briefly acquired writeMu.
func (s *Store) incrementalVacuumSlice(ctx, runCtx context.Context, maxPages int, minFreeBytes int64, allowWALReset bool) (IncrementalVacuumSliceResult, error) {
	if hook := incrementalVacuumBeforeSliceLock; hook != nil {
		hook()
	}
	if err := s.lockWriterForReclaim(ctx, runCtx); err != nil {
		return IncrementalVacuumSliceResult{}, err
	}
	defer s.writeMu.Unlock()
	if s.bulkConn != nil {
		return IncrementalVacuumSliceResult{}, incrementalVacuumBusy("bulk writer pinned")
	}
	if s.writeWanted() || s.buildLaneBusy() {
		return IncrementalVacuumSliceResult{}, incrementalVacuumBusy("writer wanted")
	}
	// The budget step ran before the writer was held, so an ordinary commit
	// may have grown the log since. Decide again on the live log, under the
	// writer, before this slice adds frames to it.
	walPath := s.dbPath + "-wal"
	if s.walOwnedByReclaim(walPath) {
		if allowWALReset {
			s.wakeWALReclaimForBound()
		}
		return IncrementalVacuumSliceResult{}, incrementalVacuumBusy("wal owned by reclaim")
	}
	if max(s.retirementLogBytes(), s.observedWALFileSize(walPath)) > incrementalVacuumWALBudgetBytes {
		return IncrementalVacuumSliceResult{}, incrementalVacuumBusy("wal budget exceeded")
	}
	conn, err := s.writerDB.Conn(runCtx)
	if err != nil {
		return IncrementalVacuumSliceResult{}, classifyIncrementalVacuumErr(ctx, runCtx, false, "writer connection", err)
	}
	defer conn.Close()
	pageSize, beforeTotalPages, beforeFreePages, err := pageCounts(runCtx, conn)
	if err != nil {
		return IncrementalVacuumSliceResult{}, classifyIncrementalVacuumErr(ctx, runCtx, false, "page counts", err)
	}
	if beforeFreePages == 0 || (minFreeBytes > 0 && beforeFreePages*pageSize <= minFreeBytes) {
		s.noteFreelist(beforeFreePages * pageSize)
		return IncrementalVacuumSliceResult{
			PageSize:           pageSize,
			BeforeTotalPages:   beforeTotalPages,
			BeforeFreePages:    beforeFreePages,
			AfterTotalPages:    beforeTotalPages,
			AfterFreePages:     beforeFreePages,
			ReclaimedBytes:     0,
			RemainingFreeBytes: beforeFreePages * pageSize,
		}, nil
	}
	stmtCtx, cancelStmt := context.WithCancel(runCtx)
	stopWatch, yielded := s.cancelOnInteractiveDemand(cancelStmt)
	_, execErr := conn.ExecContext(stmtCtx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, maxPages))
	stopWatch()
	cancelStmt()
	if execErr != nil {
		if ctx.Err() == nil && (runCtx.Err() != nil || yielded.Load() || isSQLiteBusyErr(execErr)) {
			return IncrementalVacuumSliceResult{}, fmt.Errorf("%w: %s: preempted or yielded: %w", ErrMaintenanceBusy, maintenanceIncrementalVacuum, execErr)
		}
		return IncrementalVacuumSliceResult{}, execErr
	}
	// The slice committed. Read the result on a budget of its own, so a
	// pre-emption landing right now cannot discard what it reclaimed.
	statsCtx, cancelStats := context.WithTimeout(context.Background(), time.Second)
	defer cancelStats()
	_, afterTotalPages, afterFreePages, err := pageCounts(statsCtx, conn)
	if err != nil {
		return IncrementalVacuumSliceResult{}, err
	}
	s.noteFreelist(afterFreePages * pageSize)
	return IncrementalVacuumSliceResult{
		PageSize:           pageSize,
		BeforeTotalPages:   beforeTotalPages,
		BeforeFreePages:    beforeFreePages,
		AfterTotalPages:    afterTotalPages,
		AfterFreePages:     afterFreePages,
		ReclaimedBytes:     max(0, (beforeTotalPages-afterTotalPages)*pageSize),
		RemainingFreeBytes: afterFreePages * pageSize,
	}, nil
}

// pageCounts reads page_size, page_count and freelist_count on one connection.
func pageCounts(ctx context.Context, conn *sql.Conn) (pageSize, pageCount, freePages int64, err error) {
	if err = conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, 0, 0, err
	}
	if err = conn.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount); err != nil {
		return 0, 0, 0, err
	}
	if err = conn.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freePages); err != nil {
		return 0, 0, 0, err
	}
	return pageSize, pageCount, freePages, nil
}

// logicalSizeContext reads page_count × page_size on one reader connection,
// returned to the pool before it returns.
func (s *Store) logicalSizeContext(ctx context.Context) (int64, error) {
	conn, err := s.reclaimReadPool().Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	var pageSize, pageCount int64
	if err := conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, err
	}
	if err := conn.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount); err != nil {
		return 0, err
	}
	return pageSize * pageCount, nil
}

// readerPools are the store's distinct file-backed reader pools.
func (s *Store) readerPools() []*sql.DB {
	pools := []*sql.DB{s.db}
	if s.backgroundDB != nil && s.backgroundDB != s.db {
		pools = append(pools, s.backgroundDB)
	}
	if s.catalogDB != nil && s.catalogDB != s.db && s.catalogDB != s.backgroundDB {
		pools = append(pools, s.catalogDB)
	}
	return pools
}

// statReclaimedFileSize returns the main database file's physical size on disk.
// A missing file reports exists=false; any other stat error defers (or returns
// ctx.Err) so truncation never clears debt without confirming the size.
func statReclaimedFileSize(ctx context.Context, path, step string) (size int64, exists bool, err error) {
	fi, statErr := os.Stat(path)
	if statErr == nil {
		return fi.Size(), true, nil
	}
	if errors.Is(statErr, os.ErrNotExist) {
		return 0, false, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, false, ctxErr
	}
	return 0, false, fmt.Errorf("%w: %s: %s: %w", ErrMaintenanceBusy, maintenanceIncrementalVacuum, step, statErr)
}

// TruncateReclaimedFileContext makes the file's physical size match the page
// count incremental_vacuum committed. On Unix the slice's checkpoint already
// did that, so it is a no-op there.
//
// On Windows SQLite maps the main file (mmap_size, 256 MiB by default), and
// while any view of the file is mapped NTFS refuses to shrink it
// (ERROR_USER_MAPPED_FILE), which SQLite's winTruncate swallows: the
// checkpoint reports success and the file keeps its size. So this unmaps the
// writer connection, closes the readers' idle connections with the read gate
// briefly closed, commits one no-op page so a checkpoint has a frame carrying
// the page count to backfill, backfills it on the writer connection, and
// verifies the physical size on disk before returning nil. If an external
// mapping still prevented NTFS from shrinking the file, it returns
// ErrMaintenanceBusy so callers keep retry eligibility instead of clearing
// maintenance debt. It runs once per reclamation pass and holds readers off
// for at most walResidueTruncateBudget.
func (s *Store) TruncateReclaimedFileContext(ctx context.Context) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	if ctx == nil {
		return errors.New("store_sqlite: truncate reclaimed file: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.coreless() {
		return errMaintenanceNoCore
	}
	if s.incrementalVacuumUnsupported() {
		return nil
	}
	// Lock order: maintenanceGate (runMaintenance) -> writeMu -> readGate.
	return s.runMaintenance(ctx, maintenanceIncrementalVacuum, true, func(runCtx context.Context) error {
		return s.truncateReclaimedFile(ctx, runCtx)
	})
}

func (s *Store) truncateReclaimedFile(ctx, runCtx context.Context) (err error) {
	if s.bulkWindowOpen.Load() || s.writeWanted() || s.buildLaneBusy() {
		return incrementalVacuumBusy("interactive demand active")
	}
	walPath := s.dbPath + "-wal"
	if s.walOwnedByReclaim(walPath) {
		s.wakeWALReclaimForBound()
		return incrementalVacuumBusy("wal shrink pending")
	}
	var logicalBytes int64
	statYielded, statErr := s.boundedStep(runCtx, walReclaimWriterWait, func(statCtx context.Context) error {
		var err error
		logicalBytes, err = s.logicalSizeContext(statCtx)
		return err
	})
	if statErr != nil {
		return classifyIncrementalVacuumErr(ctx, runCtx, statYielded, "logical size", statErr)
	}
	if logicalBytes <= 0 {
		return nil
	}
	physicalSize, exists, err := statReclaimedFileSize(ctx, s.dbPath, "stat before truncate")
	if err != nil {
		return err
	}
	if !exists || physicalSize <= logicalBytes {
		return nil // already at its logical size
	}
	// Backfill first, without the writer or the read gate, so the closed-gate
	// step below only has the one marker page to copy.
	passiveRes, passiveYielded, passiveErr := s.passiveBackfill(runCtx)
	if err := ctx.Err(); err != nil {
		return err
	}
	// Any backfill that did not complete defers: the closed-gate step must
	// not start with frames still owed.
	if passiveErr != nil {
		return fmt.Errorf("%w: %s: passive backfill: %w", ErrMaintenanceBusy, maintenanceIncrementalVacuum, passiveErr)
	}
	if passiveRes.incomplete() || passiveYielded {
		return incrementalVacuumBusy("passive backfill incomplete")
	}

	if err := s.lockWriterForReclaim(ctx, runCtx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	if s.writerContendedLocked() {
		return incrementalVacuumBusy("writer wanted")
	}
	if s.walOwnedByReclaim(walPath) {
		// The marker commit below must never be the commit that truncates
		// a multi-GiB log with the read gate closed.
		s.wakeWALReclaimForBound()
		return incrementalVacuumBusy("wal shrink pending")
	}
	if snap, ok := readWALIndexSnapshot(s.dbPath); ok && snap.PendingFrames() > int64(walReclaimClosedGateMaxResidue) {
		return incrementalVacuumBusy("unbackfilled wal residue")
	}

	conn, err := s.writerDB.Conn(runCtx)
	if err != nil {
		return classifyIncrementalVacuumErr(ctx, runCtx, false, "writer connection", err)
	}
	defer conn.Close()
	var pageSize, pageCount int64
	if err := conn.QueryRowContext(runCtx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return classifyIncrementalVacuumErr(ctx, runCtx, false, "page size", err)
	}
	if err := conn.QueryRowContext(runCtx, `PRAGMA page_count`).Scan(&pageCount); err != nil {
		return classifyIncrementalVacuumErr(ctx, runCtx, false, "page count", err)
	}
	logicalBytes = pageSize * pageCount
	if logicalBytes <= 0 {
		return nil
	}
	physicalBefore, exists, err := statReclaimedFileSize(ctx, s.dbPath, "stat before truncate")
	if err != nil {
		return err
	}
	if !exists || physicalBefore <= logicalBytes {
		return nil
	}

	// Unmap the writer and lower its busy timeout, each restore owned before
	// its change is issued (a PRAGMA can apply even when the driver reports
	// cancellation).
	var priorMmap, priorBusy int64
	if err := conn.QueryRowContext(runCtx, `PRAGMA mmap_size`).Scan(&priorMmap); err != nil {
		return classifyIncrementalVacuumErr(ctx, runCtx, false, "read mmap_size", err)
	}
	if err := conn.QueryRowContext(runCtx, `PRAGMA busy_timeout`).Scan(&priorBusy); err != nil {
		return classifyIncrementalVacuumErr(ctx, runCtx, false, "read busy_timeout", err)
	}
	if priorMmap > 0 {
		defer func() {
			restoreCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, _ = conn.ExecContext(restoreCtx, fmt.Sprintf(`PRAGMA mmap_size = %d`, priorMmap))
		}()
		if _, err := conn.ExecContext(runCtx, `PRAGMA mmap_size = 0`); err != nil {
			return classifyIncrementalVacuumErr(ctx, runCtx, false, "unmap writer", err)
		}
	}
	defer func() {
		restoreCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = conn.ExecContext(restoreCtx, fmt.Sprintf(`PRAGMA busy_timeout = %d`, priorBusy))
	}()
	if _, err := conn.ExecContext(runCtx, fmt.Sprintf(`PRAGMA busy_timeout = %d`, walResetBusyMillis)); err != nil {
		return classifyIncrementalVacuumErr(ctx, runCtx, false, "busy_timeout", err)
	}

	if s.readGate != nil {
		var reopen func()
		_, qErr := s.boundedStep(runCtx, walCheckpointTimeout, func(qCtx context.Context) error {
			var err error
			reopen, _, err = s.readGate.quiesce(qCtx, time.Now().Add(defaultWALReclaimDrainDeadline))
			return err
		})
		if qErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("%w: %s: read gate: %w", ErrMaintenanceBusy, maintenanceIncrementalVacuum, qErr)
		}
		defer reopen()
	}
	// Close every idle reader so none keeps a mapped view. Registered after
	// reopen so the pools' idle limits are back before new readers enter.
	for _, pool := range s.readerPools() {
		maxOpen := pool.Stats().MaxOpenConnections
		pool.SetMaxIdleConns(0)
		defer pool.SetMaxIdleConns(maxOpen)
	}
	for _, pool := range s.readerPools() {
		if pool.Stats().OpenConnections > 0 {
			return incrementalVacuumBusy("active readers prevent windows file truncation")
		}
	}

	// One shared budget for everything done while readers are held off.
	truncYielded, truncErr := s.boundedStep(runCtx, walResidueTruncateBudget, func(truncCtx context.Context) error {
		committed := false
		defer func() {
			if !committed {
				_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
			}
		}()
		if _, err := conn.ExecContext(truncCtx, `BEGIN IMMEDIATE`); err != nil {
			return err
		}
		// If a WAL reset or restart emptied the WAL after the last slice,
		// SQLite's pager initializes dbSize from the oversized physical file
		// rather than page 1's page_count. One incremental_vacuum step sets
		// bDoTruncate so COMMIT writes the real page_count into the WAL
		// header (a no-op when the freelist is already empty).
		if _, err := conn.ExecContext(truncCtx, `PRAGMA incremental_vacuum(1)`); err != nil {
			return err
		}
		var currentPages int64
		if err := conn.QueryRowContext(truncCtx, `PRAGMA page_count`).Scan(&currentPages); err != nil {
			return err
		}
		logicalBytes = pageSize * currentPages
		var version int64
		if err := conn.QueryRowContext(truncCtx, `PRAGMA user_version`).Scan(&version); err != nil {
			return err
		}
		if _, err := conn.ExecContext(truncCtx, fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
			return err
		}
		if _, err := conn.ExecContext(truncCtx, `COMMIT`); err != nil {
			return err
		}
		committed = true
		res, err := incrementalVacuumTruncateCheckpoint(truncCtx, conn, "PASSIVE")
		if err != nil {
			return err
		}
		if res.incomplete() {
			return errSQLiteCheckpointIncomplete
		}
		return nil
	})
	if truncErr != nil {
		return classifyIncrementalVacuumErr(ctx, runCtx, truncYielded, "truncate", truncErr)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// Verify the physical file actually shrank before reporting success: on
	// Windows, a mapped view held outside our reader pools causes NTFS to
	// reject SetEndOfFile (ERROR_USER_MAPPED_FILE), which SQLite's winTruncate
	// swallows as SQLITE_OK. Deferring keeps retry eligibility instead of
	// clearing maintenance debt.
	physicalAfter, exists, err := statReclaimedFileSize(ctx, s.dbPath, "stat after truncate")
	if err != nil {
		return err
	}
	if exists && logicalBytes > 0 && physicalAfter > logicalBytes {
		return incrementalVacuumBusy(fmt.Sprintf("file did not shrink after checkpoint (before=%d after=%d logical=%d)", physicalBefore, physicalAfter, logicalBytes))
	}
	return nil
}
