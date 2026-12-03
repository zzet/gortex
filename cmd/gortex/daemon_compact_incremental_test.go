package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

var (
	_ storeIncrementalCompactor = (*store_sqlite.Store)(nil)
	_ storeWALDrainScheduler    = (*store_sqlite.Store)(nil)
	_ storeWindowsFileTruncator = (*store_sqlite.Store)(nil)
)

// sliceResult is one scripted IncrementalVacuumSliceContext answer.
type sliceResult struct {
	reclaimed, afterFree int64
	err                  error
	cancel               bool // cancel the pass's context before answering
}

// incrementalStub is a store with the incremental capabilities, answering
// slices from a script (the last entry repeats).
type incrementalStub struct {
	graph.Store
	path        string
	free, total int64
	mode        int
	slices      []sliceResult
	sliceCalls  int
	cancel      context.CancelFunc

	modeErr    error
	statsErr   error
	statsBlock chan struct{} // closed when stats are read; the read then waits for ctx

	truncateErr    error
	truncateCancel bool
	truncateCalls  int
	drainCalls     int
	compacts       int
}

func (s *incrementalStub) Path() string                         { return s.path }
func (s *incrementalStub) CompactStats() (int64, int64)         { return s.free, s.total }
func (s *incrementalStub) CompactContext(context.Context) error { s.compacts++; return nil }
func (s *incrementalStub) AutoVacuumModeContext(ctx context.Context) (int, error) {
	if s.modeErr != nil {
		return 0, s.modeErr
	}
	return s.mode, nil
}
func (s *incrementalStub) CompactStatsContext(ctx context.Context) (int64, int64, error) {
	if s.statsBlock != nil {
		close(s.statsBlock)
		<-ctx.Done()
		return 0, 0, ctx.Err()
	}
	if s.statsErr != nil {
		return 0, 0, s.statsErr
	}
	return s.free, s.total, nil
}
func (s *incrementalStub) IncrementalVacuumSliceContext(context.Context, int) (int64, int64, error) {
	r := s.slices[min(s.sliceCalls, len(s.slices)-1)]
	s.sliceCalls++
	if r.cancel && s.cancel != nil {
		s.cancel()
	}
	return r.reclaimed, r.afterFree, r.err
}
func (s *incrementalStub) ScheduleWALDrainIfOver(string, int64) { s.drainCalls++ }
func (s *incrementalStub) TruncateReclaimedFileContext(context.Context) error {
	s.truncateCalls++
	if s.truncateCancel && s.cancel != nil {
		s.cancel()
	}
	return s.truncateErr
}

func shortenSlicePause(t *testing.T) {
	t.Helper()
	previous := incrementalVacuumSlicePause
	incrementalVacuumSlicePause = time.Microsecond
	t.Cleanup(func() { incrementalVacuumSlicePause = previous })
}

func newIncrementalStub(t *testing.T, free int64, slices ...sliceResult) *incrementalStub {
	t.Helper()
	return &incrementalStub{
		path:   filepath.Join(t.TempDir(), "store.sqlite"),
		free:   free,
		total:  int64(10) << 40, // far beyond any VACUUM headroom
		mode:   autoVacuumIncremental,
		slices: slices,
	}
}

func summaryRemaining(t *testing.T, logs *observer.ObservedLogs) int64 {
	t.Helper()
	entries := logs.FilterMessage("daemon: incremental store reclamation finished").All()
	if len(entries) != 1 {
		t.Fatalf("want one summary entry, got %d: %v", len(entries), logs.All())
	}
	return entries[0].ContextMap()["remaining_free_bytes"].(int64)
}

