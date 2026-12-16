package mcp

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/analysis"
)

// Phase budgets for detect_changes.
//
// Each phase used to carry its own fixed cap (git and lowering a shared 30 s,
// impact 3 s, memberships the request lifetime), so their sum could run past
// the tool deadline and a finished answer was then thrown away. A detectBudget
// derives a soft deadline from the request deadline minus a serialization
// reserve, and gives each phase min(its fixed cap, its share of the time left
// when the phase starts). A phase that runs out returns what it has and the
// response says so; only a caller's cancel still ends the call with an error.
// Without a request deadline (embedded callers, tests) every phase keeps its
// fixed cap, which is today's behaviour.
const (
	detectSerializeReserve = 2 * time.Second

	detectGitCap      = 30 * time.Second
	detectLowerCap    = 30 * time.Second
	detectImpactCap   = defaultDiffImpactBudget
	detectGitShare    = 0.40
	detectLowerShare  = 0.25
	detectImpactShare = 0.25
	// Memberships take the rest of the soft deadline, with no fixed cap.
	detectMembershipShare = 1.0

	// detectMaxBoundaries and detectMaxUnjoinedFiles cap the lists a detect
	// response carries; the flags beside them say the answer is partial.
	detectMaxBoundaries    = 16
	detectMaxUnjoinedFiles = 32
)

// Phase names: the keys of timings_ms and of the budget-hit log field.
const (
	detectPhaseFreshness   = "freshness"
	detectPhaseGitDiff     = "git_diff"
	detectPhaseLower       = "lower"
	detectPhaseImpact      = "impact"
	detectPhaseMemberships = "memberships"
	detectPhaseSerialize   = "serialize"
)

var detectPhases = []string{
	detectPhaseFreshness, detectPhaseGitDiff, detectPhaseLower,
	detectPhaseImpact, detectPhaseMemberships, detectPhaseSerialize,
}

// Test seams: the git diff and the impact walk are the two phases a test
// cannot slow down through a store wrapper.
var (
	detectGitDiffFn = func(ctx context.Context, repoRoot, repoPrefix, scope, baseRef string) (*analysis.DiffResult, error) {
		return analysis.MapGitWorktreeChangesContext(ctx, nil, repoRoot, repoPrefix, scope, baseRef)
	}
	detectImpactFn = analysis.AnalyzeImpactContext
)

type detectBudget struct {
	soft    time.Time // zero: no effective deadline
	gitSoft time.Time // caller budget before the optional answer timer

	mu      sync.Mutex
	timings map[string]time.Duration
	hits    []string
	lastEnd time.Time
}

func newDetectBudget(ctx context.Context) *detectBudget {
	b := &detectBudget{timings: make(map[string]time.Duration, len(detectPhases)), lastEnd: time.Now()}
	if deadline, ok := ctx.Deadline(); ok {
		b.soft = deadline.Add(-detectSerializeReserve)
	}
	b.gitSoft = b.soft
	if answer, ok := ctx.Value(detectByDeadlineRunKey{}).(time.Time); ok {
		reserve := min(detectSerializeReserve, max(time.Until(answer), 0)/4)
		answerSoft := answer.Add(-reserve)
		if b.soft.IsZero() || answerSoft.Before(b.soft) {
			b.soft = answerSoft
		}
	}
	return b
}

// phaseContext bounds one phase: min(limit, share × time left before the soft
// deadline). A limit <= 0 means the phase has no fixed cap. With neither a cap
// nor a request deadline the phase is bounded by ctx alone.
func (b *detectBudget) phaseContext(ctx context.Context, limit time.Duration, share float64) (context.Context, context.CancelFunc) {
	return detectPhaseContext(ctx, b.soft, limit, share)
}

func detectPhaseContext(ctx context.Context, soft time.Time, limit time.Duration, share float64) (context.Context, context.CancelFunc) {
	if !soft.IsZero() {
		remaining := max(time.Until(soft), 0)
		if part := time.Duration(float64(remaining) * share); limit <= 0 || part < limit {
			limit = part
		}
		return context.WithTimeout(ctx, limit)
	}
	if limit <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, limit)
}

// bound caps a wait deadline at the soft deadline.
func (b *detectBudget) bound(deadline time.Time) time.Time {
	if !b.soft.IsZero() && b.soft.Before(deadline) {
		return b.soft
	}
	return deadline
}

// fork returns a budget with the same soft deadline and no timings, for a
// computation shared by several callers.
func (b *detectBudget) fork() *detectBudget {
	return &detectBudget{soft: b.soft, timings: make(map[string]time.Duration, len(detectPhases)), lastEnd: time.Now()}
}

// absorb adds another budget's phase timings and budget hits to b.
func (b *detectBudget) absorb(other *detectBudget) {
	other.mu.Lock()
	timings := make(map[string]time.Duration, len(other.timings))
	for phase, d := range other.timings {
		timings[phase] = d
	}
	hits := append([]string(nil), other.hits...)
	other.mu.Unlock()
	for phase, d := range timings {
		b.add(phase, d)
	}
	for _, phase := range hits {
		b.hit(phase)
	}
}

// record adds a phase's elapsed time.
func (b *detectBudget) record(phase string, started time.Time) {
	b.add(phase, time.Since(started))
}

func (b *detectBudget) add(phase string, elapsed time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.timings[phase] += elapsed
	b.lastEnd = time.Now()
}

// hit records that a phase ran out of its budget. The answer is then partial
// and must not claim complete:true.
func (b *detectBudget) hit(phase string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, prior := range b.hits {
		if prior == phase {
			return
		}
	}
	b.hits = append(b.hits, phase)
}

func (b *detectBudget) budgetHits() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	hits := append([]string(nil), b.hits...)
	sort.Strings(hits)
	return hits
}

// timingsMS renders every phase, zero for one that did not run. serialize is
// the time since the last measured phase ended, taken just before the
// response is marshalled.
func (b *detectBudget) timingsMS() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.timings[detectPhaseSerialize] = time.Since(b.lastEnd)
	out := make(map[string]int64, len(detectPhases))
	for _, phase := range detectPhases {
		out[phase] = b.timings[phase].Milliseconds()
	}
	return out
}

// softExpired reports a phase that ran out of its own budget while its caller
// is still waiting, as opposed to the caller cancelling or its deadline
// passing.
func softExpired(phaseCtx, parent context.Context) bool {
	return phaseCtx.Err() != nil && parent.Err() == nil
}

// callerCancelled reports a caller that gave up: such a call returns its
// context error promptly instead of a partial answer.
func callerCancelled(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.Canceled)
}

func capStrings(values []string, limit int) []string {
	if len(values) > limit {
		return values[:limit]
	}
	return values
}
