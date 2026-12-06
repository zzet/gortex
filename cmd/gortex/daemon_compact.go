package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/platform"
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
	CompactStatsContext(ctx context.Context) (freeBytes, totalBytes int64, err error)
	IncrementalVacuumSliceContext(ctx context.Context, maxPages int) (reclaimedBytes, remainingFreeBytes int64, err error)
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
)

// incrementalVacuumSlicePause separates slices so interactive work queued
// behind one takes the writer before the next. A var only so tests can
// shorten it.
var incrementalVacuumSlicePause = 25 * time.Millisecond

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
	if logger == nil {
		logger = zap.NewNop()
	}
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
			return incrementalReclaimProbeFailed(ctx, "auto_vacuum mode", err, logger)
		}
		if mode == autoVacuumIncremental {
			_, moreWork = runIncrementalReclaimSlicesContext(ctx, ic, logger)
			return moreWork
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

// incrementalReclaimProbeFailed handles a failed mode or stats probe: nothing
// is owed once the context ended; otherwise the failure is treated as
// transient (a busy or briefly unavailable pool) and the work stays owed, so
// the next idle point retries it.
func incrementalReclaimProbeFailed(ctx context.Context, probe string, err error, logger *zap.Logger) (moreWork bool) {
	if ctx.Err() != nil {
		incrementalReclaimCanceled(logger, err)
		return false
	}
	logger.Info("daemon: incremental store reclamation deferred — store probe failed",
		zap.String("probe", probe), zap.Error(err))
	return true
}

// incrementalReclaimCanceled logs a pass that stopped for its context.
func incrementalReclaimCanceled(logger *zap.Logger, err error) {
	logger.Info("daemon: incremental store reclamation canceled", zap.Error(err))
}

// handleTruncateReclaimedResult classifies TruncateReclaimedFileContext's
// result: canceled when the context ended (whatever the error), retryBusy
// when the store deferred it, and neither for success or a non-fatal failure.
func handleTruncateReclaimedResult(ctx context.Context, err error, logger *zap.Logger) (retryBusy, canceled bool) {
	if ctx.Err() != nil {
		incrementalReclaimCanceled(logger, errors.Join(err, ctx.Err()))
		return false, true
	}
	if err == nil {
		return false, false
	}
	if errors.Is(err, store_sqlite.ErrMaintenanceBusy) {
		logger.Info("daemon: store file truncation deferred — the store was busy", zap.Error(err))
		return true, false
	}
	logger.Warn("daemon: store file truncation failed", zap.Error(err))
	return false, false
}

// maybeIncrementalReclaimStoreContext runs one bounded incremental
// reclamation pass on an INCREMENTAL store and reports whether more is owed.
// Any other store, the kill-switch, or a canceled context does nothing.
func maybeIncrementalReclaimStoreContext(ctx context.Context, g graph.Store, logger *zap.Logger) (reclaimedTotal int64, moreWork bool) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if ctx.Err() != nil {
		return 0, false
	}
	if os.Getenv("GORTEX_SKIP_STORE_COMPACT") == "1" {
		logger.Debug("daemon: incremental store reclamation disabled (GORTEX_SKIP_STORE_COMPACT=1)", zap.String("reason", "disabled"))
		return 0, false
	}
	ic, ok := g.(storeIncrementalCompactor)
	if !ok || ic.Path() == "" {
		return 0, false
	}
	mode, err := ic.AutoVacuumModeContext(ctx)
	if err != nil {
		return 0, incrementalReclaimProbeFailed(ctx, "auto_vacuum mode", err, logger)
	}
	if mode != autoVacuumIncremental {
		return 0, false
	}
	return runIncrementalReclaimSlicesContext(ctx, ic, logger)
}