func TestMaybeCompactStore_IncrementalAndLegacyPaths(t *testing.T) {
	shortenSlicePause(t)
	t.Setenv("GORTEX_SKIP_STORE_COMPACT", "")
	const mib = int64(1) << 20

	t.Run("incremental reclaims without the VACUUM headroom gates", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib,
			sliceResult{reclaimed: 4 * mib, afterFree: 96 * mib},
			sliceResult{reclaimed: 4 * mib, afterFree: 60 * mib},
			sliceResult{reclaimed: 4 * mib, afterFree: 30 * mib},
		)
		core, logs := observer.New(zapcore.DebugLevel)
		more := maybeCompactStoreWithMoreWorkContext(t.Context(), stub, false, zap.New(core))
		if more || stub.sliceCalls != 3 || stub.compacts != 0 {
			t.Fatalf("more=%v slices=%d compacts=%d, want false/3/0", more, stub.sliceCalls, stub.compacts)
		}
		if stub.truncateCalls != 1 || stub.drainCalls != 1 {
			t.Fatalf("truncate=%d drain=%d, want once each per pass", stub.truncateCalls, stub.drainCalls)
		}
		if got := summaryRemaining(t, logs); got != 30*mib {
			t.Fatalf("remaining_free_bytes = %d", got)
		}
	})

	t.Run("guards", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 10 * mib})
		if maybeCompactStoreWithMoreWorkContext(t.Context(), stub, true, nil); stub.sliceCalls != 0 {
			t.Fatal("a migrated boot must not reclaim")
		}
		stub.path = ""
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); more || stub.sliceCalls != 0 {
			t.Fatal("a pathless store must not reclaim")
		}
		stub.path = filepath.Join(t.TempDir(), "s.sqlite")
		stub.mode = 0
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); more || stub.sliceCalls != 0 {
			t.Fatal("a legacy store must not take the incremental path at runtime")
		}
		stub.mode = autoVacuumIncremental
		t.Setenv("GORTEX_SKIP_STORE_COMPACT", "1")
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); more || stub.sliceCalls != 0 {
			t.Fatal("GORTEX_SKIP_STORE_COMPACT=1 must disable reclamation")
		}
		t.Setenv("GORTEX_SKIP_STORE_COMPACT", "")
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); more || stub.sliceCalls != 1 {
			t.Fatalf("nil logger pass: more=%v slices=%d", more, stub.sliceCalls)
		}
	})

	t.Run("busy deferral keeps progress and owes more", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib,
			sliceResult{reclaimed: 4 * mib, afterFree: 96 * mib},
			sliceResult{err: fmt.Errorf("%w: incremental_vacuum: writer wanted", store_sqlite.ErrMaintenanceBusy)},
		)
		core, logs := observer.New(zapcore.DebugLevel)
		_, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, zap.New(core))
		if !more {
			t.Fatal("a deferred pass must owe more work")
		}
		if e := logs.FilterMessage("daemon: incremental store reclamation deferred — the store was busy").All(); len(e) != 1 || e[0].Level != zapcore.InfoLevel {
			t.Fatalf("deferral log: %v", logs.All())
		}
		if got := summaryRemaining(t, logs); got != 96*mib {
			t.Fatalf("remaining_free_bytes = %d, want the last committed slice's", got)
		}
		if stub.truncateCalls != 0 || stub.drainCalls != 1 {
			t.Fatalf("truncate=%d drain=%d, want 0/1 after a deferral", stub.truncateCalls, stub.drainCalls)
		}
	})

	t.Run("cancellation wrapped as busy is a cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stub := newIncrementalStub(t, 100*mib,
			sliceResult{reclaimed: 4 * mib, afterFree: 96 * mib},
			sliceResult{err: fmt.Errorf("%w: lane occupied: %w", store_sqlite.ErrMaintenanceBusy, context.Canceled), cancel: true},
		)
		stub.cancel = cancel
		core, logs := observer.New(zapcore.DebugLevel)
		reclaimed, more := maybeIncrementalReclaimStoreContext(ctx, stub, zap.New(core))
		if more || reclaimed != 4*mib {
			t.Fatalf("more=%v reclaimed=%d, want false/4MiB", more, reclaimed)
		}
		if len(logs.FilterMessage("daemon: incremental store reclamation canceled").All()) != 1 {
			t.Fatalf("cancel log: %v", logs.All())
		}
		if stub.drainCalls != 0 || stub.truncateCalls != 0 {
			t.Fatalf("a canceled pass must not truncate or drain: %d/%d", stub.truncateCalls, stub.drainCalls)
		}
	})

	t.Run("real failure", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{err: errors.New("disk I/O error")})
		core, logs := observer.New(zapcore.DebugLevel)
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, zap.New(core)); more {
			t.Fatal("a failed pass must not loop")
		}
		if e := logs.FilterMessage("daemon: incremental store reclamation failed").All(); len(e) != 1 || e[0].Level != zapcore.WarnLevel {
			t.Fatalf("failure log: %v", logs.All())
		}
	})

	t.Run("pass cap owes more", func(t *testing.T) {
		stub := newIncrementalStub(t, 4096*mib, sliceResult{reclaimed: 4 * mib, afterFree: 2048 * mib})
		_, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil)
		if !more || stub.sliceCalls != incrementalVacuumMaxSlicesPerPass {
			t.Fatalf("more=%v slices=%d", more, stub.sliceCalls)
		}
		if stub.truncateCalls != 1 || stub.drainCalls != 1 {
			t.Fatalf("truncate=%d drain=%d, want once per pass, never per slice", stub.truncateCalls, stub.drainCalls)
		}
	})

	t.Run("pass cap with non-busy truncation failure still owes more", func(t *testing.T) {
		stub := newIncrementalStub(t, 4096*mib, sliceResult{reclaimed: 4 * mib, afterFree: 2048 * mib})
		stub.truncateErr = errors.New("truncate failed")
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); !more || stub.truncateCalls != 1 {
			t.Fatalf("more=%v truncate=%d", more, stub.truncateCalls)
		}
	})

	t.Run("nothing movable stops the pass", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 0, afterFree: 100 * mib})
		_, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil)
		if more || stub.sliceCalls != 1 || stub.truncateCalls != 0 || stub.drainCalls != 0 {
			t.Fatalf("more=%v slices=%d truncate=%d drain=%d", more, stub.sliceCalls, stub.truncateCalls, stub.drainCalls)
		}
	})

	t.Run("cancel during truncation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stub := newIncrementalStub(t, 4096*mib, sliceResult{reclaimed: 4 * mib, afterFree: 2048 * mib})
		stub.cancel, stub.truncateCancel = cancel, true
		if _, more := maybeIncrementalReclaimStoreContext(ctx, stub, nil); more || stub.drainCalls != 0 {
			t.Fatalf("more=%v drain=%d, want false/0", more, stub.drainCalls)
		}
	})

	t.Run("deferred windows truncation retries until it succeeds", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 20 * mib})
		stub.truncateErr = fmt.Errorf("%w: incremental_vacuum: read gate", store_sqlite.ErrMaintenanceBusy)
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); !more {
			t.Fatal("a busy truncation must owe a retry even with the freelist at the cushion")
		}
		// Next idle tick: the freelist is small but the file is still oversized.
		stub.free, stub.total = 20*mib, mib
		if err := os.WriteFile(stub.path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(stub.path, 40*mib); err != nil {
			t.Fatal(err)
		}
		stub.truncateErr = nil
		calls := stub.sliceCalls
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); more {
			t.Fatal("a completed truncation must clear the owed work")
		}
		if stub.truncateCalls != 2 || stub.sliceCalls != calls {
			t.Fatalf("truncate=%d slices=%d->%d, want a direct truncation and no slices", stub.truncateCalls, calls, stub.sliceCalls)
		}
	})

	t.Run("legacy store headroom hint", func(t *testing.T) {
		stub := &incrementalStub{
			path:  filepath.Join(t.TempDir(), "legacy.sqlite"),
			mode:  0,
			total: int64(2) << 50,
			free:  int64(1)<<50 + 1,
		}
		core, logs := observer.New(zapcore.DebugLevel)
		if more := maybeCompactStoreWithMoreWorkContext(t.Context(), stub, false, zap.New(core)); more {
			t.Fatal("the legacy path never owes incremental work")
		}
		msg := "daemon: legacy store compaction skipped — insufficient disk headroom for full VACUUM; free space or rebuild store to enable incremental auto_vacuum"
		if e := logs.FilterMessage(msg).All(); len(e) != 1 || e[0].Level != zapcore.InfoLevel {
			t.Fatalf("headroom hint: %v", logs.All())
		}
		if stub.compacts != 0 || stub.sliceCalls != 0 {
			t.Fatalf("compacts=%d slices=%d", stub.compacts, stub.sliceCalls)
		}
	})
}

