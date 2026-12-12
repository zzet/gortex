package main

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/indexer"
)

// warmupClockKey carries the instant the daemon's warmup started, so the
// searchable commit inside warmupDaemonStateContext is timed on the same clock
// as markReady's queryable point and the warmup summary.
type warmupClockKey struct{}

func withWarmupClock(ctx context.Context, start time.Time) context.Context {
	return context.WithValue(ctx, warmupClockKey{}, start)
}

// warmupClockElapsed is the time since the daemon's warmup started, or since
// fallback when no warmup clock rides on ctx (an isolated warmup fixture).
func warmupClockElapsed(ctx context.Context, fallback time.Time) time.Duration {
	if start, ok := ctx.Value(warmupClockKey{}).(time.Time); ok && !start.IsZero() {
		return time.Since(start)
	}
	return time.Since(fallback)
}

// markWarmupSearchable is the searchable commit point. Warmup calls it once the
// repository topology batch has returned, every configured repository's load
// has settled and the coordinated cold bulk load finalized: by then the node
// rows, the name indexes and the symbol and content search indexes are
// committed. It stamps the registered repositories first and the server
// second, so no reader sees a searchable daemon with an unstamped repository,
// and then announces each stamped repository's stage.
//
// It commits nothing when the warmup was canceled or the store reports its
// query indexes unavailable (a repair is rebuilding them); the daemon then
// reaches ready as it always has, without the stage.
func markWarmupSearchable(ctx context.Context, state *daemonState, logger *zap.Logger, elapsed time.Duration) bool {
	if state == nil || state.multiIndexer == nil || ctx.Err() != nil {
		return false
	}
	if state.mcpServer != nil && state.mcpServer.BulkQueryIndexesUnavailable() {
		if logger != nil {
			logger.Warn("daemon: searchable stage withheld: query indexes are unavailable")
		}
		return false
	}
	marked := state.multiIndexer.MarkReposSearchable(time.Now())
	if state.mcpServer != nil {
		state.mcpServer.MarkSearchable(elapsed)
		for _, rec := range marked {
			state.mcpServer.PublishRepoReadiness(rec)
		}
	}
	if logger != nil {
		logger.Info("daemon: graph searchable",
			zap.Float64("searchable_s", elapsed.Seconds()),
			zap.Int("repos", len(marked)))
	}
	return true
}

// announceRepoStages publishes a repo_state event for every registered
// repository once the daemon is ready, so a subscriber that followed the
// per-repository stages sees each one reach resolved.
func announceRepoStages(state *daemonState) {
	if state == nil || state.multiIndexer == nil || state.mcpServer == nil {
		return
	}
	for _, rec := range state.multiIndexer.RepoLoads() {
		if rec.State == indexer.RepoLoadReady {
			state.mcpServer.PublishRepoReadiness(rec)
		}
	}
}
