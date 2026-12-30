package mcp

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/runtimeactivity"
)

// The analysis pass (RunAnalysis) is a whole-graph computation: six
// sub-analyses (Leiden communities, processes, PageRank, the adjacency
// snapshot, auto concepts, HITS) plus the durable save, each a full scan of the
// corpus. On the live store a pass that computes takes 12–25 minutes per
// attempt, and it used to run under analysisMu from start to end, so every
// reader of the analysis snapshot — symbol search, communities, processes,
// hotspots, impact — waited for the whole of it.
//
// Four rules bound it now:
//
//   - the pass computes without analysisMu; only the install takes it, for as
//     long as a few field stores. Readers answer from the installed snapshot
//     while it matches the graph, and without analysis signals once it does
//     not — which is what they answered before the first pass;
//   - a pass over a graph the installed snapshot still matches is a no-op
//     (analysisSnapshotStillCurrent), decided from the store's write revision
//     without counting the corpus;
//   - a pass is interruptible between sub-analyses: once a graph write has
//     moved the store's analysis revision, the result could never be
//     published (CommitAnalysisSnapshot refuses it), so the attempt stops at
//     the next checkpoint instead of computing the remaining sub-analyses for
//     nothing;
//   - a background pass yields between sub-analyses while an edit cycle holds
//     the build lane or a tool call is in flight, up to analysisYieldCap per
//     checkpoint so a busy daemon still finishes the pass.

// analysisYieldPoll is how often a yielding pass looks again.
const analysisYieldPoll = 25 * time.Millisecond

// analysisYieldCap bounds one checkpoint's wait.
const analysisYieldCap = 30 * time.Second

// analysisStageHook, when set, runs at every checkpoint before the yield and
// the revision check. Tests only.
var analysisStageHook func(stage string)

// analysisSnapshotStillCurrent reports whether the installed snapshot still
// describes the graph, so a pass would compute (or load) the same thing again.
// It reads the lock-free answer receipt and the revision-gated token: no
// corpus count while the graph has not been written.
func (s *Server) analysisSnapshotStillCurrent() bool {
	if !s.analysisMu.TryRLock() {
		return false
	}
	epoch, token := s.analysisEpoch, s.communitiesToken
	ready, header := s.analysisGenerationReady, s.analysisGeneration
	hasSnapshot := s.communities != nil
	s.analysisMu.RUnlock()
	if epoch == 0 {
		return false
	}
	writer, _ := s.analysisGenerationBackends()
	if writer != nil {
		if !ready || header.GenerationID <= 0 || header.FormatVersion != analysisGenerationFormatVersion ||
			header.GraphRevision != token.analysisRevision {
			return false
		}
	} else if !hasSnapshot {
		return false
	}
	return token == s.communityTokenForAnswer()
}

// analysisPassControl is one attempt's checkpoint state.
type analysisPassControl struct {
	ctx        context.Context
	s          *Server
	writer     graph.AnalysisGenerationStore
	expected   uint64
	background bool
	metrics    *analysisRunMetrics
}

// checkpoint runs between two sub-analyses. It reports false when the attempt
// is superseded: the store was written since the attempt read its revision.
func (c *analysisPassControl) checkpoint(stage string) bool {
	if hook := analysisStageHook; hook != nil {
		hook(stage)
	}
	if c.background {
		c.s.yieldAnalysisPassContext(c.ctx, c.metrics)
	}
	if c.ctx != nil && c.ctx.Err() != nil {
		return false
	}
	if c.writer != nil && c.writer.AnalysisMutationRevision() != c.expected {
		return false
	}
	return true
}

// analysisShouldYield reports whether a background pass should wait: an edit
// cycle holds the build lane, or more tool calls are in flight than are waiting
// for the pass to release analysisRunMu.
func (s *Server) analysisShouldYield() bool {
	if yield := s.analysisYield; yield != nil && yield() {
		return true
	}
	if s.editLaneBusy() {
		return true
	}
	return runtimeactivity.Current().ByKind["mcp"] > s.analysisRunWaiters.Load()
}

type analysisRunLock struct {
	once sync.Once
	held chan struct{}
}

func (l *analysisRunLock) slot() chan struct{} {
	l.once.Do(func() { l.held = make(chan struct{}, 1) })
	return l.held
}

func (l *analysisRunLock) Lock() { l.slot() <- struct{}{} }

func (l *analysisRunLock) Unlock() {
	select {
	case <-l.slot():
	default:
		panic("mcp: unlock of unlocked analysisRunLock")
	}
}

func (l *analysisRunLock) LockContext(ctx context.Context) error {
	select {
	case l.slot() <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		l.Unlock()
		return err
	}
	return nil
}

func (s *Server) lockAnalysisRunForCall(ctx context.Context) error {
	s.analysisRunWaiters.Add(1)
	defer s.analysisRunWaiters.Add(-1)
	return s.analysisRunMu.LockContext(ctx)
}

// yieldAnalysisPass waits, up to analysisYieldCap, while the pass should yield.
func (s *Server) yieldAnalysisPassContext(ctx context.Context, metrics *analysisRunMetrics) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.analysisShouldYield() {
		return
	}
	started := time.Now()
	metrics.yields++
	for s.analysisShouldYield() && time.Since(started) < analysisYieldCap {
		if !waitAnalysisPoll(ctx) {
			break
		}
	}
	metrics.yielded += time.Since(started)
}

// editLaneBusyForTest, when set, stands in for the lifecycle's edit-cycle
// signal. Tests only.
var editLaneBusyForTest func() bool

// editLaneBusy reports whether an edit cycle holds the build lane.
func (s *Server) editLaneBusy() bool {
	if hook := editLaneBusyForTest; hook != nil {
		return hook()
	}
	lc := s.lifecycle
	return lc != nil && lc.EditCycleActive()
}

// analysisPruneLaneWait bounds how long the generation prune waits for an edit
// cycle to release the build lane before skipping its round.
var analysisPruneLaneWait = 2 * time.Minute

// analysisPruneStoodDown counts prune rounds skipped for a busy lane (tests
// and diagnostics).
var analysisPruneStoodDown atomic.Int64

// waitForQuietEditLane waits, up to limit, while an edit cycle holds the build
// lane, and reports whether the lane is free.
func (s *Server) waitForQuietEditLaneContext(ctx context.Context, limit time.Duration) bool {
	started := time.Now()
	for s.editLaneBusy() {
		if time.Since(started) >= limit {
			return false
		}
		if !waitAnalysisPoll(ctx) {
			return false
		}
	}
	return ctx.Err() == nil
}

func waitAnalysisPoll(ctx context.Context) bool {
	timer := time.NewTimer(analysisYieldPoll)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// cancelWhenEditCycleStarts calls cancel as soon as an edit cycle holds the
// build lane; stop ends the watch.
func (s *Server) cancelWhenEditCycleStartsContext(ctx context.Context, cancel context.CancelFunc) (stop func()) {
	done := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		ticker := time.NewTicker(analysisYieldPoll)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				if s.editLaneBusy() {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(done); <-joined }
}
