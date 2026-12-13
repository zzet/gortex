package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Guarded one-time store compaction at daemon boot.
//
// Row-shedding maintenance (orphan-repo purges, the duplicate-collapse
// migration, resolver cleanups) returns pages to SQLite's freelist, where new
// writes reuse them — but only VACUUM returns them to the filesystem, and
// nothing ran it: a live store carried 4.4 GB of freelist inside a 6.8 GB
// file. This is not a correctness problem (freelist pages are fully
// reusable), so the trigger is deliberately conservative: compaction runs
// only when the dead fraction dominates the file AND is large in absolute
// terms AND the filesystem can absorb VACUUM's temporary full copy. Anything
// smaller is left to organic reuse.

// storeCompactor is the optional store capability the boot-time compaction
// probes for. It is a type assertion rather than a method on graph.Store so
// that stores with nothing to reclaim — the indexer's in-process staging
// graph, test fixtures — simply do not implement it.
type storeCompactor interface {
	CompactStats() (freeBytes, totalBytes int64)
	CompactContext(context.Context) error
	Path() string
}

// storeIncrementalCompactor is the capability of a store whose freelist can be
// returned to the filesystem in bounded slices (auto_vacuum=INCREMENTAL),
// without VACUUM's full temporary copy. Its probes take a context: the
// retirement worker runs them, and shutdown joins that worker before it
// closes the store, so no probe may wait on a busy pool past cancellation.
type storeIncrementalCompactor interface {
	storeCompactor
	AutoVacuumModeContext(ctx context.Context) (int, error)
	CompactPageStatsContext(ctx context.Context) (pageSize, totalPages, freePages int64, err error)
	IncrementalVacuumSliceDetailContext(ctx context.Context, maxPages int, minFreeBytes int64, allowWALReset bool) (store_sqlite.IncrementalVacuumSliceResult, error)
	IncrementalVacuumWALOverBudget() bool
	ForegroundWriteActivity() (active bool, last time.Time)
}

// storeWALDrainScheduler requests the store's bounded WAL drain at the end of
// a reclamation pass, whose moved pages went through the log.
type storeWALDrainScheduler interface {
	ScheduleWALDrainIfOver(boundary string, thresholdBytes int64)
}

// storeWindowsFileTruncator makes the file's physical size match its page
// count where a mapped view kept the slice's checkpoint from truncating it
// (Windows; a no-op elsewhere).
type storeWindowsFileTruncator interface {
	TruncateReclaimedFileContext(ctx context.Context) error
}

// autoVacuumIncremental is PRAGMA auto_vacuum's INCREMENTAL value.
const autoVacuumIncremental = 2

// Incremental reclamation policy. An INCREMENTAL store needs no disk headroom
// and no dominant freelist: a slice moves pages within the file and the file
// shrinks in place, so the only thresholds are a floor worth starting for and
// a cushion left for organic reuse. A pass is bounded; more freelist than one
// pass reclaims continues at the next idle point.
const (
	// incrementalVacuumTriggerBytes is the freelist a pass starts at.
	incrementalVacuumTriggerBytes = int64(64) << 20
	// incrementalVacuumCushionBytes is the freelist a pass leaves for reuse.
	incrementalVacuumCushionBytes = int64(32) << 20
	// incrementalVacuumSlicePages is one slice: 4 MiB at 4 KiB pages.
	incrementalVacuumSlicePages = 1024
	// incrementalVacuumMaxSlicesPerPass bounds one pass to about 1 GiB.
	incrementalVacuumMaxSlicesPerPass = 256
	// incrementalVacuumPendingDeadlineWarnThreshold escalates repeated pending
	// attempt-budget expirations from Info to Warn so slow-disk starvation is
	// visible without spamming single transient timeouts.
	incrementalVacuumPendingDeadlineWarnThreshold = 3
)

// incrementalVacuumSlicePause separates slices so interactive work queued
// behind one takes the writer before the next. Vars below are mutable only so
// tests can shorten them.
var (
	incrementalVacuumSlicePause           = 25 * time.Millisecond
	incrementalVacuumPendingQuietWindow   = 20 * time.Second
	incrementalVacuumPendingAttemptBudget = 2 * time.Second
)

// incrementalReclaimPolicy parameterizes one bounded reclamation attempt so
// boot/drain (256 slices), pending (1 slice), and scaled disposable-store tests
// share one engine without mutating package globals.
type incrementalReclaimPolicy struct {
	triggerBytes int64
	cushionBytes int64
	slicePages   int
	maxSlices    int
}

func defaultIncrementalReclaimPolicy(maxSlices int) incrementalReclaimPolicy {
	return incrementalReclaimPolicy{
		triggerBytes: incrementalVacuumTriggerBytes,
		cushionBytes: incrementalVacuumCushionBytes,
		slicePages:   incrementalVacuumSlicePages,
		maxSlices:    maxSlices,
	}
}

const (
	// compactMinFreeBytes is the absolute floor: below 1 GiB of reclaimable
	// space a VACUUM (minutes of exclusive I/O on a store this size) costs
	// more than the disk it returns.
	compactMinFreeBytes = int64(1) << 30
)

// shouldCompactStore is the pure trigger predicate: compact only when the
// freelist is BOTH the majority of the file (> 50% of pages — organic reuse
// would take a long time to grow back into that much dead space) AND large in
// absolute terms (> 1 GiB — a small file's majority is still cheap to leave
// alone), AND the filesystem has room for VACUUM's transient full copy
// (available > 1.5 × the current file, headroom over the worst case of the
// rewrite temporarily doubling the footprint). Pure so the policy is
// table-testable without a store or a filesystem.
func shouldCompactStore(freeBytes, totalBytes int64, diskAvailBytes uint64) bool {
	if totalBytes <= 0 || freeBytes <= 0 {
		return false
	}
	if freeBytes*2 <= totalBytes { // freelist must exceed half the pages
		return false
	}
	if freeBytes <= compactMinFreeBytes {
		return false
	}
	need := uint64(totalBytes) + uint64(totalBytes)/2 // total × 1.5
	return diskAvailBytes > need
}

