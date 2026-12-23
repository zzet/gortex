package indexer

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Every finished retirement is logged with its rows and time. A replaced full
// copy, a large one and a slow one are always worth an info line; a busy
// daemon also retires a small checkout layer every few saves, so those take one
// info line a minute, which counts the ones since the last, and are debug lines
// otherwise.
const (
	retiredLogRows     = 10_000
	retiredLogWorked   = 5 * time.Second
	retiredLogInterval = time.Minute
)

type retiredGenerationLog struct {
	mu          sync.Mutex
	last        time.Time
	skipped     int64
	skippedRows int64
}

// admit decides the line's level, and returns the small retirements since the
// last info line when this is one.
func (r *retiredGenerationLog) admit(retired store_sqlite.RetiredGeneration, now time.Time) (info bool, skipped, skippedRows int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	info = dedicatedBaseGenerationRow(retired.Generation) || retired.Rows >= retiredLogRows ||
		retired.Worked >= retiredLogWorked || r.last.IsZero() || now.Sub(r.last) >= retiredLogInterval
	if !info {
		r.skipped++
		r.skippedRows += retired.Rows
		return false, 0, 0
	}
	skipped, skippedRows = r.skipped, r.skippedRows
	r.last, r.skipped, r.skippedRows = now, 0, 0
	return true, skipped, skippedRows
}

func (l *CheckoutLifecycle) logRetiredGeneration(retired store_sqlite.RetiredGeneration) {
	if l.logger == nil || l.catalog == nil {
		return
	}
	info, skipped, skippedRows := l.retiredLog.admit(retired, time.Now())
	log := l.logger.Debug
	if info {
		log = l.logger.Info
	}
	row := retired.Generation
	repo := "" // stays empty when the graph went before its generations
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if graph, found, err := l.catalog.GetDedicatedGraph(ctx, row.GraphID); err == nil && found {
		repo = graph.RepoPrefix
	}
	log("checkout lifecycle generation retirement completed",
		zap.String("repo", repo),
		zap.Int64("generation_id", row.GenerationID),
		zap.String("kind", row.GenerationKind),
		zap.String("graph", row.GraphID),
		zap.String("checkout", row.CheckoutID),
		zap.Int64("rows_deleted", retired.Rows),
		zap.Float64("elapsed_seconds", retired.Worked.Seconds()),
		zap.Float64("since_start_seconds", retired.Elapsed.Seconds()),
		zap.Bool("resumed", retired.Resumed),
		zap.Int64("unlogged_since_last", skipped),
		zap.Int64("unlogged_rows", skippedRows))
}
