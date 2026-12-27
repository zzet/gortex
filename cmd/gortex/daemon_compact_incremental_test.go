package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/viewmetrics"
)

var (
	_ storeIncrementalCompactor = (*store_sqlite.Store)(nil)
	_ storeWALDrainScheduler    = (*store_sqlite.Store)(nil)
	_ storeWindowsFileTruncator = (*store_sqlite.Store)(nil)
)

// sliceResult is one scripted IncrementalVacuumSliceDetailContext answer.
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
	pageSize    int64
	free, total int64
	mode        int
	slices      []sliceResult
	sliceCalls  int
	cancel      context.CancelFunc

	modeErr    error
	statsErr   error
	statsBlock chan struct{} // closed when stats are read; the read then waits for ctx
	statsHook  func(context.Context) error

	writeActive       bool
	writeLast         time.Time
	walOverBudget     bool
	lastAllowWALReset bool
	sliceHook         func(ctx context.Context, maxPages int, minFreeBytes int64, allowWALReset bool) (store_sqlite.IncrementalVacuumSliceResult, error)

	truncateErr    error
	truncateCancel bool
	truncateHook   func(context.Context) error
	truncateCalls  int
	drainCalls     int
	compacts       int
}

func (s *incrementalStub) effectivePageSize() int64 {
	if s.pageSize > 0 {
		return s.pageSize
	}
	return 4096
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
func (s *incrementalStub) CompactPageStatsContext(ctx context.Context) (int64, int64, int64, error) {
	if s.statsBlock != nil {
		close(s.statsBlock)
		<-ctx.Done()
		return 0, 0, 0, ctx.Err()
	}
	if s.statsHook != nil {
		if err := s.statsHook(ctx); err != nil {
			return 0, 0, 0, err
		}
	}
	if s.statsErr != nil {
		return 0, 0, 0, s.statsErr
	}
	ps := s.effectivePageSize()
	return ps, s.total / ps, s.free / ps, nil
}
func (s *incrementalStub) IncrementalVacuumSliceDetailContext(ctx context.Context, maxPages int, minFreeBytes int64, allowWALReset bool) (store_sqlite.IncrementalVacuumSliceResult, error) {
	s.lastAllowWALReset = allowWALReset
	if s.sliceHook != nil {
		s.sliceCalls++
		return s.sliceHook(ctx, maxPages, minFreeBytes, allowWALReset)
	}
	var r sliceResult
	if len(s.slices) > 0 {
		r = s.slices[min(s.sliceCalls, len(s.slices)-1)]
	}
	s.sliceCalls++
	if r.cancel && s.cancel != nil {
		s.cancel()
	}
	if r.err != nil {
		return store_sqlite.IncrementalVacuumSliceResult{}, r.err
	}
	ps := s.effectivePageSize()
	beforeTotalPages := s.total / ps
	beforeFreePages := s.free / ps
	if r.reclaimed == 0 && minFreeBytes > 0 && r.afterFree <= minFreeBytes {
		return store_sqlite.IncrementalVacuumSliceResult{
			PageSize:           ps,
			BeforeTotalPages:   beforeTotalPages,
			BeforeFreePages:    r.afterFree / ps,
			AfterTotalPages:    beforeTotalPages,
			AfterFreePages:     r.afterFree / ps,
			ReclaimedBytes:     0,
			RemainingFreeBytes: r.afterFree,
		}, nil
	}
	s.total = max(int64(0), s.total-r.reclaimed)
	s.free = r.afterFree
	return store_sqlite.IncrementalVacuumSliceResult{
		PageSize:           ps,
		BeforeTotalPages:   beforeTotalPages,
		BeforeFreePages:    beforeFreePages,
		AfterTotalPages:    s.total / ps,
		AfterFreePages:     s.free / ps,
		ReclaimedBytes:     r.reclaimed,
		RemainingFreeBytes: r.afterFree,
	}, nil
}
func (s *incrementalStub) IncrementalVacuumWALOverBudget() bool {
	return s.walOverBudget
}
func (s *incrementalStub) ForegroundWriteActivity() (bool, time.Time) {
	return s.writeActive, s.writeLast
}
func (s *incrementalStub) ScheduleWALDrainIfOver(string, int64) { s.drainCalls++ }
func (s *incrementalStub) TruncateReclaimedFileContext(ctx context.Context) error {
	s.truncateCalls++
	if s.truncateCancel && s.cancel != nil {
		s.cancel()
	}
	if s.truncateHook != nil {
		return s.truncateHook(ctx)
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

	t.Run("migration boot reclaims incrementally and keeps interrupted work pending", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib,
			sliceResult{reclaimed: 4 * mib, afterFree: 96 * mib},
			sliceResult{err: store_sqlite.ErrMaintenanceBusy},
		)
		gate := &daemonCompactionGate{}
		maybeCompactStoreWithGateContext(t.Context(), gate, stub, true, nil)
		if stub.free != 96*mib || stub.compacts != 0 || !gate.pendingReclaim.Load() {
			t.Fatalf("free=%d compacts=%d pending=%v, want 96 MiB, no full VACUUM and a retry", stub.free, stub.compacts, gate.pendingReclaim.Load())
		}
	})

	t.Run("guards", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 10 * mib})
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
		if more := maybeCompactStoreWithMoreWorkContext(t.Context(), stub, true, nil); more || stub.sliceCalls != 0 {
			t.Fatal("GORTEX_SKIP_STORE_COMPACT=1 must disable reclamation on migration boots")
		}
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

	t.Run("unshrunk windows file keeps pendingReclaim until physical size shrinks", func(t *testing.T) {
		stub := newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 20 * mib})
		stub.truncateErr = fmt.Errorf("%w: incremental_vacuum: file did not shrink after checkpoint", store_sqlite.ErrMaintenanceBusy)
		gate := &daemonCompactionGate{}
		gate.bootDone.Store(true)

		if !runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) || !gate.pendingReclaim.Load() {
			t.Fatal("unshrunk file after pass must keep pendingReclaim and retry eligibility")
		}

		// Follow-up idle tick: freelist is below trigger, file is still oversized,
		// and truncation still reports unshrunk size.
		stub.free, stub.total = 20*mib, mib
		if err := os.WriteFile(stub.path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(stub.path, 40*mib); err != nil {
			t.Fatal(err)
		}
		if !runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) || !gate.pendingReclaim.Load() {
			t.Fatal("follow-up pass with unchanged file size must keep pendingReclaim")
		}

		// Once truncation actually shrinks the file and succeeds, debt clears.
		stub.truncateErr = nil
		if err := os.Truncate(stub.path, mib); err != nil {
			t.Fatal(err)
		}
		if runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) || gate.pendingReclaim.Load() {
			t.Fatal("completed truncation must clear pendingReclaim")
		}
	})

	t.Run("windows real store keeps pendingReclaim under external mapped view until released", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("NTFS ERROR_USER_MAPPED_FILE behavior is Windows-specific")
		}
		t.Setenv("GORTEX_SQLITE_MMAP_MB", "")
		path := filepath.Join(t.TempDir(), "daemon-reconcile.sqlite")
		s, err := store_sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		// Seed and evict enough rows to leave freelist pages (matching the
		// daemon's cushion) before simulating a post-WAL-reset oversized file.
		pad := make([]byte, 2048)
		for i := range pad {
			pad[i] = 'x'
		}
		nodes := make([]*graph.Node, 0, 100)
		for i := 0; i < 100; i++ {
			nodes = append(nodes, &graph.Node{
				ID:       fmt.Sprintf("p/evict.go::N%d", i),
				Kind:     graph.KindFunction,
				Name:     fmt.Sprintf("N%d", i),
				FilePath: "p/evict.go",
				Meta:     map[string]any{"pad": string(pad)},
			})
		}
		if err := s.AddBatchChecked(nodes, nil); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		s.AddNode(&graph.Node{ID: "p/keep.go::F", Kind: graph.KindFunction, Name: "F", FilePath: "p/keep.go"})
		s.EvictFile("p/evict.go")
		if err := s.CheckpointWAL(); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		freeBytes, logicalBytes := s.CompactStats()
		if freeBytes <= 0 {
			_ = s.Close()
			t.Fatalf("fixture freelist = %d, want > 0", freeBytes)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		oversized := logicalBytes + incrementalVacuumCushionBytes + 4*mib
		if err := os.Truncate(path, oversized); err != nil {
			t.Fatal(err)
		}
		s, err = store_sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })

		extDB, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		extClosed := false
		t.Cleanup(func() {
			if !extClosed {
				_ = extDB.Close()
			}
		})
		extDB.SetMaxOpenConns(1)
		if _, err := extDB.ExecContext(t.Context(), `PRAGMA mmap_size = 268435456`); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := extDB.QueryRowContext(t.Context(), `SELECT count(*) FROM nodes`).Scan(&count); err != nil {
			t.Fatal(err)
		}

		gate := &daemonCompactionGate{}
		gate.bootDone.Store(true)
		if !runDaemonPostDrainReclaim(t.Context(), gate, s, nil) || !gate.pendingReclaim.Load() {
			t.Fatal("real store under external mmap must keep pendingReclaim and retry eligibility")
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() != oversized {
			t.Fatalf("physical size under external mmap = %d, want unchanged %d", fi.Size(), oversized)
		}

		if err := extDB.Close(); err != nil {
			t.Fatal(err)
		}
		extClosed = true

		core, logs := observer.New(zapcore.DebugLevel)
		if runDaemonPostDrainReclaim(t.Context(), gate, s, zap.New(core)) || gate.pendingReclaim.Load() {
			t.Fatalf("retry after releasing external mmap must shrink the file and clear pendingReclaim; logs=%v", logs.All())
		}
		fi, err = os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() > logicalBytes {
			t.Fatalf("physical size after retry = %d, want <= %d", fi.Size(), logicalBytes)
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

func seedPaddedStoreNodes(tb testing.TB, s *store_sqlite.Store, prefix string, files, perFile int) {
	tb.Helper()
	pad := strings.Repeat("x", 2048)
	nodes := make([]*graph.Node, 0, files*perFile)
	for f := 0; f < files; f++ {
		path := fmt.Sprintf("%s/f%03d.go", prefix, f)
		for n := 0; n < perFile; n++ {
			nodes = append(nodes, &graph.Node{
				ID:       fmt.Sprintf("%s::N%d", path, n),
				Kind:     graph.KindFunction,
				Name:     fmt.Sprintf("N%d", n),
				FilePath: path,
				Meta:     map[string]any{"pad": pad},
			})
		}
	}
	if err := s.AddBatchChecked(nodes, nil); err != nil {
		tb.Fatalf("seed %s: %v", prefix, err)
	}
}

func TestDaemonPendingReclaimDisposableStoreConvergenceAndGuards(t *testing.T) {
	shortenSlicePause(t)
	t.Setenv("GORTEX_SKIP_STORE_COMPACT", "")
	const mib = int64(1) << 20

	t.Run("disposable incremental store converges under pending backlog and concurrent writer", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pending-converge.sqlite")
		s, err := store_sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		seedPaddedStoreNodes(t, s, "p", 50, 40)
		s.AddNode(&graph.Node{ID: "p/keep.go::F", Kind: graph.KindFunction, Name: "F", FilePath: "p/keep.go"})
		for f := 0; f < 40; f++ {
			s.EvictFile(fmt.Sprintf("p/f%03d.go", f))
		}
		if err := s.CheckpointWAL(); err != nil {
			t.Fatal(err)
		}
		policy := incrementalReclaimPolicy{
			triggerBytes: 256 << 10,
			cushionBytes: 128 << 10,
			slicePages:   32,
			maxSlices:    1,
		}
		ps, totalBefore, freeBefore, err := s.CompactPageStatsContext(t.Context())
		if err != nil || freeBefore*ps <= policy.triggerBytes*3 {
			t.Fatalf("fixture stats ps=%d total=%d free=%d err=%v", ps, totalBefore, freeBefore, err)
		}

		gate := &daemonCompactionGate{}
		gate.bootDone.Store(true)
		gate.pendingReclaim.Store(true)
		gate.pendingSlices.Store(true)

		metricsBefore := viewmetrics.Read()
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)

		var nextEvict atomic.Int32
		nextEvict.Store(40)
		var firstTurnDone atomic.Bool
		var fgWritten atomic.Bool
		var drainCalls atomic.Int32

		worker := startDeferredRetirementWorkerForTest(t, func(context.Context) (int, bool, error) {
			if idx := nextEvict.Add(1) - 1; idx < 45 {
				s.EvictFile(fmt.Sprintf("p/f%03d.go", idx))
				return 1, true, nil
			}
			return 0, true, nil
		}, 2*time.Millisecond, 10*time.Millisecond)
		worker.pendingReclaimInterval = 5 * time.Millisecond
		worker.SetHasPendingDrain(gate.pendingReclaim.Load)
		worker.SetHasPendingReclaim(gate.pendingSlices.Load)
		worker.SetOnDrain(func(context.Context) bool {
			drainCalls.Add(1)
			return false
		})
		worker.SetOnPendingReclaim(func(ctx context.Context) bool {
			more := runDaemonRuntimeReclaim(ctx, viewmetrics.ReclaimModePending, gate, s, policy, nil, logger)
			if !firstTurnDone.Swap(true) {
				s.AddNode(&graph.Node{ID: "p/fg.go::Live", Kind: graph.KindFunction, Name: "Live", FilePath: "p/fg.go"})
				fgWritten.Store(true)
			}
			return more
		})
		worker.MarkReady()

		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			freeNow, _, err := s.CompactStatsContext(t.Context())
			if err == nil && freeNow <= policy.triggerBytes && fgWritten.Load() && !gate.pendingSlices.Load() {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		worker.Stop()

		if drainCalls.Load() != 0 {
			t.Fatalf("OnDrain ran %d times while pending stayed true", drainCalls.Load())
		}
		if !fgWritten.Load() {
			t.Fatal("concurrent foreground writer did not complete between slices")
		}
		_, totalAfter, freeAfter, err := s.CompactPageStatsContext(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if freeAfter*ps > policy.triggerBytes || totalAfter >= totalBefore {
			t.Fatalf("store did not converge under pending=true: total %d->%d free %d->%d bytes (trigger=%d)",
				totalBefore, totalAfter, freeBefore*ps, freeAfter*ps, policy.triggerBytes)
		}
		if s.GetNode("p/keep.go::F") == nil || s.GetNode("p/fg.go::Live") == nil {
			t.Fatal("surviving or concurrently written nodes unreadable after pending reclaim")
		}
		finished := logs.FilterMessage("daemon: incremental store reclamation finished").All()
		if len(finished) < 2 {
			t.Fatalf("want multiple bounded 1-slice turns, got %d finished entries", len(finished))
		}
		firstCtx := finished[0].ContextMap()
		if gotSlices := firstCtx["slices"].(int64); gotSlices != 1 {
			t.Fatalf("first turn slices=%d, want 1", gotSlices)
		}
		beforePages := firstCtx["before_total_pages"].(int64)
		afterPages := firstCtx["after_total_pages"].(int64)
		if shrunk := beforePages - afterPages; shrunk <= 0 || shrunk > int64(policy.slicePages) {
			t.Fatalf("first turn shrank %d pages, want in (0, %d]", shrunk, policy.slicePages)
		}
		for _, field := range []string{
			"before_free_pages", "after_free_pages", "before_total_pages", "after_total_pages",
			"physical_shrunk_bytes", "deferral_reason", "slice_owed", "more_work", "elapsed",
		} {
			if _, ok := firstCtx[field]; !ok {
				t.Fatalf("structured log missing field %q: %v", field, firstCtx)
			}
		}
		metricsAfter := viewmetrics.Read()
		const attemptsKey = "views_incremental_reclaim_attempts_total{mode=pending,outcome=reclaimed}"
		if delta := metricsAfter.Counters[attemptsKey] - metricsBefore.Counters[attemptsKey]; delta < 2 {
			t.Fatalf("%s delta = %d, want >= 2", attemptsKey, delta)
		}
		if delta := metricsAfter.Counters[viewmetrics.IncrementalReclaimPagesTotal] - metricsBefore.Counters[viewmetrics.IncrementalReclaimPagesTotal]; delta <= 0 {
			t.Fatalf("pages reclaimed metric delta = %d, want > 0", delta)
		}
	})

	t.Run("guards", func(t *testing.T) {
		// At threshold (free <= trigger) skips with zero slices.
		gate := &daemonCompactionGate{}
		gate.bootDone.Store(true)
		stub := newIncrementalStub(t, incrementalVacuumTriggerBytes, sliceResult{reclaimed: 4 * mib, afterFree: 30 * mib})
		if more := runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil); more || stub.sliceCalls != 0 {
			t.Fatalf("at threshold: more=%v slices=%d, want false/0", more, stub.sliceCalls)
		}

		// Sustained page reuse strictly above trigger: >= 1 slice consumption defers.
		metricsBefore := viewmetrics.Read()
		stub = newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 96 * mib})
		if more := runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil); !more || stub.sliceCalls != 1 {
			t.Fatalf("seed turn: more=%v slices=%d, want true/1", more, stub.sliceCalls)
		}
		stub.free = 88 * mib // writes consumed 8 MiB (>= 4 MiB slice) while > 64 MiB
		core, logs := observer.New(zapcore.DebugLevel)
		if more := runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, zap.New(core)); !more || stub.sliceCalls != 1 {
			t.Fatalf("single-interval reuse: more=%v slices=%d, want true/1", more, stub.sliceCalls)
		}
		if e := logs.FilterMessage("daemon: incremental store reclamation attempt").All(); len(e) != 1 || e[0].ContextMap()["deferral_reason"] != viewmetrics.ReclaimDeferPageReuse {
			t.Fatalf("want page_reuse deferral log, got %v", logs.All())
		}
		const reuseKey = "views_incremental_reclaim_deferrals_total{reason=page_reuse}"
		if delta := viewmetrics.Read().Counters[reuseKey] - metricsBefore.Counters[reuseKey]; delta != 1 {
			t.Fatalf("%s delta = %d, want 1", reuseKey, delta)
		}

		// Consecutive sub-slice reductions (2 MiB then 2 MiB while > 64 MiB) defer.
		gate = &daemonCompactionGate{}
		gate.bootDone.Store(true)
		stub = newIncrementalStub(t, 100*mib,
			sliceResult{reclaimed: 4 * mib, afterFree: 96 * mib},
			sliceResult{reclaimed: 4 * mib, afterFree: 90 * mib},
		)
		if !runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || stub.sliceCalls != 1 {
			t.Fatalf("sub-slice turn 1: slices=%d", stub.sliceCalls)
		}
		stub.free = 94 * mib // first 2 MiB drop (< 4 MiB) still slices
		if !runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || stub.sliceCalls != 2 {
			t.Fatalf("sub-slice turn 2: slices=%d, want 2", stub.sliceCalls)
		}
		stub.free = 88 * mib // second consecutive 2 MiB drop while > 64 MiB defers
		if !runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || stub.sliceCalls != 2 {
			t.Fatalf("sub-slice turn 3 must defer on consecutive reuse: slices=%d", stub.sliceCalls)
		}

		// OnDrain between pending turns clears baseline so next pending turn slices.
		stub.slices = []sliceResult{{reclaimed: 4 * mib, afterFree: 84 * mib}}
		stub.sliceCalls = 0
		if !runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) {
			t.Fatal("OnDrain over cap should owe more")
		}
		stub.free = 80 * mib
		stub.slices = []sliceResult{{reclaimed: 4 * mib, afterFree: 76 * mib}}
		stub.sliceCalls = 0
		if !runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || stub.sliceCalls != 1 {
			t.Fatalf("pending turn after OnDrain must not false-trigger page_reuse: slices=%d", stub.sliceCalls)
		}

		// Early pressure WAL-budget deferral skips slicing/reset at Debug level;
		// once cleared, pending passes allowWALReset=false while drain passes allowWALReset=true.
		gate = &daemonCompactionGate{}
		gate.bootDone.Store(true)
		stub = newIncrementalStub(t, 100*mib,
			sliceResult{err: fmt.Errorf("%w: incremental_vacuum: wal budget exceeded", store_sqlite.ErrMaintenanceBusy)},
			sliceResult{reclaimed: 4 * mib, afterFree: 30 * mib},
		)
		stub.walOverBudget = true
		walBefore := viewmetrics.Read().Counters["views_incremental_reclaim_deferrals_total{reason=wal_budget}"]
		core, logs = observer.New(zapcore.DebugLevel)
		if !runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, zap.New(core)) || stub.sliceCalls != 0 {
			t.Fatalf("pressure wal_budget deferral must owe more without slicing: slices=%d", stub.sliceCalls)
		}
		if delta := viewmetrics.Read().Counters["views_incremental_reclaim_deferrals_total{reason=wal_budget}"] - walBefore; delta != 1 {
			t.Fatalf("pressure wal_budget deferral metric delta = %d, want 1", delta)
		}
		if entries := logs.All(); len(entries) != 1 || entries[0].Level != zapcore.DebugLevel || entries[0].ContextMap()["deferral_reason"] != viewmetrics.ReclaimDeferWALBudget {
			t.Fatalf("pressure wal_budget deferral must log at Debug, got %v", entries)
		}
		// Store-level TOCTOU wal_budget refusal still classifies as wal_budget and resumes cleanly once cleared.
		stub.walOverBudget = false
		walBefore = viewmetrics.Read().Counters["views_incremental_reclaim_deferrals_total{reason=wal_budget}"]
		if !runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) {
			t.Fatal("store-level wal_budget deferral must owe more")
		}
		if stub.lastAllowWALReset {
			t.Fatal("pending mode must call IncrementalVacuumSliceDetailContext with allowWALReset=false")
		}
		if delta := viewmetrics.Read().Counters["views_incremental_reclaim_deferrals_total{reason=wal_budget}"] - walBefore; delta != 1 {
			t.Fatalf("store-level wal_budget deferral metric delta = %d, want 1", delta)
		}
		if runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || stub.sliceCalls != 2 || stub.lastAllowWALReset {
			t.Fatalf("after WAL clears, pending turn must resume with allowWALReset=false: slices=%d allowWALReset=%v", stub.sliceCalls, stub.lastAllowWALReset)
		}
		stub.free = 100 * mib
		stub.slices = []sliceResult{{reclaimed: 4 * mib, afterFree: 30 * mib}}
		stub.sliceCalls = 0
		if runDaemonPostDrainReclaim(t.Context(), gate, stub, nil) || !stub.lastAllowWALReset {
			t.Fatalf("drain mode must pass allowWALReset=true: allowWALReset=%v", stub.lastAllowWALReset)
		}

		// Before bootDone defers with boot_pending; GORTEX_SKIP_STORE_COMPACT=1 clears debt even under pressure.
		gate = &daemonCompactionGate{}
		gate.pendingReclaim.Store(true)
		gate.pendingTruncate.Store(true)
		stub = newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 30 * mib})
		if !runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || stub.sliceCalls != 0 {
			t.Fatal("before bootDone must defer without slicing")
		}
		gate.bootDone.Store(true)
		stub.writeActive = true
		t.Setenv("GORTEX_SKIP_STORE_COMPACT", "1")
		if runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || gate.pendingReclaim.Load() || gate.pendingTruncate.Load() {
			t.Fatal("GORTEX_SKIP_STORE_COMPACT=1 must clear owed debt even while busy")
		}
		t.Setenv("GORTEX_SKIP_STORE_COMPACT", "")
		stub.writeActive = false

		// Foreground/build pressure + quiet window including primary-checkout AnnounceWrite (no CheckoutCoordinator).
		viewBuilds := indexer.NewViewBuildGate()
		viewBuilds.Open()
		releaseBg, err := viewBuilds.Acquire(t.Context(), indexer.ViewBuildBackground)
		if err != nil {
			t.Fatal(err)
		}
		if got := daemonPendingReclaimPressure(stub, nil, viewBuilds, time.Now(), 20*time.Second); got != viewmetrics.ReclaimDeferBuildPressure {
			t.Fatalf("active background build pressure = %q, want %q", got, viewmetrics.ReclaimDeferBuildPressure)
		}
		iqCtx, cancelIQ := context.WithCancel(t.Context())
		iqDone := make(chan struct{})
		go func() {
			defer close(iqDone)
			if rel, err := viewBuilds.Acquire(iqCtx, indexer.ViewBuildInteractive); err == nil {
				rel()
			}
		}()
		for viewBuilds.Stats().InteractiveQueued == 0 {
			time.Sleep(time.Millisecond)
		}
		if got := daemonPendingReclaimPressure(stub, nil, viewBuilds, time.Now(), 20*time.Second); got != viewmetrics.ReclaimDeferForegroundPressure {
			t.Fatalf("queued interactive pressure = %q, want %q", got, viewmetrics.ReclaimDeferForegroundPressure)
		}
		cancelIQ()
		<-iqDone
		releaseBg()

		realStore, err := store_sqlite.Open(filepath.Join(t.TempDir(), "announce.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = realStore.Close() })
		releaseWrite := realStore.AnnounceWrite()
		if got := daemonPendingReclaimPressure(realStore, nil, viewBuilds, time.Now(), 20*time.Second); got != viewmetrics.ReclaimDeferForegroundPressure {
			releaseWrite()
			t.Fatalf("active primary AnnounceWrite pressure = %q, want %q", got, viewmetrics.ReclaimDeferForegroundPressure)
		}
		releaseWrite()
		if got := daemonPendingReclaimPressure(realStore, nil, viewBuilds, time.Now(), 20*time.Second); got != viewmetrics.ReclaimDeferQuietWindow {
			t.Fatalf("released primary AnnounceWrite quiet window = %q, want %q", got, viewmetrics.ReclaimDeferQuietWindow)
		}
		if got := daemonPendingReclaimPressure(realStore, nil, viewBuilds, time.Now().Add(21*time.Second), 20*time.Second); got != "" {
			t.Fatalf("after quiet window pressure = %q, want empty", got)
		}

		// nothing_movable on pending policy (maxSlices=1) returns moreWork=false; legacy auto_vacuum=NONE skips.
		stub = newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 0, afterFree: 100 * mib})
		if runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || stub.sliceCalls != 1 {
			t.Fatalf("nothing_movable on pending must return false: slices=%d", stub.sliceCalls)
		}
		stub = newIncrementalStub(t, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 30 * mib})
		stub.mode = 0
		if runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || stub.compacts != 0 || stub.sliceCalls != 0 {
			t.Fatalf("legacy store at runtime: compacts=%d slices=%d", stub.compacts, stub.sliceCalls)
		}
	})

	t.Run("pending attempt budget and busy-probe shutdown", func(t *testing.T) {
		prevBudget := incrementalVacuumPendingAttemptBudget
		incrementalVacuumPendingAttemptBudget = 40 * time.Millisecond
		t.Cleanup(func() { incrementalVacuumPendingAttemptBudget = prevBudget })

		stub := newIncrementalStub(t, 100*mib, sliceResult{})
		stub.statsBlock = make(chan struct{})
		gate := &daemonCompactionGate{}
		gate.bootDone.Store(true)
		core, logs := observer.New(zapcore.DebugLevel)
		start := time.Now()
		more := runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, zap.New(core))
		if !more || !gate.pendingReclaim.Load() {
			t.Fatalf("budget expiry must keep moreWork=true while parent alive: more=%v pending=%v", more, gate.pendingReclaim.Load())
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("budget expiry stalled for %s", elapsed)
		}
		if warns := logs.FilterLevelExact(zapcore.WarnLevel).All(); len(warns) != 0 {
			t.Fatalf("first pending budget expiry must not log Warn: %v", warns)
		}
		if entries := logs.FilterLevelExact(zapcore.InfoLevel).All(); len(entries) != 1 ||
			entries[0].ContextMap()["deferral_reason"] != viewmetrics.ReclaimDeferBusy ||
			entries[0].ContextMap()["consecutive_deadline_deferrals"].(int64) != 1 {
			t.Fatalf("want Info busy deferral log with consecutive_deadline_deferrals=1, got %v", logs.All())
		}

		// Repeated pending deadline hits escalate to Warn on the 3rd consecutive timeout and reset on success.
		for turn := 2; turn <= 3; turn++ {
			stub.statsBlock = make(chan struct{})
			core, logs = observer.New(zapcore.DebugLevel)
			if !runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, zap.New(core)) {
				t.Fatalf("deadline turn %d must keep moreWork=true", turn)
			}
			wantLevel := zapcore.InfoLevel
			if turn == 3 {
				wantLevel = zapcore.WarnLevel
			}
			if entries := logs.FilterLevelExact(wantLevel).All(); len(entries) != 1 ||
				entries[0].ContextMap()["consecutive_deadline_deferrals"].(int64) != int64(turn) {
				t.Fatalf("deadline turn %d want level=%v consecutive=%d, got %v", turn, wantLevel, turn, logs.All())
			}
		}
		stub.statsBlock = nil
		stub.slices = []sliceResult{{reclaimed: 4 * mib, afterFree: 30 * mib}}
		if runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil) || gate.consecutiveDeadlineBusy != 0 {
			t.Fatalf("successful turn must reset consecutiveDeadlineBusy, got %d", gate.consecutiveDeadlineBusy)
		}

		// A genuine non-deadline error returning right as attemptCtx expires must classify as error (Warn), not busy.
		errStub := newIncrementalStub(t, 100*mib)
		errStub.sliceHook = func(ctx context.Context, _ int, _ int64, _ bool) (store_sqlite.IncrementalVacuumSliceResult, error) {
			<-ctx.Done()
			return store_sqlite.IncrementalVacuumSliceResult{}, errors.New("disk I/O error")
		}
		core, logs = observer.New(zapcore.DebugLevel)
		if more := runDaemonPendingReclaim(t.Context(), gate, errStub, nil, nil, zap.New(core)); more {
			t.Fatal("genuine slice error at attempt deadline must not loop as busy")
		}
		if warns := logs.FilterLevelExact(zapcore.WarnLevel).All(); len(warns) != 1 || warns[0].ContextMap()["outcome"] != viewmetrics.ReclaimOutcomeError {
			t.Fatalf("genuine slice error at deadline must log Warn with outcome=error, got %v", logs.All())
		}

		// A genuine non-deadline probe error at attemptCtx expiry must classify as probe_failed, not budget busy.
		probeErrStub := newIncrementalStub(t, 100*mib)
		probeErrStub.statsHook = func(ctx context.Context) error {
			<-ctx.Done()
			return errors.New("disk I/O error")
		}
		core, logs = observer.New(zapcore.DebugLevel)
		if more := runDaemonPendingReclaim(t.Context(), gate, probeErrStub, nil, nil, zap.New(core)); !more {
			t.Fatal("probe error must keep retry eligibility")
		}
		if entries := logs.FilterMessage("daemon: incremental store reclamation deferred — store probe failed").All(); len(entries) != 1 ||
			entries[0].ContextMap()["deferral_reason"] != viewmetrics.ReclaimDeferProbeFailed {
			t.Fatalf("genuine probe error at deadline must classify as probe_failed, got %v", logs.All())
		}

		// Shutdown cancels and joins promptly and releases inFlight.
		incrementalVacuumPendingAttemptBudget = 5 * time.Second
		stub2 := newIncrementalStub(t, 100*mib, sliceResult{})
		stub2.statsBlock = make(chan struct{})
		gate2 := &daemonCompactionGate{}
		gate2.bootDone.Store(true)
		worker := startDeferredRetirementWorkerForTest(t, func(context.Context) (int, bool, error) {
			return 1, true, nil
		}, time.Millisecond, 10*time.Millisecond)
		worker.SetOnPendingReclaim(func(ctx context.Context) bool {
			return runDaemonPendingReclaim(ctx, gate2, stub2, nil, nil, nil)
		})
		worker.MarkReady()
		select {
		case <-stub2.statsBlock:
		case <-time.After(5 * time.Second):
			t.Fatal("pending reclaim never entered blocked stats probe")
		}
		stopped := make(chan struct{})
		go func() { worker.Stop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("worker.Stop did not cancel and join blocked pending probe")
		}
		if gate2.inFlight.Load() {
			t.Fatal("inFlight must be released after worker shutdown")
		}
	})

	t.Run("windows physical truncation debt separation", func(t *testing.T) {
		makeFileStub := func(t *testing.T, physSize, total, free int64, slices ...sliceResult) *incrementalStub {
			t.Helper()
			stub := newIncrementalStub(t, free, slices...)
			stub.total = total
			if err := os.WriteFile(stub.path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(stub.path, physSize); err != nil {
				t.Fatal(err)
			}
			return stub
		}

		// Pending turns never run read-gate-closing Windows truncation: a terminal
		// slice drops free <= trigger, clears pendingSlices (stopping 10s pending
		// polling), and preserves pendingTruncate + pendingReclaim for OnDrain.
		gate := &daemonCompactionGate{}
		gate.bootDone.Store(true)
		stub := makeFileStub(t, 100*mib, 100*mib, 66*mib, sliceResult{reclaimed: 4 * mib, afterFree: 62 * mib})
		stub.truncateHook = func(context.Context) error { return os.Truncate(stub.path, stub.total) }
		core, logs := observer.New(zapcore.DebugLevel)
		if more := runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, zap.New(core)); more || stub.truncateCalls != 0 {
			t.Fatalf("terminal pending slice must skip truncation and stop pending polling: more=%v truncateCalls=%d", more, stub.truncateCalls)
		}
		if entries := logs.FilterMessage("daemon: incremental store reclamation finished").All(); len(entries) != 1 ||
			entries[0].ContextMap()["slice_owed"] != false || entries[0].ContextMap()["truncate_owed"] != true {
			t.Fatalf("terminal pending slice log: %v", logs.All())
		}
		if gate.pendingSlices.Load() || !gate.pendingTruncate.Load() || !gate.pendingReclaim.Load() {
			t.Fatalf("gate after terminal pending slice: slices=%v truncate=%v reclaim=%v, want false/true/true",
				gate.pendingSlices.Load(), gate.pendingTruncate.Load(), gate.pendingReclaim.Load())
		}

		// A below-trigger pending probe while truncateOwed stays true also skips truncation
		// without re-enabling pending polling, then OnDrain reconciles the physical file.
		if more := runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil); more || stub.truncateCalls != 0 ||
			gate.pendingSlices.Load() || !gate.pendingTruncate.Load() || !gate.pendingReclaim.Load() {
			t.Fatalf("below-trigger pending probe: more=%v truncate=%d slices=%v pendingTruncate=%v pendingReclaim=%v",
				more, stub.truncateCalls, gate.pendingSlices.Load(), gate.pendingTruncate.Load(), gate.pendingReclaim.Load())
		}
		physMetricsBefore := viewmetrics.Read().Counters[viewmetrics.IncrementalReclaimPhysicalBytesTotal]
		core, logs = observer.New(zapcore.DebugLevel)
		if more := runDaemonPostDrainReclaim(t.Context(), gate, stub, zap.New(core)); more || stub.truncateCalls != 1 ||
			gate.pendingTruncate.Load() || gate.pendingReclaim.Load() {
			t.Fatalf("OnDrain reconcile: more=%v truncate=%d pendingTruncate=%v pendingReclaim=%v",
				more, stub.truncateCalls, gate.pendingTruncate.Load(), gate.pendingReclaim.Load())
		}
		if entries := logs.FilterMessage("daemon: incremental store reclamation truncated").All(); len(entries) != 1 ||
			entries[0].ContextMap()["physical_shrunk_bytes"].(int64) != 4*mib {
			t.Fatalf("OnDrain reconcile log: %v", logs.All())
		}
		if delta := viewmetrics.Read().Counters[viewmetrics.IncrementalReclaimPhysicalBytesTotal] - physMetricsBefore; delta != 4*mib {
			t.Fatalf("OnDrain physical bytes metric delta=%d, want %d", delta, 4*mib)
		}

		// Multi-slice pending sequence accumulates overhang with zero pending truncations,
		// survives nothing_movable without polling, and reconciles cleanly on OnDrain.
		gate = &daemonCompactionGate{}
		gate.bootDone.Store(true)
		const physStart = 200 * mib
		stub = makeFileStub(t, physStart, physStart, 100*mib, sliceResult{reclaimed: 4 * mib, afterFree: 96 * mib})
		stub.truncateHook = func(context.Context) error { return os.Truncate(stub.path, stub.total) }
		if more := runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil); !more || stub.truncateCalls != 0 ||
			!gate.pendingSlices.Load() || !gate.pendingTruncate.Load() {
			t.Fatalf("pending slice 1: more=%v truncate=%d slices=%v pendingTruncate=%v",
				more, stub.truncateCalls, gate.pendingSlices.Load(), gate.pendingTruncate.Load())
		}
		stub.slices = []sliceResult{{reclaimed: 0, afterFree: stub.free}}
		stub.sliceCalls = 0
		if more := runDaemonPendingReclaim(t.Context(), gate, stub, nil, nil, nil); more || stub.truncateCalls != 0 ||
			gate.pendingSlices.Load() || !gate.pendingTruncate.Load() || !gate.pendingReclaim.Load() {
			t.Fatalf("pending nothing_movable: more=%v truncate=%d slices=%v pendingTruncate=%v pendingReclaim=%v",
				more, stub.truncateCalls, gate.pendingSlices.Load(), gate.pendingTruncate.Load(), gate.pendingReclaim.Load())
		}

		// Multi-slice busy deferral in OnDrain retains newly created overhang without truncating while busy.
		gate = &daemonCompactionGate{}
		gate.bootDone.Store(true)
		stub = makeFileStub(t, 200*mib, 200*mib, 100*mib,
			sliceResult{reclaimed: 4 * mib, afterFree: 96 * mib},
			sliceResult{err: fmt.Errorf("%w: incremental_vacuum: writer wanted", store_sqlite.ErrMaintenanceBusy)},
		)
		if more := runDaemonPostDrainReclaim(t.Context(), gate, stub, nil); !more || stub.truncateCalls != 0 || !gate.pendingTruncate.Load() {
			t.Fatalf("busy multi-slice overhang: more=%v truncate=%d pendingTruncate=%v, want true/0/true", more, stub.truncateCalls, gate.pendingTruncate.Load())
		}

		// Drain truncation refusal refreshes post-truncation logical page counts and retries on next drain.
		gate = &daemonCompactionGate{}
		gate.bootDone.Store(true)
		stub = makeFileStub(t, 120*mib, 120*mib, 80*mib, sliceResult{reclaimed: 4 * mib, afterFree: 20 * mib})
		stub.truncateHook = func(context.Context) error {
			stub.total -= 4096
			return fmt.Errorf("%w: incremental_vacuum: file did not shrink after checkpoint", store_sqlite.ErrMaintenanceBusy)
		}
		core, logs = observer.New(zapcore.DebugLevel)
		if more := runDaemonPostDrainReclaim(t.Context(), gate, stub, zap.New(core)); !more || !gate.pendingTruncate.Load() || gate.pendingSlices.Load() {
			t.Fatalf("drain truncation refusal: more=%v pendingTruncate=%v pendingSlices=%v", more, gate.pendingTruncate.Load(), gate.pendingSlices.Load())
		}
		drainLog := logs.FilterMessage("daemon: incremental store reclamation finished").All()[0].ContextMap()
		if gotAfter, wantAfter := drainLog["after_total_pages"].(int64), (120*mib-4*mib-4096)/4096; gotAfter != wantAfter {
			t.Fatalf("drain refusal after_total_pages=%d, want refreshed %d", gotAfter, wantAfter)
		}
		if drainLog["deferral_reason"] != viewmetrics.ReclaimDeferTruncateBusy {
			t.Fatalf("drain refusal deferral_reason=%v, want truncate_busy", drainLog["deferral_reason"])
		}
		stub.sliceCalls = 0
		stub.truncateHook = func(context.Context) error { return os.Truncate(stub.path, stub.total) }
		physMetricsBefore = viewmetrics.Read().Counters[viewmetrics.IncrementalReclaimPhysicalBytesTotal]
		core, logs = observer.New(zapcore.DebugLevel)
		if more := runDaemonPostDrainReclaim(t.Context(), gate, stub, zap.New(core)); more || stub.sliceCalls != 0 || stub.truncateCalls != 2 {
			t.Fatalf("drain direct retry: more=%v slices=%d truncate=%d", more, stub.sliceCalls, stub.truncateCalls)
		}
		wantShrink := 120*mib - stub.total
		if entries := logs.FilterMessage("daemon: incremental store reclamation truncated").All(); len(entries) != 1 ||
			entries[0].ContextMap()["physical_shrunk_bytes"].(int64) != wantShrink {
			t.Fatalf("drain direct retry log: %v", logs.All())
		}
		if delta := viewmetrics.Read().Counters[viewmetrics.IncrementalReclaimPhysicalBytesTotal] - physMetricsBefore; delta != wantShrink {
			t.Fatalf("drain retry physical bytes metric delta=%d, want %d", delta, wantShrink)
		}

		// Zero-shrink nil truncation on drain reports skipped, not truncated.
		gate = &daemonCompactionGate{}
		gate.bootDone.Store(true)
		gate.pendingTruncate.Store(true)
		stub = makeFileStub(t, 40*mib, 30*mib, 20*mib)
		stub.truncateErr = nil // returns nil without shrinking file
		physMetricsBefore = viewmetrics.Read().Counters[viewmetrics.IncrementalReclaimPhysicalBytesTotal]
		core, logs = observer.New(zapcore.DebugLevel)
		if more := runDaemonPostDrainReclaim(t.Context(), gate, stub, zap.New(core)); more {
			t.Fatal("zero-shrink nil truncation must clear owed work")
		}
		if len(logs.FilterMessage("daemon: incremental store reclamation truncated").All()) != 0 {
			t.Fatalf("zero-shrink nil truncation must not log truncated: %v", logs.All())
		}
		if entries := logs.FilterMessage("daemon: incremental store reclamation attempt").All(); len(entries) != 1 || entries[0].ContextMap()["outcome"] != viewmetrics.ReclaimOutcomeSkipped {
			t.Fatalf("zero-shrink nil truncation must report skipped: %v", logs.All())
		}
		if delta := viewmetrics.Read().Counters[viewmetrics.IncrementalReclaimPhysicalBytesTotal] - physMetricsBefore; delta != 0 {
			t.Fatalf("zero-shrink nil truncation must not attribute physical bytes: delta=%d", delta)
		}
	})

	t.Run("worker yields to primary edits and resumes after quiet window", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "edit-contention.sqlite")
		s, err := store_sqlite.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		seedPaddedStoreNodes(t, s, "e", 60, 40)
		s.AddNode(&graph.Node{ID: "e/keep.go::F", Kind: graph.KindFunction, Name: "F", FilePath: "e/keep.go"})
		for f := 0; f < 50; f++ {
			s.EvictFile(fmt.Sprintf("e/f%03d.go", f))
		}
		if err := s.CheckpointWAL(); err != nil {
			t.Fatal(err)
		}
		policy := incrementalReclaimPolicy{
			triggerBytes: 256 << 10,
			cushionBytes: 128 << 10,
			slicePages:   64,
			maxSlices:    1,
		}
		const testQuietWindow = 80 * time.Millisecond
		gate := &daemonCompactionGate{}
		gate.bootDone.Store(true)
		gate.pendingReclaim.Store(true)
		gate.pendingSlices.Store(true)

		var slicesRun atomic.Int32
		firstSlice := make(chan struct{})
		var firstSliceOnce sync.Once
		metricsBefore := viewmetrics.Read()
		worker := startDeferredRetirementWorkerForTest(t, func(context.Context) (int, bool, error) {
			return 0, true, nil
		}, 2*time.Millisecond, 10*time.Millisecond)
		worker.pendingReclaimInterval = 5 * time.Millisecond
		worker.SetHasPendingDrain(gate.pendingReclaim.Load)
		worker.SetHasPendingReclaim(gate.pendingSlices.Load)
		worker.SetOnPendingReclaim(func(ctx context.Context) bool {
			more := runDaemonRuntimeReclaim(ctx, viewmetrics.ReclaimModePending, gate, s, policy, func() string {
				return daemonPendingReclaimPressure(s, nil, nil, time.Now(), testQuietWindow)
			}, zap.NewNop())
			if slicesRun.Add(1) == 1 {
				firstSliceOnce.Do(func() { close(firstSlice) })
			}
			return more
		})
		worker.MarkReady()
		defer worker.Stop()

		select {
		case <-firstSlice:
		case <-time.After(5 * time.Second):
			t.Fatal("pending reclaim worker never started slicing")
		}

		// Drive a burst of real primary-checkout edits while the worker is active.
		var maxEditWait time.Duration
		for i := 0; i < 6; i++ {
			t0 := time.Now()
			release := s.AnnounceWrite()
			err := s.AddBatchChecked([]*graph.Node{{
				ID:       fmt.Sprintf("e/edit%d.go::F", i),
				Kind:     graph.KindFunction,
				Name:     "F",
				FilePath: fmt.Sprintf("e/edit%d.go", i),
			}}, nil)
			if i == 0 {
				time.Sleep(25 * time.Millisecond) // hold long enough for at least one pressure check
			}
			release()
			if err != nil {
				t.Fatalf("primary edit %d failed: %v", i, err)
			}
			if d := time.Since(t0); d > maxEditWait {
				maxEditWait = d
			}
			time.Sleep(10 * time.Millisecond)
		}
		if maxEditWait > 2*time.Second {
			t.Fatalf("primary edit wait %s exceeded bound", maxEditWait)
		}

		// After edits stop and the quiet window expires, pending reclaim must resume and converge.
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			freeNow, _, err := s.CompactStatsContext(t.Context())
			if err == nil && freeNow <= policy.triggerBytes && !gate.pendingSlices.Load() {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		worker.Stop()

		freeAfter, _, err := s.CompactStatsContext(t.Context())
		if err != nil || freeAfter > policy.triggerBytes {
			t.Fatalf("worker did not resume and converge after quiet window: free=%d trigger=%d err=%v", freeAfter, policy.triggerBytes, err)
		}
		metricsAfter := viewmetrics.Read()
		fgDelta := metricsAfter.Counters["views_incremental_reclaim_deferrals_total{reason=foreground_pressure}"] -
			metricsBefore.Counters["views_incremental_reclaim_deferrals_total{reason=foreground_pressure}"]
		quietDelta := metricsAfter.Counters["views_incremental_reclaim_deferrals_total{reason=quiet_window}"] -
			metricsBefore.Counters["views_incremental_reclaim_deferrals_total{reason=quiet_window}"]
		if fgDelta+quietDelta == 0 {
			t.Fatalf("expected foreground_pressure or quiet_window deferrals during edit burst, got fg=%d quiet=%d", fgDelta, quietDelta)
		}
		if s.GetNode("e/keep.go::F") == nil || s.GetNode("e/edit5.go::F") == nil {
			t.Fatal("surviving or edited nodes unreadable after edit-contention convergence")
		}
	})
}