// maybeCompactStore probes the store for the compaction capability and runs
// a one-time VACUUM when shouldCompactStore says the file is mostly dead
// space. Production calls the context-aware form only after the entire warmup
// producer has joined and enrichment is published. Pages reused by indexing
// therefore reduce the measured freelist before this decision.
func maybeCompactStore(g graph.Store, logger *zap.Logger) {
	maybeCompactStoreContext(context.Background(), g, false, logger)
}

func maybeCompactStoreContext(ctx context.Context, g graph.Store, migrated bool, logger *zap.Logger) {
	maybeCompactStoreWithMoreWorkContext(ctx, g, migrated, logger)
}

// maybeCompactStoreWithMoreWorkContext is the boot compaction. An INCREMENTAL
// store reclaims its freelist in bounded slices and reports whether more is
// left than one pass reclaimed; a legacy store keeps the guarded one-time
// VACUUM (which also upgrades it to INCREMENTAL) and reports false.
func maybeCompactStoreWithMoreWorkContext(ctx context.Context, g graph.Store, migrated bool, logger *zap.Logger) (moreWork bool) {
	return maybeCompactStoreWithGateContext(ctx, nil, g, migrated, logger)
}

func maybeCompactStoreWithGateContext(ctx context.Context, gate *daemonCompactionGate, g graph.Store, migrated bool, logger *zap.Logger) (moreWork bool) {
	if logger == nil {
		logger = zap.NewNop()
	}
	start := time.Now()
	if ctx.Err() != nil {
		return false
	}
	if migrated {
		logger.Info("daemon: store compaction deferred to next boot", zap.String("reason", "after_migration"))
		return false
	}
	if os.Getenv("GORTEX_SKIP_STORE_COMPACT") == "1" {
		logger.Debug("daemon: store compaction disabled (GORTEX_SKIP_STORE_COMPACT=1)", zap.String("reason", "disabled"))
		return false
	}
	c, ok := g.(storeCompactor)
	if !ok {
		return false // memory-mode store: nothing on disk to compact
	}
	path := c.Path()
	if path == "" {
		return false // no file backing — no filesystem to reason about
	}
	if ic, ok := g.(storeIncrementalCompactor); ok {
		mode, err := ic.AutoVacuumModeContext(ctx)
		if err != nil {
			// Unknown mode: neither reclaim nor VACUUM on a guess. A
			// transient failure stays owed for the runtime pass to retry.
			res := incrementalReclaimProbeFailedResult(ctx, ctx, viewmetrics.ReclaimModeBoot, false, "auto_vacuum mode", err)
			applyIncrementalReclaimGate(ctx, viewmetrics.ReclaimModeBoot, gate, &res)
			res.elapsed = time.Since(start)
			emitIncrementalReclaimResult(logger, res)
			return res.moreWork()
		}
		if mode == autoVacuumIncremental {
			res := runIncrementalReclaimPassContext(ctx, ctx, viewmetrics.ReclaimModeBoot, gate, false, ic, defaultIncrementalReclaimPolicy(incrementalVacuumMaxSlicesPerPass), logger)
			applyIncrementalReclaimGate(ctx, viewmetrics.ReclaimModeBoot, gate, &res)
			res.elapsed = time.Since(start)
			emitIncrementalReclaimResult(logger, res)
			return res.moreWork()
		}
	}
	maybeVacuumLegacyStoreContext(ctx, c, path, logger)
	return false
}

// maybeVacuumLegacyStoreContext is the guarded one-time VACUUM of a store
// whose page 1 still says auto_vacuum=NONE.
func maybeVacuumLegacyStoreContext(ctx context.Context, c storeCompactor, path string, logger *zap.Logger) {
	free, total := c.CompactStats()
	avail, err := platform.DiskAvailBytes(filepath.Dir(path))
	if err != nil {
		// Unknown headroom means the ×1.5 guard cannot hold; VACUUM without it
		// risks filling the volume mid-rewrite, so skip.
		logger.Debug("daemon: store compaction skipped — disk headroom unknown",
			zap.String("reason", "disk_headroom_unknown"), zap.String("path", path), zap.Error(err))
		return
	}
	if !shouldCompactStore(free, total, avail) {
		if total > 0 && free > compactMinFreeBytes && free > total-free {
			// Warranted by the freelist, refused only for headroom: this store
			// can never compact itself until disk is freed or it is rebuilt,
			// and a rebuilt store reclaims incrementally from then on.
			logger.Info("daemon: legacy store compaction skipped — insufficient disk headroom for full VACUUM; free space or rebuild store to enable incremental auto_vacuum",
				zap.String("reason", "disk_headroom_insufficient"),
				zap.Int64("reclaimable_bytes", free),
				zap.Int64("store_bytes", total),
				zap.Uint64("disk_avail_bytes", avail))
			return
		}
		logger.Debug("daemon: store compaction not warranted",
			zap.String("reason", "below_threshold_after_warmup"),
			zap.Int64("reclaimable_bytes", free),
			zap.Int64("store_bytes", total),
			zap.Uint64("disk_avail_bytes", avail))
		return
	}
	logger.Info("daemon: one-time store compaction starting — VACUUM may take minutes on a multi-GB store",
		zap.Int64("reclaimable_bytes", free),
		zap.Int64("store_bytes", total),
		zap.Uint64("disk_avail_bytes", avail))
	start := time.Now()
	if err := c.CompactContext(ctx); err != nil {
		// A deferral is not a failure and must not be logged as one: the store
		// was mid-publish or mid-build, the maintenance lane declined to
		// rewrite the file underneath it, and the freelist is still there to
		// reclaim at the next boot. Distinguishing the two is what keeps the
		// warning meaningful — an operator seeing it should be able to trust
		// that VACUUM actually tried and lost.
		if errors.Is(err, store_sqlite.ErrMaintenanceBusy) {
			logger.Info("daemon: store compaction deferred — the store was busy",
				zap.String("reason", "busy"), zap.Duration("elapsed", time.Since(start)), zap.Error(err))
			return
		}
		if errors.Is(err, store_sqlite.ErrVacuumTempDirectory) {
			logger.Info("daemon: store compaction skipped — temporary volume unconfirmed",
				zap.String("reason", "temp_directory_unconfirmed"), zap.Error(err))
			return
		}
		if ctx.Err() != nil {
			logger.Info("daemon: store compaction canceled", zap.Error(err))
			return
		}
		// Non-fatal by design: a failed VACUUM leaves the store exactly as it
		// was (the freelist remains reusable), so boot continues.
		logger.Warn("daemon: store compaction failed — continuing boot",
			zap.Duration("elapsed", time.Since(start)), zap.Error(err))
		return
	}
	_, after := c.CompactStats()
	logger.Info("daemon: store compaction finished",
		zap.Duration("elapsed", time.Since(start)),
		zap.Int64("store_bytes", after),
		zap.Int64("reclaimed_bytes", total-after))
}