// runIncrementalReclaimSlicesContext is one pass: bounded slices until the
// freelist is down to the cushion, a slice reclaims nothing, the store defers,
// or the pass cap is reached. Once the slices stop, the file's physical size
// is reconciled (Windows) and a WAL drain is requested — once per pass, never
// per slice.
func runIncrementalReclaimSlicesContext(ctx context.Context, ic storeIncrementalCompactor, logger *zap.Logger) (reclaimedTotal int64, moreWork bool) {
	free, total, err := ic.CompactStatsContext(ctx)
	if err != nil {
		return 0, incrementalReclaimProbeFailed(ctx, "compact stats", err, logger)
	}
	if free <= incrementalVacuumTriggerBytes {
		// A previous pass may have reclaimed pages whose file truncation was
		// deferred (Windows): finish it while the file is still oversized.
		wt, ok := ic.(storeWindowsFileTruncator)
		if !ok || total <= 0 {
			return 0, false
		}
		fi, statErr := os.Stat(ic.Path())
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return 0, false
			}
			return 0, incrementalReclaimProbeFailed(ctx, "store file size", statErr, logger)
		}
		if fi.Size() <= total+incrementalVacuumCushionBytes {
			return 0, false
		}
		retryBusy, _ := handleTruncateReclaimedResult(ctx, wt.TruncateReclaimedFileContext(ctx), logger)
		return 0, retryBusy
	}
	start := time.Now()
	remainingFree := free
	slices := 0
	deferred := false
	for i := 0; i < incrementalVacuumMaxSlicesPerPass; i++ {
		reclaimed, afterFree, err := ic.IncrementalVacuumSliceContext(ctx, incrementalVacuumSlicePages)
		if err != nil {
			// The context first: the lane wraps a cancellation in its
			// deferral error, and a canceled pass owes nothing.
			if ctx.Err() != nil {
				incrementalReclaimCanceled(logger, err)
				return reclaimedTotal, false
			}
			if errors.Is(err, store_sqlite.ErrMaintenanceBusy) {
				logger.Info("daemon: incremental store reclamation deferred — the store was busy",
					zap.String("reason", "busy"), zap.Int("slices", slices), zap.Error(err))
				deferred, moreWork = true, true
				break
			}
			logger.Warn("daemon: incremental store reclamation failed",
				zap.Int("slices", slices), zap.Int64("reclaimed_bytes", reclaimedTotal), zap.Error(err))
			return reclaimedTotal, false
		}
		// Account the committed slice before anything else can return.
		remainingFree = afterFree
		reclaimedTotal += reclaimed
		slices++
		if ctx.Err() != nil {
			incrementalReclaimCanceled(logger, ctx.Err())
			return reclaimedTotal, false
		}
		if reclaimed == 0 || remainingFree <= incrementalVacuumCushionBytes {
			// Done, or nothing movable is left: stop rather than retry pinned
			// pages forever.
			moreWork = false
			break
		}
		if i+1 < incrementalVacuumMaxSlicesPerPass {
			timer := time.NewTimer(incrementalVacuumSlicePause)
			select {
			case <-ctx.Done():
				timer.Stop()
				incrementalReclaimCanceled(logger, ctx.Err())
				return reclaimedTotal, false
			case <-timer.C:
			}
		}
	}
	if !deferred && slices == incrementalVacuumMaxSlicesPerPass && remainingFree > incrementalVacuumTriggerBytes {
		moreWork = true
	}
	if reclaimedTotal > 0 && ctx.Err() == nil {
		// Skipped after a deferral: the store just said it is busy, and the
		// next pass (moreWork) finishes both the slices and the truncation.
		if wt, ok := ic.(storeWindowsFileTruncator); ok && !deferred {
			retryBusy, canceled := handleTruncateReclaimedResult(ctx, wt.TruncateReclaimedFileContext(ctx), logger)
			if canceled {
				return reclaimedTotal, false
			}
			if retryBusy {
				moreWork = true
			}
		}
		if ds, ok := ic.(storeWALDrainScheduler); ok && ctx.Err() == nil {
			ds.ScheduleWALDrainIfOver("incremental_vacuum", incrementalVacuumTriggerBytes)
		}
	}
	if slices > 0 {
		logger.Info("daemon: incremental store reclamation finished",
			zap.Int64("reclaimed_bytes", reclaimedTotal),
			zap.Int64("remaining_free_bytes", remainingFree),
			zap.Int("slices", slices),
			zap.Bool("more_work", moreWork),
			zap.Duration("elapsed", time.Since(start)))
	}
	return reclaimedTotal, moreWork
}

// daemonCompactionGate coordinates the boot compaction with the runtime
// reclamation the retirement worker runs: nothing runs before the boot pass
// has finished (or was never going to run), one reclamation runs at a time,
// and a boot pass that hit its cap leaves the rest owed.
type daemonCompactionGate struct {
	bootDone       atomic.Bool
	inFlight       atomic.Bool
	pendingReclaim atomic.Bool
}

// runDaemonPostDrainReclaim is the retirement worker's OnDrain: one bounded
// reclamation pass, deferred (true: try again at the next idle point) until
// boot compaction is done and while another pass runs.
func runDaemonPostDrainReclaim(ctx context.Context, gate *daemonCompactionGate, g graph.Store, logger *zap.Logger) bool {
	if gate != nil {
		if !gate.bootDone.Load() {
			return true
		}
		if !gate.inFlight.CompareAndSwap(false, true) {
			return true
		}
		defer gate.inFlight.Store(false)
	}
	_, moreWork := maybeIncrementalReclaimStoreContext(ctx, g, logger)
	if gate != nil {
		gate.pendingReclaim.Store(moreWork)
	}
	return moreWork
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
		moreWork := maybeCompactStoreWithMoreWorkContext(ctx, state.graph, state.migratedStore, logger)
		if gate != nil && moreWork {
			gate.pendingReclaim.Store(true)
		}
	})
}

func joinDaemonCompaction(task *daemonWarmup, logger *zap.Logger) {
	started := time.Now()
	logger.Info("daemon: shutdown phase start", zap.String("phase", "post_warmup_compaction"))
	task.wait()
	logger.Info("daemon: shutdown phase complete", zap.String("phase", "post_warmup_compaction"), zap.Duration("elapsed", time.Since(started)))
}
