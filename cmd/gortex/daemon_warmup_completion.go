package main

import (
	"context"
	"errors"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/resolver"
)

// warmupCatchupRetryDelays are the waits before each retry of a startup
// resolve pass that failed. A transient failure (a refused write, a busy
// store) clears on the first retry; a persistent one stops after the last.
var warmupCatchupRetryDelays = []time.Duration{10 * time.Second, time.Minute}

var derivedCatchupRetryDelays = []time.Duration{10 * time.Minute, time.Hour}

func catchupRetryDelays(warmup *warmupTimings) []time.Duration {
	if warmup.derivedErr == nil || warmup.masterFailed {
		return warmupCatchupRetryDelays
	}
	return slices.Concat(warmupCatchupRetryDelays, derivedCatchupRetryDelays)
}

// Client-facing reasons. Storage details stay in the daemon log.
const (
	warmupIncompleteRetrying   = "startup reference resolution failed; references may be incomplete; retrying the catch-up"
	warmupIncompleteExhausted  = "startup reference resolution failed; references may be incomplete; retries exhausted, restart the daemon"
	derivedIncompleteRetrying  = "links derived at startup are incomplete; retrying"
	derivedIncompleteExhausted = "links derived at startup are incomplete; retries exhausted, restart the daemon"
	enrichmentPartialDetail    = "semantic enrichment did not finish for every repository (failed or hit its time budget); references are complete and the pass reruns later"
)

func (t *warmupTimings) incompleteReason(retrying bool) string {
	switch {
	case t.derivedOnly && retrying:
		return derivedIncompleteRetrying
	case t.derivedOnly:
		return derivedIncompleteExhausted
	case retrying:
		return warmupIncompleteRetrying
	default:
		return warmupIncompleteExhausted
	}
}

// warmupIncompleteText is the reason a client shows for an incomplete warmup.
// An older daemon reports the bool without a reason.
func warmupIncompleteText(reason string) string {
	if reason == "" {
		return "startup reference resolution failed; references may be incomplete"
	}
	return reason
}

// publishWarmupCompletion records the warmup's outcome on the controller,
// admits the view builds that waited for the warmup tail, and publishes the
// readiness phase. A canceled ctx stops before view admission and publication.
//
// A warmup whose startup resolve failed publishes warmup_incomplete, not
// enrichment_complete: the daemon stays queryable and the view builds are
// released (the tail has joined either way), but references may be
// incomplete, so enrichment is not claimed until retryWarmupCatchup succeeds.
//
// A semantic enrichment pass that failed or stopped partial (routine for a
// provider that hits its time budget on a large repository) does not hold the
// warmup back: references are complete, the pass keeps its pending marker and
// reruns later. The warmup ends enrichment_complete with the partial detail.
func publishWarmupCompletion(ctx context.Context, state *daemonState, controller *realController, logger *zap.Logger, viewBuilds *indexer.ViewBuildGate, warmup *warmupTimings, queryable, elapsed time.Duration) {
	if warmup != nil && warmup.resolveErr != nil {
		retrying := len(warmupCatchupRetryDelays) > 0
		reason := warmup.incompleteReason(retrying)
		controller.MarkWarmupIncomplete(reason)
		if ctx.Err() != nil {
			return
		}
		viewBuilds.Open()
		logger.Warn("daemon: warmup incomplete", zap.Error(warmup.resolveErr), zap.Duration("warmup", elapsed), zap.Bool("retrying", retrying))
		publishWarmupIncomplete(state, reason, retrying, elapsed)
		logWarmupSummary(logger, warmup, queryable, elapsed)
		return
	}
	markWarmupEnriched(controller, logger, warmup, elapsed)
	// The warmup tail is done, so the view builds that were competing with
	// it are admitted. Every coordinator holding a cycle and every ref-view
	// build parked on a claim starts here, without being asked again.
	if ctx.Err() != nil {
		return
	}
	viewBuilds.Open()
	logger.Info("daemon: enrichment complete", zap.Duration("warmup", elapsed))
	publishEnrichmentComplete(state, controller, elapsed)
	logWarmupSummary(logger, warmup, queryable, elapsed)
}

// repeatRefusedWrite runs one whole startup resolve pass, and once more when
// the store refused one of its writes: a refused pass leaves references
// unresolved. The repeat has to come before the steps that read them (the
// name-only cross-repo pass, enrichment, the derived links, the base copies).
// retryWarmupCatchup is the fallback for a second refusal and for every other
// failure. It comes after those steps, repeats only the derived links, and holds
// edits back meanwhile.
func repeatRefusedWrite(ctx context.Context, logger *zap.Logger, pass func(context.Context) error) error {
	err := pass(ctx)
	if !errors.Is(err, resolver.ErrReindexWriteRefused) || ctx.Err() != nil {
		return err
	}
	logger.Warn("daemon: the store refused a write of a startup resolve pass; repeating the pass", zap.Error(err))
	return pass(ctx)
}