// incrementalReclaimResult is the bounded accounting of one reclamation attempt.
type incrementalReclaimResult struct {
	mode                    string
	outcome                 string
	deferralReason          string
	pageSize                int64
	beforeFreePages         int64
	afterFreePages          int64
	beforeTotalPages        int64
	afterTotalPages         int64
	logicalPagesReclaimed   int64
	reclaimedBytes          int64
	remainingFreeBytes      int64
	physicalShrunkBytes     int64
	slices                  int
	sliceOwed               bool
	truncateOwed            bool
	truncateDeferred        bool
	deadlineDeferred        bool
	consecutiveDeadlineBusy int
	preserveObserved        bool
	nextReuseDrops          int
	elapsed                 time.Duration

	logMsg    string
	logErr    error
	logProbe  string
	logReason string
}

func (r incrementalReclaimResult) moreWork() bool {
	return r.sliceOwed || r.truncateOwed
}

func (r *incrementalReclaimResult) markCanceled(err error) {
	r.outcome = viewmetrics.ReclaimOutcomeCanceled
	r.sliceOwed = false
	r.truncateOwed = false
	r.logMsg = "daemon: incremental store reclamation canceled"
	r.logErr = err
}

func (r *incrementalReclaimResult) noteSliceDeferred(logger *zap.Logger, msg, reason string, err error) {
	r.deferralReason = reason
	if r.slices > 0 && logger != nil {
		logger.Info(msg, zap.String("reason", reason), zap.Int("slices", r.slices), zap.Error(err))
		return
	}
	r.logMsg, r.logReason, r.logErr = msg, reason, err
}

func statFileSize(path string) (size int64, exists bool, err error) {
	fi, statErr := os.Stat(path)
	if statErr == nil {
		return fi.Size(), true, nil
	}
	if errors.Is(statErr, os.ErrNotExist) {
		return 0, false, nil
	}
	return 0, false, statErr
}

func measuredShrink(before int64, beforeOK bool, after int64, afterOK bool) int64 {
	if !beforeOK || !afterOK || before <= after {
		return 0
	}
	return before - after
}

func classifyBusyDeferral(err error) string {
	if err != nil && strings.Contains(err.Error(), "wal ") {
		return viewmetrics.ReclaimDeferWALBudget
	}
	return viewmetrics.ReclaimDeferBusy
}

// isAttemptDeadlineErr reports whether err was caused by attemptCtx's deadline
// or contention rather than an independent store error (such as disk I/O) that
// happened to land as the pending attempt budget expired.
func isAttemptDeadlineErr(attemptCtx context.Context, err error) bool {
	if attemptCtx.Err() == nil {
		return false
	}
	if err == nil {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, store_sqlite.ErrMaintenanceBusy) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "interrupted") || strings.Contains(msg, "busy") || strings.Contains(msg, "locked")
}

func incrementalReclaimProbeFailedResult(parentCtx, attemptCtx context.Context, mode string, priorTruncateOwed bool, probe string, err error) incrementalReclaimResult {
	res := incrementalReclaimResult{mode: mode, truncateOwed: priorTruncateOwed, preserveObserved: true, logProbe: probe}
	if parentCtx.Err() != nil {
		res.markCanceled(errors.Join(err, parentCtx.Err()))
		return res
	}
	res.outcome = viewmetrics.ReclaimOutcomeDeferred
	res.sliceOwed = true
	res.logErr = err
	if isAttemptDeadlineErr(attemptCtx, err) {
		res.deferralReason = viewmetrics.ReclaimDeferBusy
		res.deadlineDeferred = true
		res.logMsg = "daemon: incremental store reclamation deferred — pending attempt budget expired"
		return res
	}
	res.deferralReason = viewmetrics.ReclaimDeferProbeFailed
	res.logMsg = "daemon: incremental store reclamation deferred — store probe failed"
	return res
}

