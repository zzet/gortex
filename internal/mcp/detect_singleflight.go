package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

// Single-flight for detect_changes.
//
// A client whose detect call runs past its deadline usually retries at once
// with a new request id, and the abandoned handler keeps running beside the
// retry. Identical concurrent calls therefore share one computation: the
// symbol join, the walk's relation wait and the impact walk with memberships.
// Each caller still resolves its repository, checks its session scope, runs
// its own git diff and freshness wait, and shapes its own response.
//
// The shared computation runs on a context detached from the caller that
// started it. A caller that leaves (cancel, or its deadline) removes only
// itself; the computation is cancelled when its last waiter leaves. A waiter
// whose deadline comes first answers with a labelled partial instead of being
// abandoned. Nothing is cached: the entry goes when the computation ends.
//
// Only the canonical lane over the base store is shared. A checkout view, an
// overlay or request projection layers belong to one request, and the shared
// computation could outlive the request that leased them.

// detectFlightKey is everything that can change a detect computation's answer.
// Calls that differ in any field never share a flight. HEAD is not a field: a
// moved HEAD reaches the answer only through the diff or the graph.
type detectFlightKey struct {
	checkoutID   string
	incarnation  string
	session      string // the session's repository ceiling, sorted
	repoPrefix   string
	repoRoot     string
	scope        string
	baseRef      string
	diff         string // fingerprint of the caller's own git diff
	generation   string // the base graph and its last committed change
	requireFresh bool
}

type detectFlight struct {
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	started time.Time
	budget  *detectBudget
	waiters int // guarded by detectFlightRegistry.mu

	comp *detectComputation // set before done closes
	err  error
}

type detectFlightRegistry struct {
	mu      sync.Mutex
	flights map[detectFlightKey]*detectFlight

	started   atomic.Int64 // computations started
	coalesced atomic.Int64 // calls that joined a running computation
}

// join returns the running flight for key, or registers a new one whose
// caller is its leader and must start it.
func (r *detectFlightRegistry) join(ctx context.Context, key detectFlightKey, budget *detectBudget) (*detectFlight, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.flights[key]; ok {
		if f.waiters == 0 {
			return f, false, true // cancelled worker still owns the key
		}
		f.waiters++
		f.budget.extendFlight(budget.soft)
		r.coalesced.Add(1)
		return f, false, false
	}
	flightCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &detectFlight{
		ctx: flightCtx, cancel: cancel, done: make(chan struct{}),
		started: time.Now(), budget: budget.fork(), waiters: 1,
	}
	if r.flights == nil {
		r.flights = make(map[detectFlightKey]*detectFlight)
	}
	r.flights[key] = f
	r.started.Add(1)
	return f, true, false
}

// leave removes one waiter. The last one to leave a running flight cancels
// it, and a cancelled flight takes no new waiters.
func (r *detectFlightRegistry) leave(f *detectFlight) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f.waiters--
	if f.waiters > 0 {
		return
	}
	select {
	case <-f.done:
	default:
		f.cancel()
	}
}

// finish publishes the flight's outcome and removes its entry.
func (r *detectFlightRegistry) finish(key detectFlightKey, f *detectFlight, comp *detectComputation, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f.comp, f.err = comp, err
	if r.flights[key] == f {
		delete(r.flights, key)
	}
	close(f.done)
	f.cancel()
}

// waitDetectFlight waits for a worker or for this caller's answer boundary.
// A draining worker has no result for the retry that is waiting on its exit.
func waitDetectFlight(ctx context.Context, f *detectFlight, answerBy <-chan time.Time) (cut bool, err error) {
	select {
	case <-f.done:
	case <-ctx.Done():
		cut = true
	case <-answerBy:
		cut = true
	}
	if callerCancelled(ctx) {
		return false, ctx.Err()
	}
	return cut, nil
}

// size is the number of registered flights, for tests.
func (r *detectFlightRegistry) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.flights)
}

// detectComputeInput is what the shared part of a detect call reads.
type detectComputeInput struct {
	reader     graph.Reader
	repoPrefix string
	diff       *analysis.DiffResult // the caller's file-only git diff
	canonical  bool
	keys       []string // graph-keyed changed files, the relation wait's scope
	// relationsBy ends the relation wait. The caller measured it from its own
	// first wait, so both waits together stay within one.
	relationsBy time.Time
	freshness   requestFreshness
}