func TestDaemonCompactionGateCoordination(t *testing.T) {
	shortenSlicePause(t)
	t.Setenv("GORTEX_SKIP_STORE_COMPACT", "")
	const mib = int64(1) << 20

	t.Run("waits for boot and runs one pass at a time", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 10 * mib})
		gate := &daemonCompactionGate{}
		if !runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) || stub.sliceCalls != 0 {
			t.Fatal("before boot compaction is done the pass must defer without running")
		}
		gate.bootDone.Store(true)
		gate.inFlight.Store(true)
		if !runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) || stub.sliceCalls != 0 {
			t.Fatal("a concurrent pass must defer without running")
		}
		gate.inFlight.Store(false)
		if runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) || stub.sliceCalls != 1 {
			t.Fatalf("pass: slices=%d", stub.sliceCalls)
		}
		if gate.inFlight.Load() {
			t.Fatal("the pass must release inFlight")
		}
	})

	t.Run("boot pass at its cap leaves reclamation owed", func(t *testing.T) {
		stub := newIncrementalStub(t, 4096*mib, sliceResult{reclaimed: 4 * mib, afterFree: 2048 * mib})
		gate := &daemonCompactionGate{}
		warmup, task := newDaemonWarmup(t.Context()), newDaemonWarmup(t.Context())
		t.Cleanup(func() { task.cancel(); warmup.cancel(); warmup.wait(); task.wait() })
		if !scheduleDaemonCompactionWithGate(task, warmup, gate, &daemonState{graph: stub}, zap.NewNop()) {
			t.Fatal("boot compaction not scheduled")
		}
		task.wait()
		if !gate.bootDone.Load() || !gate.pendingReclaim.Load() {
			t.Fatalf("bootDone=%v pendingReclaim=%v, want both", gate.bootDone.Load(), gate.pendingReclaim.Load())
		}
		// The retirement worker's continuation drains the rest.
		stub.slices = []sliceResult{{reclaimed: 4 * mib, afterFree: 10 * mib}}
		stub.sliceCalls = 0
		if runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) {
			t.Fatal("the continuation finished, nothing more is owed")
		}
		if gate.pendingReclaim.Load() {
			t.Fatal("pendingReclaim must clear once drained")
		}
	})

}