func runWindowsTruncateStep(
	parentCtx, attemptCtx context.Context,
	wt storeWindowsFileTruncator,
	ic storeIncrementalCompactor,
	physBefore int64, physBeforeOK bool,
	res *incrementalReclaimResult,
	logger *zap.Logger,
) (canceled, retryBusy, failed bool) {
	truncErr := wt.TruncateReclaimedFileContext(attemptCtx)
	switch {
	case parentCtx.Err() != nil:
		res.markCanceled(errors.Join(truncErr, parentCtx.Err()))
		return true, false, false
	case isAttemptDeadlineErr(attemptCtx, truncErr):
		msg := "daemon: store file truncation deferred — pending attempt budget expired"
		res.deadlineDeferred = true
		if res.slices > 0 && logger != nil {
			logger.Info(msg, zap.Error(attemptCtx.Err()))
		} else {
			res.logMsg, res.logErr = msg, attemptCtx.Err()
		}
		retryBusy = true
	case truncErr != nil:
		if errors.Is(truncErr, store_sqlite.ErrMaintenanceBusy) {
			msg := "daemon: store file truncation deferred — the store was busy"
			if res.slices > 0 && logger != nil {
				logger.Info(msg, zap.Error(truncErr))
			} else {
				res.logMsg, res.logErr = msg, truncErr
			}
			retryBusy = true
		} else {
			msg := "daemon: store file truncation failed"
			if res.reclaimedBytes > 0 && logger != nil {
				logger.Warn(msg, zap.Error(truncErr))
			} else {
				res.logMsg, res.logErr = msg, truncErr
			}
			failed = true
		}
	}
	if parentCtx.Err() == nil && attemptCtx.Err() == nil {
		if ps, tp, fp, err := ic.CompactPageStatsContext(attemptCtx); err == nil && ps > 0 {
			res.pageSize, res.afterTotalPages, res.afterFreePages = ps, tp, fp
			res.remainingFreeBytes = fp * ps
		}
		physAfter, physAfterOK, _ := statFileSize(ic.Path())
		res.physicalShrunkBytes = measuredShrink(physBefore, physBeforeOK, physAfter, physAfterOK)
	}
	return false, retryBusy, failed
}

func emitIncrementalReclaimResult(logger *zap.Logger, res incrementalReclaimResult) {
	viewmetrics.Count(viewmetrics.IncrementalReclaimAttemptsTotal, res.mode, res.outcome)
	if res.deferralReason != "" {
		viewmetrics.Count(viewmetrics.IncrementalReclaimDeferralsTotal, res.deferralReason)
	}
	if res.logicalPagesReclaimed > 0 {
		viewmetrics.Add(viewmetrics.IncrementalReclaimPagesTotal, res.logicalPagesReclaimed)
	}
	if res.physicalShrunkBytes > 0 {
		viewmetrics.Add(viewmetrics.IncrementalReclaimPhysicalBytesTotal, res.physicalShrunkBytes)
	}
	if logger == nil {
		return
	}
	fields := []zap.Field{
		zap.String("mode", res.mode),
		zap.String("outcome", res.outcome),
		zap.String("deferral_reason", res.deferralReason),
		zap.Int64("before_free_pages", res.beforeFreePages),
		zap.Int64("after_free_pages", res.afterFreePages),
		zap.Int64("before_total_pages", res.beforeTotalPages),
		zap.Int64("after_total_pages", res.afterTotalPages),
		zap.Int64("reclaimed_bytes", res.reclaimedBytes),
		zap.Int64("remaining_free_bytes", res.remainingFreeBytes),
		zap.Int64("physical_shrunk_bytes", res.physicalShrunkBytes),
		zap.Int("slices", res.slices),
		zap.Bool("slice_owed", res.sliceOwed),
		zap.Bool("truncate_owed", res.truncateOwed),
		zap.Bool("more_work", res.moreWork()),
		zap.Duration("elapsed", res.elapsed),
	}
	if res.consecutiveDeadlineBusy > 0 {
		fields = append(fields, zap.Int("consecutive_deadline_deferrals", res.consecutiveDeadlineBusy))
	}
	if res.logReason != "" {
		fields = append(fields, zap.String("reason", res.logReason))
	}
	if res.logProbe != "" {
		fields = append(fields, zap.String("probe", res.logProbe))
	}
	if res.logErr != nil {
		fields = append(fields, zap.Error(res.logErr))
	}
	msg := res.logMsg
	switch {
	case res.outcome == viewmetrics.ReclaimOutcomeCanceled:
		if msg == "" {
			msg = "daemon: incremental store reclamation canceled"
		}
		logger.Info(msg, fields...)
	case res.outcome == viewmetrics.ReclaimOutcomeError:
		if msg == "" {
			msg = "daemon: incremental store reclamation failed"
		}
		logger.Warn(msg, fields...)
	case res.consecutiveDeadlineBusy >= incrementalVacuumPendingDeadlineWarnThreshold:
		if msg == "" {
			msg = "daemon: incremental store reclamation deferred — pending attempt budget expired"
		}
		logger.Warn(msg, fields...)
	case res.slices > 0:
		logger.Info("daemon: incremental store reclamation finished", fields...)
	case res.outcome == viewmetrics.ReclaimOutcomeTruncated:
		logger.Info("daemon: incremental store reclamation truncated", fields...)
	case res.deferralReason == viewmetrics.ReclaimDeferPageReuse:
		logger.Info("daemon: incremental store reclamation attempt", fields...)
	case res.deferralReason == viewmetrics.ReclaimDeferProbeFailed ||
		res.deferralReason == viewmetrics.ReclaimDeferBusy ||
		(res.deferralReason == viewmetrics.ReclaimDeferWALBudget && res.logMsg != "") ||
		res.deferralReason == viewmetrics.ReclaimDeferTruncateBusy:
		if msg == "" {
			msg = "daemon: incremental store reclamation attempt"
		}
		logger.Info(msg, fields...)
	default:
		if msg == "" {
			msg = "daemon: incremental store reclamation attempt"
		}
		logger.Debug(msg, fields...)
	}
}