// detectComputation is the shared part's answer.
type detectComputation struct {
	diff         *analysis.DiffResult
	unjoined     []string // files the symbol join did not reach
	impactIDs    []string // tracked structural IDs selected for the shared walk
	impact       *analysis.ImpactResult
	enrichment   diffEnrichment
	walkLabel    relationFreshness // canonical lane: the walk's own relation wait
	derivedLabel relationFreshness // canonical lane: requested derived-tier wait (require_fresh only)
	cutShort     bool              // a graph publication held the walk to its deadline
	waitCut      bool              // a caller answered before the shared computation finished
	readErr      error             // a graph read failed in the shared computation
}

// detectCompute joins the diff to symbols, waits (canonical lane) for edits
// that can change the changed symbols' callers, and walks impact with
// memberships, each under budget. A caller's cancel is an error.
func (s *Server) detectCompute(ctx context.Context, budget *detectBudget, in detectComputeInput) (*detectComputation, error) {
	joined, unjoined, err := s.detectLower(ctx, budget, in.reader, in.repoPrefix, in.diff)
	if err != nil {
		return nil, err
	}
	change := diffPrediction(in.repoPrefix, joined)
	comp := &detectComputation{diff: joined, unjoined: unjoined, impactIDs: change.impactIDs}
	if len(change.impactIDs) == 0 {
		return comp, nil
	}
	if in.canonical {
		// The walk reads the changed symbols' callers, and an edit outside
		// the diff (a staged or compare scope leaves the working tree out)
		// can be changing those. They share what is left of the budget.
		comp.walkLabel = s.awaitRelationFreshness(ctx, change.impactIDs, in.keys, budget.bound(in.relationsBy))
		if in.freshness.requireFresh && comp.walkLabel.state != "" {
			return comp, nil // the caller refuses; there is no walk to share
		}
		// Honor a requested derived tier under the same deadline the
		// relations waits already share; without this the proof at
		// response time is an instant check that withholds a derived
		// answer the caller waited for relations alone.
		if in.freshness.requireFresh && in.freshness.scope == "derived" {
			comp.derivedLabel = s.awaitScopedFreshness(ctx, "derived", change.impactIDs, in.keys, budget.bound(in.relationsBy))
			if comp.derivedLabel.state != "" {
				return comp, nil // the caller refuses on the derived tier
			}
		}
	}
	walkCtx, waits := withImpactCoordinationWaits(impactWalkContext(ctx, in.freshness))
	impact, enrichment, err := s.analyzeDiffImpactBudget(walkCtx, budget, change)
	if err != nil {
		return nil, err
	}
	comp.impact, comp.enrichment, comp.cutShort = impact, enrichment, waits.cutShort()
	return comp, nil
}

// detectComputeShared runs detectCompute, sharing it with identical
// concurrent calls when the call is shareable. coalesced and age describe a
// call that joined another's computation.
func (s *Server) detectComputeShared(ctx context.Context, budget *detectBudget, key detectFlightKey, shareable bool, in detectComputeInput) (comp *detectComputation, coalesced bool, age time.Duration, err error) {
	// An explicit freshness policy belongs to one request. The detached
	// worker only shares the default canonical freshness policy.
	if !shareable || in.freshness.requireFresh || in.freshness.hasDeadline {
		comp, err = s.detectCompute(ctx, budget, in)
		return comp, false, 0, err
	}
	deadline := budget.flightWaitBy(ctx)
	var answerBy <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		answerBy = timer.C
	}
	partial := func() *detectComputation {
		budget.hit(detectPhaseLower)
		return &detectComputation{
			diff:     in.diff,
			unjoined: append([]string(nil), in.diff.ChangedFiles...),
			waitCut:  true,
		}
	}
	for {
		if callerCancelled(ctx) {
			return nil, false, 0, ctx.Err()
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return partial(), false, 0, nil
		}
		f, leader, draining := s.detectFlights.join(ctx, key, budget)
		if leader {
			go s.runDetectFlight(key, f, in)
		}
		cut, err := waitDetectFlight(ctx, f, answerBy)
		if !draining {
			s.detectFlights.leave(f)
			if !leader {
				coalesced, age = true, time.Since(f.started)
			}
		}
		if err != nil {
			return nil, coalesced, age, err
		}
		if cut {
			return partial(), coalesced, age, nil
		}
		if !draining {
			budget.absorb(f.budget)
			if f.err == nil && f.comp.readErr != nil {
				// The request middleware refuses an answer read past a failed
				// read. It looks at this caller's own record.
				if !hasContractCoreReadErrors(ctx) {
					return nil, coalesced, age, f.comp.readErr
				}
				recordContractCoreReadError(ctx, f.comp.readErr)
			}
			return f.comp, coalesced, age, f.err
		}
	}
}

