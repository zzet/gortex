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

// detectImpactCap is the impact phase's fixed cap; a variable so a test can
// hold the walk for longer.
var detectImpactCap = defaultDiffImpactBudget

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

	// These are used only by the detached canonical computation.
	shared bool
	active *detectFlightPhase // guarded by mu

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
	if b.shared {
		return b.flightPhaseContext(ctx, limit, share)
	}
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
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.soft.IsZero() && b.soft.Before(deadline) {
		return b.soft
	}
	return deadline
}

// fork returns a budget with the same soft deadline and no timings, for a
// computation shared by several callers.
func (b *detectBudget) fork() *detectBudget {
	return &detectBudget{
		soft: b.soft, shared: true,
		timings: make(map[string]time.Duration, len(detectPhases)), lastEnd: time.Now(),
	}
}

// extendFlight lets a later waiter extend the shared phase without changing
// earlier waiters' answer timers. A zero soft deadline gives the phase its
// fixed cap. The last waiter still controls the worker's cancellation.
func (b *detectBudget) extendFlight(soft time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.soft.IsZero() || (!soft.IsZero() && !soft.After(b.soft)) {
		return
	}
	b.soft = soft
	if b.active != nil {
		b.resetFlightPhaseLocked(b.active)
	}
}

type detectFlightPhase struct {
	started time.Time
	cap     time.Duration
	share   float64
	cancel  context.CancelFunc
	timer   *time.Timer
}

// flightPhaseContext preserves the phase's cap from phase start and lets a
// new waiter extend the caller-budget portion while the phase is in flight.
func (b *detectBudget) flightPhaseContext(parent context.Context, cap time.Duration, share float64) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	phase := &detectFlightPhase{started: time.Now(), cap: cap, share: share, cancel: cancel}
	b.mu.Lock()
	b.active = phase
	b.resetFlightPhaseLocked(phase)
	b.mu.Unlock()
	return ctx, func() {
		b.mu.Lock()
		if b.active == phase {
			b.active = nil
		}
		if phase.timer != nil {
			phase.timer.Stop()
		}
		b.mu.Unlock()
		cancel()
	}
}

func (b *detectBudget) resetFlightPhaseLocked(phase *detectFlightPhase) {
	if phase.timer != nil {
		phase.timer.Stop()
		phase.timer = nil
	}
	limit := phase.cap
	if !b.soft.IsZero() {
		part := time.Duration(float64(max(b.soft.Sub(phase.started), 0)) * phase.share)
		if limit <= 0 || part < limit {
			limit = part
		}
	} else if limit <= 0 {
		return
	}
	deadline := phase.started.Add(limit)
	if !time.Now().Before(deadline) {
		phase.cancel()
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(deadline), func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		// Stop can race a callback from the previous deadline.
		if b.active == phase && phase.timer == timer {
			phase.cancel()
		}
	})
	phase.timer = timer
}

// flightWaitBy leaves half the applicable serialization reserve for the
// caller's own response. The parsed answer timer can precede ctx.Deadline.
func (b *detectBudget) flightWaitBy(ctx context.Context) time.Time {
	deadline, _ := ctx.Deadline()
	if explicit, ok := ctx.Value(detectByDeadlineRunKey{}).(time.Time); ok &&
		(deadline.IsZero() || explicit.Before(deadline)) {
		deadline = explicit
	}
	if deadline.IsZero() || b.soft.IsZero() {
		return deadline
	}
	return b.soft.Add(deadline.Sub(b.soft) / 2)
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

// timingsMS renders every phase, zero for one that did not run. serialize
// measures time since the last measured phase ended. The response takes
// its sample before rendering and the debug log takes one after rendering.
func (b *detectBudget) timingsMS() map[string]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.timings[detectPhaseSerialize] = time.Since(b.lastEnd)
	out := make(map[string]int64, len(detectPhases))
	for _, phase := range detectPhases {
		out[phase] = 0
	}
	for phase, elapsed := range b.timings {
		out[phase] = elapsed.Milliseconds()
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