// maybeIncrementalReclaimStoreContext runs one bounded incremental
// reclamation pass on an INCREMENTAL store and reports whether more is owed.
// Any other store, the kill-switch, or a canceled context does nothing.
func maybeIncrementalReclaimStoreContext(ctx context.Context, g graph.Store, logger *zap.Logger) (reclaimedTotal int64, moreWork bool) {
	if logger == nil {
		logger = zap.NewNop()
	}
	start := time.Now()
	res := maybeIncrementalReclaimAttemptContext(ctx, ctx, viewmetrics.ReclaimModeDrain, nil, g, defaultIncrementalReclaimPolicy(incrementalVacuumMaxSlicesPerPass), logger)
	res.elapsed = time.Since(start)
	emitIncrementalReclaimResult(logger, res)
	return res.reclaimedBytes, res.moreWork()
}

func maybeIncrementalReclaimAttemptContext(
	parentCtx, attemptCtx context.Context,
	mode string,
	gate *daemonCompactionGate,
	g graph.Store,
	policy incrementalReclaimPolicy,
	logger *zap.Logger,
) incrementalReclaimResult {
	priorTruncateOwed := gate != nil && gate.pendingTruncate.Load()
	if parentCtx.Err() != nil {
		res := incrementalReclaimResult{mode: mode}
		res.markCanceled(parentCtx.Err())
		return res
	}
	if os.Getenv("GORTEX_SKIP_STORE_COMPACT") == "1" {
		return incrementalReclaimResult{
			mode: mode, outcome: viewmetrics.ReclaimOutcomeSkipped,
			logMsg: "daemon: incremental store reclamation disabled (GORTEX_SKIP_STORE_COMPACT=1)", logReason: "disabled",
		}
	}
	ic, ok := g.(storeIncrementalCompactor)
	if !ok || ic.Path() == "" {
		return incrementalReclaimResult{mode: mode, outcome: viewmetrics.ReclaimOutcomeSkipped, logReason: "unsupported"}
	}
	modeVal, err := ic.AutoVacuumModeContext(attemptCtx)
	if err != nil {
		return incrementalReclaimProbeFailedResult(parentCtx, attemptCtx, mode, priorTruncateOwed, "auto_vacuum mode", err)
	}
	if modeVal != autoVacuumIncremental {
		return incrementalReclaimResult{mode: mode, outcome: viewmetrics.ReclaimOutcomeSkipped, logReason: "not_incremental"}
	}
	return runIncrementalReclaimPassContext(parentCtx, attemptCtx, mode, gate, priorTruncateOwed, ic, policy, logger)
}