// A probe that fails while the daemon runs is transient (a busy or briefly
// unavailable pool): the work stays owed for the next idle point. Once the
// context ended nothing is owed.
func TestIncrementalReclaimProbeFailuresStayEligibleForRetry(t *testing.T) {
	shortenSlicePause(t)
	t.Setenv("GORTEX_SKIP_STORE_COMPACT", "")
	const mib = int64(1) << 20
	transient := errors.New("sql: database is locked")

	t.Run("mode probe", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 10 * mib})
		stub.modeErr = transient
		core, logs := observer.New(zapcore.DebugLevel)
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, zap.New(core)); !more || stub.sliceCalls != 0 {
			t.Fatalf("more=%v slices=%d, want true/0", more, stub.sliceCalls)
		}
		if e := logs.FilterMessage("daemon: incremental store reclamation deferred — store probe failed").All(); len(e) != 1 || e[0].Level != zapcore.InfoLevel {
			t.Fatalf("probe log: %v", logs.All())
		}
		if more := maybeCompactStoreWithMoreWorkContext(t.Context(), stub, false, nil); !more || stub.compacts != 0 {
			t.Fatalf("boot: more=%v compacts=%d, want owed work and no VACUUM on an unknown mode", more, stub.compacts)
		}
	})

	t.Run("stats probe", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 10 * mib})
		stub.statsErr = transient
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); !more || stub.sliceCalls != 0 {
			t.Fatalf("more=%v slices=%d, want true/0", more, stub.sliceCalls)
		}
		stub.statsErr = nil
		if _, more := maybeIncrementalReclaimStoreContext(t.Context(), stub, nil); more || stub.sliceCalls != 1 {
			t.Fatalf("retry: more=%v slices=%d, want the pass to run", more, stub.sliceCalls)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		stub := newIncrementalStub(t, 100*mib, sliceResult{})
		stub.modeErr = context.Canceled
		if _, more := maybeIncrementalReclaimStoreContext(ctx, stub, nil); more {
			t.Fatal("a canceled pass owes nothing")
		}
	})
}

// Shutdown joins the retirement worker before closing the store, so a reclaim
// probe stuck on an occupied pool must end with the worker's context.
func TestDeferredRetirementWorkerStopsWhileReclaimProbeWaitsOnBusyPool(t *testing.T) {
	t.Setenv("GORTEX_SKIP_STORE_COMPACT", "")
	stub := newIncrementalStub(t, 100<<20, sliceResult{})
	stub.statsBlock = make(chan struct{})
	gate := &daemonCompactionGate{}
	gate.bootDone.Store(true)
	retired := false
	worker := startDeferredRetirementWorkerForTest(t, func(context.Context) (int, bool, error) {
		if !retired {
			retired = true
			return 1, false, nil
		}
		return 0, false, nil
	}, time.Millisecond, 10*time.Millisecond)
	worker.idlePause = time.Hour
	worker.SetOnDrain(func(ctx context.Context) bool {
		return runDaemonPostDrainReclaim(ctx, gate, stub, nil)
	})
	worker.MarkReady()
	select {
	case <-stub.statsBlock:
	case <-time.After(5 * time.Second):
		t.Fatal("the post-drain reclaim never probed the store")
	}
	stopped := make(chan struct{})
	go func() { worker.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("worker shutdown waited on a busy-pool probe")
	}
	if gate.inFlight.Load() {
		t.Fatal("a canceled pass must release inFlight")
	}
}
