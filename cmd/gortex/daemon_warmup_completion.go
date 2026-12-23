package main

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/indexer"
)

// warmupCatchupRetryDelays are the waits before each retry of a startup
// resolve pass that failed. A transient failure (a refused write, a busy
// store) clears on the first retry; a persistent one stops after the last.
var warmupCatchupRetryDelays = []time.Duration{10 * time.Second, time.Minute}

// Client-facing reasons. Storage details stay in the daemon log.
const (
	warmupIncompleteRetrying  = "startup reference resolution failed; references may be incomplete; retrying the catch-up"
	warmupIncompleteExhausted = "startup reference resolution failed; references may be incomplete; retries exhausted, restart the daemon"
	enrichmentPartialDetail   = "semantic enrichment did not finish for every repository (failed or hit its time budget); references are complete and the pass reruns later"
)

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
		reason := warmupIncompleteExhausted
		if retrying {
			reason = warmupIncompleteRetrying
		}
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

// retryWarmupCatchup reruns the startup resolve that failed, waiting
// delays[i] before attempt i: the whole-graph master resolve plus the
// cross-repo pass when the master resolve failed, otherwise the cross-repo
// catch-up. RetryStartupResolve takes the mutation admission the watchers
// take, so it is safe after they start. On success the startup relations are
// certified and the warmup completes as enrichment_complete. After the last
// failed attempt the reason says the retries are exhausted. A canceled ctx
// stops without publishing.
//
// It runs in its own task, not the warmup task, so the boot compaction that
// waits on the warmup does not wait on the retry backoff.
//
// Cold first indexes that a failed step left pending complete in the same
// retry, after the resolve and Go module seed they wait on: each step that
// succeeded is not rerun by a later attempt.
func retryWarmupCatchup(ctx context.Context, state *daemonState, controller *realController, logger *zap.Logger, warmup *warmupTimings, start time.Time, delays []time.Duration) {
	if !warmup.needsCatchup() || state == nil || state.multiIndexer == nil {
		return
	}
	resolvePending := warmup.resolveErr != nil
	seedPending := warmup.seedFailed
	coldPending := warmup.coldPending
	for attempt, delay := range delays {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		err := retryWarmupCatchupSteps(ctx, state, warmup.masterFailed, &resolvePending, &seedPending, &coldPending)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Warn("daemon: warmup catch-up retry failed", zap.Int("attempt", attempt+1), zap.Int("attempts", len(delays)), zap.Bool("master", warmup.masterFailed), zap.Error(err))
			continue
		}
		if warmup.coldPending {
			logger.Info("daemon: cold completion published by the catch-up retry", zap.Int("attempt", attempt+1))
		}
		if warmup.resolveErr == nil {
			return
		}
		state.multiIndexer.CompleteStartupRelations()
		elapsed := time.Since(start)
		markWarmupEnriched(controller, logger, warmup, elapsed)
		logger.Info("daemon: warmup catch-up retry succeeded; enrichment complete", zap.Int("attempt", attempt+1), zap.Bool("master", warmup.masterFailed), zap.Duration("warmup", elapsed))
		publishEnrichmentComplete(state, controller, elapsed)
		return
	}
	if coldPending {
		logger.Warn("daemon: warmup catch-up retries exhausted; cold indexes stay pending until restart", zap.Strings("repos", state.multiIndexer.PendingColdIndexes()))
	}
	if warmup.resolveErr == nil {
		return
	}
	controller.MarkWarmupIncomplete(warmupIncompleteExhausted)
	logger.Warn("daemon: warmup catch-up retries exhausted; references may stay incomplete until restart", zap.Int("attempts", len(delays)))
	publishWarmupIncomplete(state, warmupIncompleteExhausted, false, time.Since(start))
}

// retryWarmupCatchupSteps runs the steps still pending, in warmup order, and
// clears each one that succeeds.
func retryWarmupCatchupSteps(ctx context.Context, state *daemonState, master bool, resolvePending, seedPending, coldPending *bool) error {
	if *resolvePending {
		if err := state.multiIndexer.RetryStartupResolve(ctx, master); err != nil {
			return err
		}
		*resolvePending = false
	}
	if *seedPending {
		if err := state.multiIndexer.SeedGoModuleDeps(ctx); err != nil {
			return err
		}
		*seedPending = false
	}
	if *coldPending {
		if err := completeColdIndexes(ctx, state); err != nil {
			return err
		}
		*coldPending = false
	}
	return nil
}

// completeColdIndexes completes every pending cold first index and schedules
// base publication for each one that completed.
func completeColdIndexes(ctx context.Context, state *daemonState) error {
	outcomes, err := state.multiIndexer.CompleteColdIndexesWithResults(ctx)
	for _, outcome := range outcomes {
		if outcome.Completed {
			state.basePublisher.Schedule(outcome.RepoPrefix)
		}
	}
	return err
}

// needsCatchup reports whether the warmup left a step for the catch-up retry.
func (w *warmupTimings) needsCatchup() bool {
	return w != nil && (w.resolveErr != nil || w.coldPending)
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