// runIncrementalReclaimPassContext executes one bounded incremental reclamation
// pass under policy: up to policy.maxSlices slices (1 for pending backlog turns,
// 256 for boot/drain), followed by Windows physical file truncation (boot/drain
// only) and at most one WAL drain request.
func runIncrementalReclaimPassContext(
	parentCtx, attemptCtx context.Context,
	mode string,
	gate *daemonCompactionGate,
	truncateOwed bool,
	ic storeIncrementalCompactor,
	policy incrementalReclaimPolicy,
	logger *zap.Logger,
) incrementalReclaimResult {
	res := incrementalReclaimResult{mode: mode, truncateOwed: truncateOwed}
	physBefore, physBeforeOK, physBeforeErr := statFileSize(ic.Path())
	pageSize, beforeTotalPages, beforeFreePages, err := ic.CompactPageStatsContext(attemptCtx)
	if err != nil {
		return incrementalReclaimProbeFailedResult(parentCtx, attemptCtx, mode, truncateOwed, "compact stats", err)
	}
	beforeFree, beforeTotal := beforeFreePages*pageSize, beforeTotalPages*pageSize
	res.pageSize, res.beforeTotalPages, res.beforeFreePages = pageSize, beforeTotalPages, beforeFreePages
	res.afterTotalPages, res.afterFreePages, res.remainingFreeBytes = beforeTotalPages, beforeFreePages, beforeFree

	wt, hasTruncator := ic.(storeWindowsFileTruncator)
	if beforeFree <= policy.triggerBytes {
		if hasTruncator && beforeTotal > 0 && physBeforeErr != nil {
			probeRes := incrementalReclaimProbeFailedResult(parentCtx, attemptCtx, mode, truncateOwed, "store file size", physBeforeErr)
			probeRes.pageSize, probeRes.beforeTotalPages, probeRes.beforeFreePages = res.pageSize, res.beforeTotalPages, res.beforeFreePages
			probeRes.afterTotalPages, probeRes.afterFreePages, probeRes.remainingFreeBytes = res.afterTotalPages, res.afterFreePages, res.remainingFreeBytes
			return probeRes
		}
		needTruncate := hasTruncator && beforeTotal > 0 && physBeforeOK &&
			(physBefore > beforeTotal+policy.cushionBytes || (truncateOwed && physBefore > beforeTotal))
		if !needTruncate {
			res.outcome, res.sliceOwed, res.truncateOwed, res.logReason = viewmetrics.ReclaimOutcomeSkipped, false, false, "below_threshold"
			return res
		}
		if mode == viewmetrics.ReclaimModePending {
			// Leave read-gate-closing Windows truncation to boot and drain so
			// pending turns never stall foreground reads; keep truncateOwed for
			// OnDrain while clearing sliceOwed to stop 10s pending polling.
			res.outcome, res.sliceOwed, res.truncateOwed, res.logReason = viewmetrics.ReclaimOutcomeSkipped, false, true, "below_threshold"
			return res
		}
		canceled, retryBusy, failed := runWindowsTruncateStep(parentCtx, attemptCtx, wt, ic, physBefore, physBeforeOK, &res, logger)
		res.sliceOwed, res.truncateOwed = false, false
		switch {
		case canceled:
			res.outcome = viewmetrics.ReclaimOutcomeCanceled
		case retryBusy:
			res.outcome, res.deferralReason = viewmetrics.ReclaimOutcomeDeferred, viewmetrics.ReclaimDeferTruncateBusy
			res.truncateOwed, res.truncateDeferred, res.preserveObserved = true, true, true
		case failed:
			res.outcome = viewmetrics.ReclaimOutcomeError
		case res.physicalShrunkBytes > 0:
			res.outcome = viewmetrics.ReclaimOutcomeTruncated
		default:
			res.outcome = viewmetrics.ReclaimOutcomeSkipped
		}
		return res
	}

	if mode == viewmetrics.ReclaimModePending && gate != nil && !gate.lastObservedAt.IsZero() &&
		time.Since(gate.lastObservedAt) <= 2*deferredRetirementPendingReclaimInterval {
		sliceBytes := int64(policy.slicePages) * pageSize
		consumed := gate.lastObservedFree - beforeFree
		nextReuseDrops := 0
		if consumed > 0 {
			nextReuseDrops = gate.consecutiveReuseDrops + 1
		}
		if beforeTotal > gate.lastObservedTotal || consumed >= sliceBytes || (consumed > 0 && gate.consecutiveReuseDrops >= 1) {
			res.outcome, res.deferralReason = viewmetrics.ReclaimOutcomeDeferred, viewmetrics.ReclaimDeferPageReuse
			res.sliceOwed, res.truncateOwed, res.nextReuseDrops = true, truncateOwed, nextReuseDrops
			return res
		}
		res.nextReuseDrops = nextReuseDrops
	}

	allowWALReset := mode != viewmetrics.ReclaimModePending
	var deferred, sliceOwed, nothingMovable, belowTriggerInSlice bool
sliceLoop:
	for i := 0; i < policy.maxSlices; i++ {
		minFree := policy.cushionBytes
		if i == 0 {
			minFree = policy.triggerBytes
		}
		sliceRes, err := ic.IncrementalVacuumSliceDetailContext(attemptCtx, policy.slicePages, minFree, allowWALReset)
		if err != nil {
			// Check parent cancellation first: the lane wraps cancellation in
			// ErrMaintenanceBusy, and shutdown owes nothing.
			if parentCtx.Err() != nil {
				res.markCanceled(err)
				return res
			}
			if isAttemptDeadlineErr(attemptCtx, err) {
				res.noteSliceDeferred(logger, "daemon: incremental store reclamation deferred — pending attempt budget expired", viewmetrics.ReclaimDeferBusy, err)
				res.deadlineDeferred = true
				res.preserveObserved = true
				deferred, sliceOwed = true, true
				break
			}
			if errors.Is(err, store_sqlite.ErrMaintenanceBusy) {
				res.noteSliceDeferred(logger, "daemon: incremental store reclamation deferred — the store was busy", classifyBusyDeferral(err), err)
				deferred, sliceOwed = true, true
				break
			}
			res.outcome, res.sliceOwed, res.truncateOwed = viewmetrics.ReclaimOutcomeError, false, false
			res.logMsg, res.logErr = "daemon: incremental store reclamation failed", err
			return res
		}
		// Account the committed slice before anything else can return.
		res.afterTotalPages, res.afterFreePages = sliceRes.AfterTotalPages, sliceRes.AfterFreePages
		res.logicalPagesReclaimed += max(0, sliceRes.BeforeTotalPages-sliceRes.AfterTotalPages)
		res.remainingFreeBytes = sliceRes.RemainingFreeBytes
		res.reclaimedBytes += sliceRes.ReclaimedBytes
		if sliceRes.ReclaimedBytes == 0 && res.remainingFreeBytes <= minFree {
			belowTriggerInSlice, sliceOwed = true, false
			break
		}
		res.slices++
		if parentCtx.Err() != nil {
			res.markCanceled(parentCtx.Err())
			return res
		}
		if sliceRes.ReclaimedBytes == 0 {
			nothingMovable, sliceOwed = true, false
			break
		}
		if res.remainingFreeBytes <= policy.cushionBytes {
			sliceOwed = false
			break
		}
		if i+1 < policy.maxSlices {
			timer := time.NewTimer(incrementalVacuumSlicePause)
			select {
			case <-attemptCtx.Done():
				timer.Stop()
				if parentCtx.Err() != nil {
					res.markCanceled(parentCtx.Err())
					return res
				}
				res.noteSliceDeferred(logger, "daemon: incremental store reclamation deferred — pending attempt budget expired", viewmetrics.ReclaimDeferBusy, attemptCtx.Err())
				res.deadlineDeferred = true
				res.preserveObserved = true
				deferred, sliceOwed = true, true
				break sliceLoop
			case <-timer.C:
			}
		}
	}

	if !deferred && !nothingMovable && !belowTriggerInSlice && res.slices == policy.maxSlices && res.remainingFreeBytes > policy.triggerBytes {
		sliceOwed = true
	}

	afterTotalBytes := res.afterTotalPages * pageSize
	var truncateAttempted, truncateDeferred, truncateFailed bool
	if mode != viewmetrics.ReclaimModePending && (res.reclaimedBytes > 0 || truncateOwed) && parentCtx.Err() == nil && !deferred && hasTruncator {
		physMid, physMidOK, _ := statFileSize(ic.Path())
		if physMidOK && physMid <= afterTotalBytes {
			truncateOwed = false
		} else {
			truncateAttempted = true
			canceled, retryBusy, failed := runWindowsTruncateStep(parentCtx, attemptCtx, wt, ic, physBefore, physBeforeOK, &res, logger)
			if canceled {
				return res
			}
			switch {
			case retryBusy:
				truncateDeferred, truncateOwed = true, true
				res.deferralReason = viewmetrics.ReclaimDeferTruncateBusy
			case failed:
				truncateFailed, truncateOwed = true, false
			default:
				truncateOwed = false
			}
		}
	}

	if res.reclaimedBytes > 0 && parentCtx.Err() == nil {
		if ds, ok := ic.(storeWALDrainScheduler); ok {
			ds.ScheduleWALDrainIfOver("incremental_vacuum", policy.triggerBytes)
		}
	}

	if res.reclaimedBytes > 0 && !truncateAttempted {
		physAfter, physAfterOK, _ := statFileSize(ic.Path())
		res.physicalShrunkBytes = measuredShrink(physBefore, physBeforeOK, physAfter, physAfterOK)
		if (deferred || mode == viewmetrics.ReclaimModePending) && parentCtx.Err() == nil && hasTruncator && physAfterOK {
			truncateOwed = physAfter > afterTotalBytes
		}
	}

	res.sliceOwed, res.truncateOwed, res.truncateDeferred = sliceOwed, truncateOwed, truncateDeferred
	switch {
	case res.reclaimedBytes > 0:
		res.outcome = viewmetrics.ReclaimOutcomeReclaimed
	case truncateAttempted && truncateFailed:
		res.outcome = viewmetrics.ReclaimOutcomeError
	case truncateAttempted && !truncateDeferred && res.physicalShrunkBytes > 0:
		res.outcome = viewmetrics.ReclaimOutcomeTruncated
	case deferred || truncateDeferred:
		res.outcome = viewmetrics.ReclaimOutcomeDeferred
	default:
		res.outcome, res.deferralReason = viewmetrics.ReclaimOutcomeSkipped, ""
		if belowTriggerInSlice && res.logReason == "" {
			res.logReason = "below_threshold"
		} else if nothingMovable && res.logReason == "" {
			res.logReason = "nothing_movable"
		}
	}
	return res
}

