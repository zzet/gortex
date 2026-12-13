package main

import (
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

// warmupWriteFields are the write counters on a "daemon: warmup step
// complete" line: bytes_written is every main-database and log byte written
// in the step, wal_bytes the log share, rows the node, edge and FTS statement
// rows, txns the begun write transactions. They are process-wide interval
// activity: background writers contribute, and like elapsed, a nested step's
// counters are already inside its parent's.
func warmupWriteFields(d store_sqlite.VFSIOSplit) []zap.Field {
	return []zap.Field{
		zap.Int64("bytes_written", d.WriterMainWriteBytes+d.OtherMainWriteBytes+d.WALBytes()),
		zap.Int64("wal_bytes", d.WALBytes()),
		zap.Int64("rows", d.Rows.Total()),
		zap.Int64("txns", d.Transactions),
	}
}

// startWarmupStep logs before work begins, including on no-op paths. The returned
// function records elapsed wall time and result counts without retaining graph
// objects or starting a timer goroutine. Nested steps must not be added to their
// parent's duration when accounting for total warmup time.
func startWarmupStep(logger *zap.Logger, step string, fields ...zap.Field) func(...zap.Field) time.Duration {
	if logger == nil {
		logger = zap.NewNop()
	}
	started, writes := time.Now(), store_sqlite.WriteMark()
	base := append([]zap.Field{zap.String("step", step)}, fields...)
	logger.Info("daemon: warmup step start", base...)
	return func(result ...zap.Field) time.Duration {
		elapsed := time.Since(started)
		counters := warmupWriteFields(store_sqlite.WriteMark().Since(writes))
		done := make([]zap.Field, 0, len(base)+len(result)+1+len(counters))
		done = append(done, base...)
		done = append(done, zap.Duration("elapsed", elapsed))
		done = append(done, counters...)
		done = append(done, result...)
		logger.Info("daemon: warmup step complete", done...)
		return elapsed
	}
}

// warmupResolveTimer splits synchronous resolution at its readiness callback.
// Atomics protect the observation even if a resolver calls back on another
// goroutine. Callback delivery itself is preserved, including repeated calls.
type warmupResolveTimer struct {
	started      time.Time
	computeNanos atomic.Int64
	logger       *zap.Logger
	writes       store_sqlite.VFSIOMark
	// computeWrites is the mark at the readiness callback, stored by the
	// callback that wins computeNanos and read by finish.
	computeWrites atomic.Pointer[store_sqlite.VFSIOMark]
}

// newWarmupResolveTimer also routes the whole-graph dataflow pass line to
// logger: the master resolve this step times runs that pass, and it has no
// logger of its own.
func newWarmupResolveTimer(logger *zap.Logger) *warmupResolveTimer {
	if logger == nil {
		logger = zap.NewNop()
	}
	indexer.SetDataflowLogger(logger)
	r := &warmupResolveTimer{started: time.Now(), logger: logger, writes: store_sqlite.WriteMark()}
	logger.Info("daemon: warmup step start", zap.String("step", "resolve_compute"))
	return r
}

func (r *warmupResolveTimer) ready(markReady func()) func() {
	return func() {
		compute := max(time.Since(r.started), time.Nanosecond)
		if r.computeNanos.CompareAndSwap(0, int64(compute)) {
			mark := store_sqlite.WriteMark()
			r.computeWrites.Store(&mark)
			fields := append([]zap.Field{zap.String("step", "resolve_compute"), zap.Duration("elapsed", compute)}, warmupWriteFields(mark.Since(r.writes))...)
			r.logger.Info("daemon: warmup step complete", append(fields, zap.Bool("queryable_callback", true))...)
			r.logger.Info("daemon: warmup step start", zap.String("step", "resolve_tail"))
		}
		if markReady != nil {
			markReady()
		}
	}
}

func (r *warmupResolveTimer) finish(err error) (time.Duration, time.Duration) {
	total := time.Since(r.started)
	end := store_sqlite.WriteMark()
	compute := time.Duration(r.computeNanos.Load())
	if compute == 0 {
		fields := append([]zap.Field{zap.String("step", "resolve_compute"), zap.Duration("elapsed", total)}, warmupWriteFields(end.Since(r.writes))...)
		r.logger.Info("daemon: warmup step complete", append(fields, zap.Bool("queryable_callback", false), zap.Error(err))...)
		return total, 0
	}
	tail := max(total-compute, 0)
	// The readiness callback stores its mark right after winning
	// computeNanos; until that store is visible the tail starts at r.writes.
	tailStart := r.writes
	if mark := r.computeWrites.Load(); mark != nil {
		tailStart = *mark
	}
	fields := append([]zap.Field{zap.String("step", "resolve_tail"), zap.Duration("elapsed", tail)}, warmupWriteFields(end.Since(tailStart))...)
	r.logger.Info("daemon: warmup step complete", append(fields, zap.Error(err))...)
	return compute, tail
}