func (s *Server) runDetectFlight(key detectFlightKey, f *detectFlight, in detectComputeInput) {
	var comp *detectComputation
	var err error
	defer func() {
		// The request goroutine's panic recovery does not cover this one.
		if r := recover(); r != nil {
			comp, err = nil, fmt.Errorf("detect computation panicked: %v", r)
			if s.logger != nil {
				s.logger.Error("detect_changes shared computation panicked", zap.Any("panic", r))
			}
		}
		s.detectFlights.finish(key, f, comp, err)
	}()
	// The starting caller's reader ends with its request, and its record of
	// failed reads is its own. The run outlives that caller, so it reads
	// through a reader of its own and reports a failed read to every caller.
	ctx := withContractCoreReadErrors(f.ctx)
	in.reader = s.readerFor(ctx)
	comp, err = s.detectCompute(ctx, f.budget, in)
	if comp != nil {
		comp.readErr = contractCoreReadError(ctx)
	}
}

// detectFlightKeyFor builds the flight key of a canonical-lane call, or
// reports that the call reads request-scoped state and must run alone.
func (s *Server) detectFlightKeyFor(ctx context.Context, checkoutScoped bool, repoRoot, repoPrefix, scope, baseRef string, requireFresh bool, diff *analysis.DiffResult) (detectFlightKey, bool) {
	if checkoutScoped || requestViewFromContext(ctx).routed() || OverlayViewFromContext(ctx) != nil ||
		len(requestProjectionLayers(ctx)) > 0 {
		return detectFlightKey{}, false
	}
	if status := contractConsumerStatusFromContext(ctx); status != nil && status.navigate {
		return detectFlightKey{}, false
	}
	revision, known := s.detectGraphRevision()
	if !known {
		return detectFlightKey{}, false
	}
	return detectFlightKey{
		session:      detectSessionIdentity(s.sessionRepoCeiling(ctx)),
		repoPrefix:   repoPrefix,
		repoRoot:     repoRoot,
		scope:        scope,
		baseRef:      baseRef,
		diff:         detectDiffFingerprint(repoRoot, diff),
		generation:   fmt.Sprintf("%p/%d/%d", s.graph, s.analysisViewGeneration(), revision),
		requireFresh: requireFresh,
	}, true
}

// detectGraphRevision counts the committed changes of the graph a canonical
// call reads: a call that starts after a save was indexed must not join a
// computation that read the graph before it. Edits in other worktrees do not
// move it.
func (s *Server) detectGraphRevision() (uint64, bool) {
	if writer, _ := s.analysisGenerationBackends(); writer != nil {
		return writer.AnalysisMutationRevision(), true
	}
	return readerSearchMutationRevision(s.graph)
}

func detectSessionIdentity(ceiling map[string]bool) string {
	if ceiling == nil {
		return "*"
	}
	repos := make([]string, 0, len(ceiling))
	for repo, allowed := range ceiling {
		if allowed {
			repos = append(repos, repo)
		}
	}
	sort.Strings(repos)
	return strings.Join(repos, "\x00")
}

// detectDiffFingerprint identifies what the symbol join takes from the working
// tree: the caller's diff, and the state of its untracked files, which are
// parsed from disk while the graph does not hold them.
func detectDiffFingerprint(repoRoot string, diff *analysis.DiffResult) string {
	h := sha256.New()
	diff.WriteIdentity(h)
	for _, fc := range diff.FileChanges {
		if !fc.Untracked {
			continue
		}
		if info, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(fc.Path))); err == nil {
			fmt.Fprintf(h, "%d %d\n", info.Size(), info.ModTime().UnixNano())
		} else {
			fmt.Fprintln(h, "unreadable")
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