// daemonCompactionGate coordinates the boot compaction with the runtime
// reclamation the retirement worker runs: nothing runs before the boot pass
// has finished (or was never going to run), one reclamation runs at a time,
// and a boot pass that hit its cap or deferred truncation leaves work owed.
type daemonCompactionGate struct {
	bootDone        atomic.Bool
	inFlight        atomic.Bool
	pendingReclaim  atomic.Bool // overall owed work (sliceOwed || truncateOwed) for HasPendingDrain
	pendingSlices   atomic.Bool // logical slice work owed during pending backlogs for HasPendingReclaim
	pendingTruncate atomic.Bool // Windows physical file truncation owed separately from logical page progress

	// Recent active-sequence stats for sustained page-reuse detection and
	// consecutive pending attempt-budget expiry escalation. Read/written only
	// while inFlight is held.
	lastObservedAt          time.Time
	lastObservedFree        int64
	lastObservedTotal       int64
	consecutiveReuseDrops   int
	consecutiveDeadlineBusy int
}

func (g *daemonCompactionGate) clearObserved() {
	if g == nil {
		return
	}
	g.lastObservedAt, g.lastObservedFree, g.lastObservedTotal, g.consecutiveReuseDrops = time.Time{}, 0, 0, 0
}

func applyIncrementalReclaimGate(parentCtx context.Context, mode string, gate *daemonCompactionGate, res *incrementalReclaimResult) {
	if gate == nil {
		return
	}
	if parentCtx.Err() != nil {
		gate.pendingReclaim.Store(false)
		gate.pendingSlices.Store(false)
		gate.pendingTruncate.Store(false)
		if mode != viewmetrics.ReclaimModeBoot {
			gate.clearObserved()
			gate.consecutiveDeadlineBusy = 0
		}
		return
	}
	more := res.moreWork()
	gate.pendingReclaim.Store(more)
	gate.pendingSlices.Store(res.sliceOwed)
	gate.pendingTruncate.Store(res.truncateOwed)
	if mode == viewmetrics.ReclaimModeBoot {
		return
	}
	if mode == viewmetrics.ReclaimModePending && res.deadlineDeferred {
		gate.consecutiveDeadlineBusy++
		res.consecutiveDeadlineBusy = gate.consecutiveDeadlineBusy
	} else {
		gate.consecutiveDeadlineBusy = 0
	}
	if mode == viewmetrics.ReclaimModePending && res.sliceOwed {
		if !res.preserveObserved && res.pageSize > 0 && res.afterTotalPages > 0 {
			gate.lastObservedAt = time.Now()
			gate.lastObservedFree = res.afterFreePages * res.pageSize
			gate.lastObservedTotal = res.afterTotalPages * res.pageSize
			gate.consecutiveReuseDrops = res.nextReuseDrops
		}
	} else {
		gate.clearObserved()
	}
}

func daemonPendingReclaimPressure(
	g graph.Store,
	lifecycle *indexer.CheckoutLifecycle,
	viewBuilds *indexer.ViewBuildGate,
	now time.Time,
	quietWindow time.Duration,
) string {
	var st indexer.ViewBuildGateStats
	if viewBuilds != nil {
		st = viewBuilds.Stats()
		if st.InteractiveQueued > 0 {
			return viewmetrics.ReclaimDeferForegroundPressure
		}
	}
	var busy string
	var last time.Time
	if lifecycle != nil {
		busy, last = lifecycle.ForegroundWork()
		if busy != "" {
			return viewmetrics.ReclaimDeferForegroundPressure
		}
	}
	ic, hasIC := g.(storeIncrementalCompactor)
	if hasIC {
		writeActive, writeLast := ic.ForegroundWriteActivity()
		if writeActive {
			return viewmetrics.ReclaimDeferForegroundPressure
		}
		if writeLast.After(last) {
			last = writeLast
		}
	}
	if viewBuilds != nil && (st.Active || st.BackgroundQueued > 0) {
		return viewmetrics.ReclaimDeferBuildPressure
	}
	if !last.IsZero() && now.Sub(last) < quietWindow {
		return viewmetrics.ReclaimDeferQuietWindow
	}
	if hasIC && ic.IncrementalVacuumWALOverBudget() {
		return viewmetrics.ReclaimDeferWALBudget
	}
	return ""
}