// retryWarmupCatchup reruns the startup resolve that failed, waiting
// delays[i] before attempt i: the whole-graph master resolve plus the
// cross-repo pass when the master resolve failed, otherwise the cross-repo
// catch-up, and in both cases the derived links. If only
// derived links were lost, it derives just those again. The retry takes the
// mutation admission the watchers take, so it is safe after they start. Only
// when all of it is written are the startup relations certified and does the
// warmup complete as enrichment_complete. After the last failed attempt the
// reason says the retries are exhausted. A canceled ctx stops without
// publishing.
//
// What the startup made of the missing references in other places stays: a
// reference it bound by name only is no longer unresolved, and a worktree base
// it published is not built again for the same commit.
//
// It runs in its own task, not the warmup task, so the boot compaction that
// waits on the warmup does not wait on the retry backoff.
func retryWarmupCatchup(ctx context.Context, state *daemonState, controller *realController, logger *zap.Logger, warmup *warmupTimings, start time.Time, delays []time.Duration) {
	if warmup == nil || warmup.resolveErr == nil || state == nil || state.multiIndexer == nil {
		return
	}
	retry := func() error { return state.multiIndexer.RetryStartupResolve(ctx, warmup.masterFailed) }
	if warmup.derivedOnly {
		retry = func() error { return state.multiIndexer.RetryStartupDerivation(ctx) }
	}
	for attempt, delay := range delays {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		err := retry()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Warn("daemon: warmup catch-up retry failed", zap.Int("attempt", attempt+1), zap.Int("attempts", len(delays)), zap.Bool("master", warmup.masterFailed), zap.Error(err))
			continue
		}
		warmup.globalWork.end()
		state.multiIndexer.CompleteStartupRelations()
		elapsed := time.Since(start)
		if !warmup.derivedOnly {
			logger.Warn("daemon: the retry does not correct references the startup had bound by name only, nor worktree bases it had published; these stay until their files or commits change")
		}
		markWarmupEnriched(controller, logger, warmup, elapsed)
		logger.Info("daemon: warmup catch-up retry succeeded; enrichment complete", zap.Int("attempt", attempt+1), zap.Bool("master", warmup.masterFailed), zap.Duration("warmup", elapsed))
		publishEnrichmentComplete(state, controller, elapsed)
		return
	}
	reason := warmup.incompleteReason(false)
	controller.MarkWarmupIncomplete(reason)
	logger.Warn("daemon: warmup catch-up retries exhausted; references may stay incomplete until restart", zap.Int("attempts", len(delays)))
	publishWarmupIncomplete(state, reason, false, time.Since(start))
}

// crossCatchupSucceeded records a successful whole-graph cross-repo
// catch-up and reports whether startup resolution is now complete. The pass
// binds every reference an earlier failed cross-repo catch-up left unbound,
// so it clears that failure. It does not clear a failed master resolve: its
// same-repo tier matches by name only, and the deferred tail may skip the
// master pass, so only a master rerun (retryWarmupCatchup) clears that.
func (t *warmupTimings) crossCatchupSucceeded(logger *zap.Logger) bool {
	if t.resolveErr == nil {
		return true
	}
	if t.masterFailed {
		return false
	}
	logger.Info("daemon: full catch-up succeeded after an earlier startup resolve failure", zap.NamedError("earlier", t.resolveErr))
	t.resolveErr = nil
	return true
}

// markWarmupEnriched marks the warmup enriched, carrying a failed or partial
// semantic enrichment pass as detail rather than as an incomplete warmup.
func markWarmupEnriched(controller *realController, logger *zap.Logger, warmup *warmupTimings, elapsed time.Duration) {
	detail := ""
	if warmup != nil && warmup.enrichErr != nil {
		detail = enrichmentPartialDetail
		logger.Warn("daemon: semantic enrichment partial", zap.Error(warmup.enrichErr))
	}
	controller.SetEnrichmentPartial(detail)
	controller.MarkEnriched(elapsed)
}

func publishEnrichmentComplete(state *daemonState, controller *realController, elapsed time.Duration) {
	publishReadinessPhase(state, "enrichment_complete", true, enrichmentCompletePayload(controller, elapsed))
}

func enrichmentCompletePayload(controller *realController, elapsed time.Duration) map[string]any {
	payload := map[string]any{
		"enriched":       true,
		"warmup_seconds": int64(elapsed.Seconds()),
		"warmup_ms":      elapsed.Milliseconds(),
	}
	if detail := loadString(&controller.enrichmentPartial); detail != "" {
		payload["enrichment_partial"] = true
		payload["enrichment_detail"] = detail
	}
	return payload
}

func publishWarmupIncomplete(state *daemonState, reason string, retrying bool, elapsed time.Duration) {
	publishReadinessPhase(state, "warmup_incomplete", true, map[string]any{
		"enriched":       false,
		"retrying":       retrying,
		"warmup_seconds": int64(elapsed.Seconds()),
		"warmup_ms":      elapsed.Milliseconds(),
		"error":          reason,
	})
}
