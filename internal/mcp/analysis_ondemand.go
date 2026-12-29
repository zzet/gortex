package mcp

import (
	"fmt"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// Analysis is a whole-graph pass — six analyzers over the full node and edge
// corpus — that takes minutes on a large workspace. It must therefore never
// run inline on a tool call: an agent's tool budget is far shorter than the
// pass, so blocking would guarantee a timeout with nothing to show for it.
//
// Instead a consumer that finds the snapshot missing starts the pass in the
// background and gets back a retry hint, so it can come back once the pass
// has had time to finish rather than hanging or being told to run something
// it has already run.
const (
	// analysisRetryFloor keeps a hint from suggesting a busy-poll.
	analysisRetryFloor = 10 * time.Second
	// analysisRetryCeiling keeps one hint inside a plausible agent budget;
	// a longer pass simply asks the caller back more than once.
	analysisRetryCeiling = 55 * time.Second
	// analysisRetryUnknown is the hint used before any pass has completed
	// and left a duration to extrapolate from.
	analysisRetryUnknown = 30 * time.Second
)

// analysisRunState tracks the background pass so concurrent callers start at
// most one and can be told how long it has left.
type analysisRunState struct {
	running   atomic.Bool
	again     atomic.Bool  // another pass was asked for while one ran
	startedAt atomic.Int64 // unix nanos of the in-flight pass
	lastTook  atomic.Int64 // nanos the previous pass took, 0 until one completes
}

// AnalysisAvailability is what a consumer needs to decide between answering
// now and asking the caller to come back.
type AnalysisAvailability struct {
	// Ready reports that the snapshot is current and can be read.
	Ready bool
	// Running reports that a pass is in flight — either one this call
	// started or one already under way.
	Running bool
	// RetryAfter is how long the caller should wait before asking again.
	// Zero when Ready.
	RetryAfter time.Duration
}

func (a AnalysisAvailability) retryAfterSeconds() int {
	return int(a.RetryAfter.Round(time.Second) / time.Second)
}

// Message renders the availability as an agent-facing sentence. Empty when
// the snapshot is ready.
func (a AnalysisAvailability) Message() string {
	if a.Ready {
		return ""
	}
	secs := a.retryAfterSeconds()
	if !a.Running {
		return "graph analysis is unavailable and could not be started; retry later"
	}
	return fmt.Sprintf(
		"graph analysis is running in the background — retry this call in ~%ds. "+
			"It is a whole-graph pass, so it takes minutes on a large workspace; "+
			"there is nothing to re-index and no other action to take.", secs)
}

// retryHint converts the observed pass duration into a wait the caller can
// act on: how much of the previous pass's runtime is left, clamped so a hint
// is never a busy-poll and never outlives a plausible tool budget.
func (s *analysisRunState) retryHint() time.Duration {
	last := time.Duration(s.lastTook.Load())
	if last <= 0 {
		return analysisRetryUnknown
	}
	remaining := last
	if started := s.startedAt.Load(); started > 0 {
		if elapsed := time.Since(time.Unix(0, started)); elapsed < last {
			remaining = last - elapsed
		} else {
			// The pass is already past its previous runtime; it should
			// land soon, so ask for the floor rather than a stale estimate.
			remaining = analysisRetryFloor
		}
	}
	return min(max(remaining, analysisRetryFloor), analysisRetryCeiling)
}

// analysisPendingPayload is the body a consumer returns while the pass runs.
// The empty collection under its own key keeps the response shape identical
// to a successful call, so a caller that just iterates results sees "none
// yet" rather than a decode error, while status/retry_after_seconds carry
// the actionable part.
func analysisPendingPayload(a AnalysisAvailability, collection string) map[string]any {
	payload := map[string]any{collection: []any{}}
	a.markPending(payload)
	return payload
}

// markPending identifies the sections a caller can retry while the rest of a
// composite response is already usable. Omit fields for a wholly pending result.
func (a AnalysisAvailability) markPending(payload map[string]any, fields ...string) {
	payload["status"] = "analysis_pending"
	payload["retry_after_seconds"] = a.retryAfterSeconds()
	payload["message"] = a.Message()
	if len(fields) > 0 {
		payload["pending_fields"] = fields
	}
}

// ensureAnalysis reports whether the analysis snapshot can be read right now,
// starting a background pass when it cannot. It never blocks on the pass.
//
// The daemon deliberately does not compute analysis at startup: it is minutes
// of whole-graph work that most sessions never look at, and computing it
// eagerly both delays readiness and keeps the result resident. This is the
// path that replaces that eager pass.
func (s *Server) ensureAnalysis() AnalysisAvailability {
	// A running pass does not make the installed snapshot stale: readers
	// answer from it while it matches the graph (analysis_pass.go), so the
	// snapshot is checked first. Writers hold analysisMu only to install, so
	// failing to take it without waiting means an install is under way.
	if !s.analysisMu.TryRLock() {
		return AnalysisAvailability{Running: true, RetryAfter: s.analysisRun.retryHint()}
	}
	var ready bool
	if writer, _ := s.analysisGenerationBackends(); writer != nil {
		ready = s.analysisRevisionCurrentLocked(writer)
	} else {
		ready = s.analysisSnapshotCurrentLocked()
	}
	s.analysisMu.RUnlock()
	if ready {
		return AnalysisAvailability{Ready: true}
	}

	if !s.analysisPassActive.Load() {
		s.startBackgroundAnalysis("on-demand")
	}
	return AnalysisAvailability{Running: true, RetryAfter: s.analysisRun.retryHint()}
}

// The complete SQLite mutation clock and edge identity establish currentness
// without counting all nodes and edges on every report request.
func (s *Server) analysisRevisionCurrentLocked(writer graph.AnalysisGenerationStore) bool {
	return s.analysisEpoch > 0 && s.communitiesToken.analysisRevision == writer.AnalysisMutationRevision() &&
		s.communitiesToken.edgeIdentity == s.graph.EdgeIdentityRevisions() &&
		s.communitiesToken.withdrawnEpoch == graph.WithdrawnRepoEpoch(s.graph)
}

// startBackgroundAnalysis starts one background analysis pass unless one this
// path started is still running; concurrent callers join it. A background pass
// yields to edit cycles and tool calls (analysis_pass.go), so it is how every
// tool that needs the rollups recomputed asks for them — the on-demand reader,
// and index_repository / reindex_repository after they change the graph. A
// pass run inline on the tool call would hold the core from the edits and
// answers overlapping it for its whole length (minutes), and it could not
// yield, since the tool call it would yield to is its own.
func (s *Server) startBackgroundAnalysis(reason string) bool {
	ctx, done, admitted := s.admitBackground()
	if !admitted {
		return false
	}
	if !s.analysisRun.running.CompareAndSwap(false, true) {
		// A pass this path started is in flight. It reads the graph as it
		// is when it computes, and a write after it pinned its revision
		// supersedes it; request one more pass for that case.
		s.analysisRun.again.Store(true)
		done()
		return false
	}
	s.analysisRun.startedAt.Store(time.Now().UnixNano())
	go func() {
		defer done()
		for ctx.Err() == nil {
			started := time.Now()
			if s.logger != nil {
				s.logger.Info("analysis: starting background pass", zap.String("reason", reason))
			}
			s.runAnalysisOwned(ctx, true)
			s.analysisRun.lastTook.Store(int64(time.Since(started)))
			if !s.analysisRun.again.Swap(false) {
				break
			}
			reason = "requested again while running"
		}
		s.analysisRun.startedAt.Store(0)
		s.analysisRun.running.Store(false)
		if hook := backgroundAnalysisDoneHook; hook != nil {
			hook()
		}
	}()
	return true
}

// backgroundAnalysisDoneHook, when set, runs when a background pass started by
// startBackgroundAnalysis finishes. Tests only.
var backgroundAnalysisDoneHook func()