func runDaemonRuntimeReclaim(
	ctx context.Context,
	mode string,
	gate *daemonCompactionGate,
	g graph.Store,
	policy incrementalReclaimPolicy,
	pressure func() string,
	logger *zap.Logger,
) bool {
	if logger == nil {
		logger = zap.NewNop()
	}
	start := time.Now()
	emitEarly := func(outcome, reason string, err error, truncateOwed bool) bool {
		res := incrementalReclaimResult{
			mode: mode, outcome: outcome, deferralReason: reason,
			sliceOwed: outcome == viewmetrics.ReclaimOutcomeDeferred, truncateOwed: truncateOwed,
			elapsed: time.Since(start),
		}
		if outcome == viewmetrics.ReclaimOutcomeCanceled {
			res.markCanceled(err)
		}
		emitIncrementalReclaimResult(logger, res)
		return outcome == viewmetrics.ReclaimOutcomeDeferred
	}
	if gate != nil && !gate.bootDone.Load() {
		if ctx.Err() != nil {
			return emitEarly(viewmetrics.ReclaimOutcomeCanceled, "", ctx.Err(), false)
		}
		return emitEarly(viewmetrics.ReclaimOutcomeDeferred, viewmetrics.ReclaimDeferBootPending, nil, false)
	}
	if ctx.Err() != nil {
		return emitEarly(viewmetrics.ReclaimOutcomeCanceled, "", ctx.Err(), false)
	}
	if gate != nil {
		if !gate.inFlight.CompareAndSwap(false, true) {
			return emitEarly(viewmetrics.ReclaimOutcomeDeferred, viewmetrics.ReclaimDeferInFlight, nil, false)
		}
		defer gate.inFlight.Store(false)
	}
	if os.Getenv("GORTEX_SKIP_STORE_COMPACT") == "1" {
		res := incrementalReclaimResult{
			mode: mode, outcome: viewmetrics.ReclaimOutcomeSkipped,
			logMsg: "daemon: incremental store reclamation disabled (GORTEX_SKIP_STORE_COMPACT=1)", logReason: "disabled",
		}
		applyIncrementalReclaimGate(ctx, mode, gate, &res)
		res.elapsed = time.Since(start)
		emitIncrementalReclaimResult(logger, res)
		return false
	}
	if pressure != nil {
		if reason := pressure(); reason != "" {
			return emitEarly(viewmetrics.ReclaimOutcomeDeferred, reason, nil, gate != nil && gate.pendingTruncate.Load())
		}
	}
	attemptCtx := ctx
	if mode == viewmetrics.ReclaimModePending {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeout(ctx, incrementalVacuumPendingAttemptBudget)
		defer cancel()
	}
	res := maybeIncrementalReclaimAttemptContext(ctx, attemptCtx, mode, gate, g, policy, logger)
	applyIncrementalReclaimGate(ctx, mode, gate, &res)
	res.elapsed = time.Since(start)
	emitIncrementalReclaimResult(logger, res)
	if mode == viewmetrics.ReclaimModePending {
		return res.sliceOwed
	}
	return res.moreWork()
}

// runDaemonPostDrainReclaim is the retirement worker's OnDrain: one bounded
// 256-slice reclamation pass, deferred (true: try again at the next idle point)
// until boot compaction is done and while another pass runs.
func runDaemonPostDrainReclaim(ctx context.Context, gate *daemonCompactionGate, g graph.Store, logger *zap.Logger) bool {
	return runDaemonRuntimeReclaim(ctx, viewmetrics.ReclaimModeDrain, gate, g, defaultIncrementalReclaimPolicy(incrementalVacuumMaxSlicesPerPass), nil, logger)
}

// runDaemonPendingReclaim is the retirement worker's OnPendingReclaim: at most
// one short, time-bounded slice while retirement work stays pending, yielding
// to foreground/build pressure and sustained freelist page reuse.
func runDaemonPendingReclaim(
	ctx context.Context,
	gate *daemonCompactionGate,
	g graph.Store,
	lifecycle *indexer.CheckoutLifecycle,
	viewBuilds *indexer.ViewBuildGate,
	logger *zap.Logger,
) bool {
	return runDaemonRuntimeReclaim(ctx, viewmetrics.ReclaimModePending, gate, g, defaultIncrementalReclaimPolicy(1), func() string {
		return daemonPendingReclaimPressure(g, lifecycle, viewBuilds, time.Now(), incrementalVacuumPendingQuietWindow)
	}, logger)
}

// scheduleDaemonCompaction admits at most one owned task. Even the warmup's
// deferred memory-release tail finishes before it measures or rewrites the
// store. Cancellation and joining use the existing startup owner, so teardown
// cannot close the backend beneath the dedicated connection.
func scheduleDaemonCompaction(task, warmup *daemonWarmup, state *daemonState, logger *zap.Logger) bool {
	return scheduleDaemonCompactionWithGate(task, warmup, nil, state, logger)
}

// scheduleDaemonCompactionWithGate is scheduleDaemonCompaction that marks the
// gate's boot pass done when the task ends and leaves reclamation owed when
// the boot pass hit its cap.
func scheduleDaemonCompactionWithGate(task, warmup *daemonWarmup, gate *daemonCompactionGate, state *daemonState, logger *zap.Logger) bool {
	return task.start(func(ctx context.Context) {
		if gate != nil {
			defer gate.bootDone.Store(true)
		}
		// The retirement worker's passes wait for bootDone, so this pass runs
		// alone.
		warmup.wait()
		maybeCompactStoreWithGateContext(ctx, gate, state.graph, state.migratedStore, logger)
	})
}

func joinDaemonCompaction(task *daemonWarmup, logger *zap.Logger) {
	started := time.Now()
	logger.Info("daemon: shutdown phase start", zap.String("phase", "post_warmup_compaction"))
	task.wait()
	logger.Info("daemon: shutdown phase complete", zap.String("phase", "post_warmup_compaction"), zap.Duration("elapsed", time.Since(started)))
}
