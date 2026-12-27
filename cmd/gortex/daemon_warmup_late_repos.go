package main

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/indexer"
)

// finishLateStartupRepos runs the passes that repositories added during the
// startup still owe, and reports whether their references are resolved. It runs
// right after batch mode has ended, when no further repository can join them, so
// one round is enough. The startup's relations count as pending until after it,
// which keeps answers labelled incomplete meanwhile.
//
// A resolve that failed twice becomes the startup's own failure: the startup
// ends incomplete and retryWarmupCatchup repeats the resolve.
func finishLateStartupRepos(ctx context.Context, mi *indexer.MultiIndexer, logger *zap.Logger, timings *warmupTimings) bool {
	late := mi.LateStartupRepos()
	prefixes := late.Prefixes()
	if len(prefixes) == 0 {
		return true
	}
	finish := startWarmupStep(logger, "late_repositories", zap.Strings("repos", prefixes))
	err := repeatRefusedWrite(ctx, logger, func(ctx context.Context) error {
		return mi.ResolveLateStartupRepos(ctx, late)
	})
	if err != nil {
		timings.resolveErr, timings.masterFailed = err, true
		logger.Error("daemon: resolving the repositories added during startup failed", zap.Error(err))
	}
	if ctx.Err() != nil {
		return false
	}
	result := mi.FinishLateStartupRepos(ctx, late, err == nil)
	timings.enrichScheduled += result.EnrichScheduled
	timings.enrichErr = errors.Join(timings.enrichErr, result.EnrichErr)
	timings.derivedErr = errors.Join(timings.derivedErr, result.DerivedErr)
	finish(zap.Bool("resolved", err == nil))
	return err == nil
}