func percentileDuration(samples []time.Duration, pct int) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), samples...)
	slices.Sort(cp)
	idx := (len(cp)*pct + 99) / 100
	if idx <= 0 {
		idx = 1
	}
	if idx > len(cp) {
		idx = len(cp)
	}
	return cp[idx-1]
}

func BenchmarkDaemonPendingReclaimBelowTriggerAndUnderLoad(b *testing.B) {
	b.Run("below_trigger_idle_probe", func(b *testing.B) {
		path := filepath.Join(b.TempDir(), "idle.sqlite")
		s, err := store_sqlite.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = s.Close() })
		gate := &daemonCompactionGate{}
		gate.bootDone.Store(true)
		policy := defaultIncrementalReclaimPolicy(1)
		pressure := func() string {
			return daemonPendingReclaimPressure(s, nil, nil, time.Now(), incrementalVacuumPendingQuietWindow)
		}
		runDaemonRuntimeReclaim(b.Context(), viewmetrics.ReclaimModePending, gate, s, policy, pressure, zap.NewNop())

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			runDaemonRuntimeReclaim(b.Context(), viewmetrics.ReclaimModePending, gate, s, policy, pressure, zap.NewNop())
		}
	})

	b.Run("above_trigger_under_load", func(b *testing.B) {
		const (
			seedFiles   = 120
			seedPerFile = 40
			evictSeed   = 90
		)
		policy := incrementalReclaimPolicy{
			triggerBytes: 1 << 20,
			cushionBytes: 512 << 10,
			slicePages:   128,
			maxSlices:    1,
		}
		var (
			allReads      []time.Duration
			allWrites     []time.Duration
			totalIndexOps int64
			totalDeletes  int64
			totalSlices   int64
			totalHold     time.Duration
			totalWall     time.Duration
			totalLogical  int64
			totalPhysical int64
			totalBurstWAL int64
			pad           = strings.Repeat("y", 2048)
		)
		b.ReportAllocs()
		b.ResetTimer()
		for iter := 0; iter < b.N; iter++ {
			b.StopTimer()
			path := filepath.Join(b.TempDir(), fmt.Sprintf("load-%d.sqlite", iter))
			s, err := store_sqlite.Open(path)
			if err != nil {
				b.Fatal(err)
			}
			seedPaddedStoreNodes(b, s, "seed", seedFiles, seedPerFile)
			seedPaddedStoreNodes(b, s, "retire", 30, 20)
			for f := 0; f < evictSeed; f++ {
				s.EvictFile(fmt.Sprintf("seed/f%03d.go", f))
			}
			if err := s.CheckpointWAL(); err != nil {
				_ = s.Close()
				b.Fatal(err)
			}
			ps, totalPagesBefore, _, err := s.CompactPageStatsContext(b.Context())
			if err != nil {
				_ = s.Close()
				b.Fatal(err)
			}
			physBefore, _, _ := statFileSize(path)
			gate := &daemonCompactionGate{}
			gate.bootDone.Store(true)
			gate.pendingReclaim.Store(true)

			var attr store_sqlite.WriterAttribution
			attr.BindStore(s)

			b.StartTimer()
			iterStart := time.Now()
			stopLoad := make(chan struct{})
			var wg sync.WaitGroup
			var readMu, writeMu sync.Mutex
			var iterIndexOps, iterDeletes atomic.Int64

			// Concurrent reader measuring read latency.
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopLoad:
						return
					default:
					}
					t0 := time.Now()
					_ = s.GetNode("seed/f095.go::N0")
					d := time.Since(t0)
					readMu.Lock()
					allReads = append(allReads, d)
					readMu.Unlock()
				}
			}()

			// Concurrent foreground indexing batch writer measuring write latency and ops/s.
			wg.Add(1)
			go func() {
				defer wg.Done()
				batchID := 0
				for {
					select {
					case <-stopLoad:
						return
					default:
					}
					batchID++
					fp := fmt.Sprintf("idx/b%04d.go", batchID%16)
					nodes := []*graph.Node{
						{ID: fmt.Sprintf("%s::A", fp), Kind: graph.KindFunction, Name: "A", FilePath: fp, Meta: map[string]any{"pad": pad}},
						{ID: fmt.Sprintf("%s::B", fp), Kind: graph.KindFunction, Name: "B", FilePath: fp, Meta: map[string]any{"pad": pad}},
					}
					t0 := time.Now()
					if err := s.AddBatchChecked(nodes, nil); err == nil {
						iterIndexOps.Add(1)
					}
					d := time.Since(t0)
					writeMu.Lock()
					allWrites = append(allWrites, d)
					writeMu.Unlock()
					time.Sleep(time.Millisecond)
				}
			}()

			// Ongoing retirement deletions + accelerated pending reclaim admissions.
			core, logs := observer.New(zapcore.InfoLevel)
			logger := zap.New(core)
			for step := 0; step < 12; step++ {
				s.EvictFile(fmt.Sprintf("retire/f%03d.go", step))
				iterDeletes.Add(1)
				store_sqlite.AttributeWriterWrites(&attr, func() {
					runDaemonRuntimeReclaim(b.Context(), viewmetrics.ReclaimModePending, gate, s, policy, nil, logger)
				})
			}

			close(stopLoad)
			wg.Wait()
			iterWall := time.Since(iterStart)

			// Post-reclaim write burst measuring WAL bytes written.
			walBefore, _, _ := statFileSize(path + "-wal")
			var burstAttr store_sqlite.WriterAttribution
			burstAttr.BindStore(s)
			store_sqlite.AttributeWriterWrites(&burstAttr, func() {
				seedPaddedStoreNodes(b, s, "postburst", 8, 25)
			})
			walAfter, _, _ := statFileSize(path + "-wal")
			b.StopTimer()

			_, totalPagesAfter, _, _ := s.CompactPageStatsContext(b.Context())
			physAfter, _, _ := statFileSize(path)
			snap := attr.Snapshot()
			burstSnap := burstAttr.Snapshot()

			totalIndexOps += iterIndexOps.Load()
			totalDeletes += iterDeletes.Load()
			for _, e := range logs.FilterMessage("daemon: incremental store reclamation finished").All() {
				if n, ok := e.ContextMap()["slices"].(int64); ok {
					totalSlices += n
				}
			}
			totalHold += snap.HoldTime
			totalWall += iterWall
			if totalPagesBefore > totalPagesAfter {
				totalLogical += (totalPagesBefore - totalPagesAfter) * ps
			}
			if physBefore > physAfter {
				totalPhysical += physBefore - physAfter
			}
			if burstSnap.Available && burstSnap.WALWriteBytes > 0 {
				totalBurstWAL += burstSnap.WALWriteBytes
			} else if walAfter > walBefore {
				totalBurstWAL += walAfter - walBefore
			}
			_ = s.Close()
		}

		secs := totalWall.Seconds()
		if secs <= 0 {
			secs = 1
		}
		n := float64(max(1, b.N))
		b.ReportMetric(float64(percentileDuration(allReads, 95).Microseconds()), "read_p95_us")
		b.ReportMetric(float64(percentileDuration(allReads, 99).Microseconds()), "read_p99_us")
		b.ReportMetric(float64(percentileDuration(allWrites, 95).Microseconds()), "write_p95_us")
		b.ReportMetric(float64(percentileDuration(allWrites, 99).Microseconds()), "write_p99_us")
		b.ReportMetric(float64(totalIndexOps)/secs, "index_ops/s")
		b.ReportMetric(float64(totalDeletes)/secs, "retire_deletes/s")
		b.ReportMetric(float64(totalSlices)/n, "vacuum_slices/op")
		b.ReportMetric(float64(totalHold.Microseconds())/1000.0/n, "reclaim_writer_hold_ms/op")
		b.ReportMetric(100.0*totalHold.Seconds()/secs, "reclaim_writer_duty_pct")
		b.ReportMetric(float64(totalLogical)/n, "logical_reclaimed_bytes/op")
		b.ReportMetric(float64(totalPhysical)/n, "physical_reclaimed_bytes/op")
		b.ReportMetric(float64(totalBurstWAL)/n, "post_burst_wal_bytes/op")
	})
}
