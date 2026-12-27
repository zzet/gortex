package indexer

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

// byteMutationAttempt belongs to one coordinator cycle, including its preflight
// and gate queue. The first payload publication commits the entire cycle, even
// when it subsequently builds a dirty layer. It never cancels a refresh ticket.
type byteMutationAttempt struct {
	mu        sync.Mutex
	parent    context.Context
	ctx       context.Context
	cancel    context.CancelCauseFunc
	committed bool
	stopped   bool
	// held: the build runs on although a mutation waits (holdByteMutation,
	// holdCommitBuild). wanted: a mutation waits for this attempt.
	held, wanted bool
	// overdue closes when a commit build has been held for commitBuildWait.
	overdue chan struct{}
	// done releases the writers that wait for this attempt: at its end, or
	// earlier when a turn lets them pass (letWritersPass).
	done     chan struct{}
	doneOnce sync.Once

	// turn marks a cycle writers do not interrupt before its limit, and files
	// is the largest working-tree step it may build (checkout_byte_turn.go).
	// The coordinator's byteMu guards the next ones: holding while arriving
	// writers wait for the turn, locked and started when it got the cycle lock
	// and the build lane, expired once limit has fired (written under mu too).
	turn    bool
	files   int
	holding bool
	expired bool
	locked  time.Time
	started time.Time
	limit   *time.Timer

	// What the cycle itself noted about its turn: it kept something without
	// publishing a layer (keepByteTurn), it brought the route up to date, how
	// far its build got, and the paths of its working-tree step.
	kept    bool
	settled bool
	build   *buildAttempt
	carried int
	paths   []string
}

type byteMutationAttemptKey struct{}

var errByteMutationHandoff = errors.New("indexer: unpublished checkout attempt handed to a byte mutation")

func (a *byteMutationAttempt) interrupt() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.wanted = true
	a.yieldLocked()
}

// yieldLocked cancels the attempt for a mutation that waits. A turn before its
// limit only notes it, so its build leaves out what it can.
func (a *byteMutationAttempt) yieldLocked() {
	if a.wanted && !a.held && (!a.turn || a.expired) && !a.committed && !a.stopped {
		a.cancel(errByteMutationHandoff)
	}
}
func (a *byteMutationAttempt) commit() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() == nil {
		a.committed = true
	}
}

// interrupted reports whether err is what a writer's interruption left of this
// attempt. A transaction it rolled back reports sql.ErrTxDone instead of the
// cancellation.
func (a *byteMutationAttempt) interrupted(err error) bool {
	return (errors.Is(err, context.Canceled) || errors.Is(err, sql.ErrTxDone)) && context.Cause(a.ctx) == errByteMutationHandoff
}

func (a *byteMutationAttempt) outcome(out CheckoutCycle) CheckoutCycle {
	a.settled = out.Err == nil && !out.Rescheduled && !out.Deferred && !out.Held
	if a.interrupted(out.Err) {
		if err := a.parent.Err(); err != nil {
			out.Err = err
			return out
		}
		out.Err = nil
		out.Rescheduled = true
		out.YieldedTo = "byte_mutation"
		if a.turn {
			out.turnRanOutIn = a.build.progressPhase()
		}
	}
	return out
}

func (c *CheckoutCoordinator) beginByteMutationAttempt(ctx context.Context) (context.Context, func(), bool) {
	oldest := c.oldestCheckoutRefresh()
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	turn := c.byteTurnDueLocked(oldest)
	if c.byteDemand > 0 && !turn {
		c.noteHeldBackLocked(oldest)
		return ctx, func() {}, false
	}
	child, cancel := context.WithCancelCause(ctx)
	a := &byteMutationAttempt{parent: ctx, ctx: child, cancel: cancel, done: make(chan struct{}), turn: turn}
	if turn {
		if a.files = c.byteTurnFiles; a.files == 0 {
			a.files = importInteractivePaths
		}
	}
	c.byteAttempt = a
	return context.WithValue(child, byteMutationAttemptKey{}, a), func() {
		oldest := c.oldestCheckoutRefresh()
		c.byteMu.Lock()
		a.mu.Lock()
		a.stopped = true
		committed := a.committed
		a.mu.Unlock()
		if c.byteAttempt == a {
			c.byteAttempt = nil
		}
		lost := c.finishByteTurnLocked(a, committed, oldest)
		turnsLost, pause := c.byteTurnsLost, c.byteTurnPauseLocked()
		c.byteMu.Unlock()
		cancel(nil)
		a.release()
		c.logByteTurn(a, lost, turnsLost, pause)
	}, true
}

func (a *byteMutationAttempt) release() { a.doneOnce.Do(func() { close(a.done) }) }

// acquirePhysicalDemand claims cycleMu immediately when the coordinator is idle
// with no active byte attempt or demand. Otherwise it increments byteDemand,
// interrupts any uncommitted attempt (a turn at its limit, one held by
// holdByteMutation once it is finished), and returns its completion channel so the
// caller can wait before taking cycleMu.
func (c *CheckoutCoordinator) acquirePhysicalDemand() (idle bool, attemptDone <-chan struct{}) {
	oldest := c.oldestCheckoutRefresh()
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	if c.byteAttempt == nil && c.byteDemand == 0 && c.cycleMu.TryLock() {
		return true, nil
	}
	c.byteDemand++
	switch a := c.byteAttempt; {
	case a == nil:
	case !a.turn || a.expired:
		c.noteHeldBackLocked(oldest)
		a.interrupt()
		attemptDone = a.done
	case a.holding:
		a.interrupt() // cancels nothing before the limit
		attemptDone = a.done
	}
	return false, attemptDone
}

// decrementByteDemand releases one busy physical-mutation demand reservation
// without touching cycleMu, so callers can decrement before unlocking cycleMu.
// It reports whether the coordinator has to be woken once they have: the last
// writer left, or a turn is due although others still wait.
func (c *CheckoutCoordinator) decrementByteDemand() (wake bool) {
	oldest := c.oldestCheckoutRefresh()
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	c.byteDemand--
	c.byteTurnPass = max(0, c.byteTurnPass-1)
	return c.byteDemand == 0 || c.byteAttempt == nil && c.byteTurnDueLocked(oldest)
}

// wakeAfterPhysicalDemand resumes coordinator work once a busy physical demand
// reservation that owes it a wake (decrementByteDemand) has released cycleMu.
func (c *CheckoutCoordinator) wakeAfterPhysicalDemand(refreshQueued bool) {
	if refreshQueued || c.checkoutRefreshHighWater() > 0 {
		c.SignalDemand("physical mutation released; serve waiting refresh tickets")
		return
	}
	c.Signal("physical mutation released; resume deferred checkout work")
}

// holdByteMutation keeps a mutation from canceling the build while hold is
// true. Only some of the larger stages of a working-tree pass look at their
// context. Canceled, the pass can run on to the next of them while the mutation
// waits, all of its work is thrown away, and a stream of saves would leave none
// to publish. The end of the hold lets a mutation that waits go first.
//
// A turn is not held. Its writers were promised a limit, and on a large repository
// a whole pass can take a minute: ending at the next of those stages is sooner.
func holdByteMutation(ctx context.Context, hold bool) error {
	if a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt); a != nil {
		a.mu.Lock()
		a.held = hold && !a.turn
		a.yieldLocked()
		a.mu.Unlock()
	}
	return ctx.Err()
}

// commitBuildWait is how long mutations wait for a commit build that they may
// not stop. It leaves time for the working-tree build before a request ends.
var commitBuildWait = 30 * time.Second

// holdCommitBuild holds the build of a commit layer until release is called.
// After a branch switch that build can take minutes: once it has been held for
// commitBuildWait, mutations are refused instead of waiting for its end.
func holdCommitBuild(ctx context.Context) (release func()) {
	a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	if a == nil {
		return func() {}
	}
	overdue := make(chan struct{})
	timer := time.AfterFunc(commitBuildWait, func() { close(overdue) })
	a.mu.Lock()
	a.held, a.overdue = true, overdue
	a.mu.Unlock()
	return func() {
		timer.Stop()
		a.mu.Lock()
		a.held, a.overdue = false, nil
		a.yieldLocked()
		a.mu.Unlock()
	}
}

// overdueCommitBuild is closed when a mutation should no longer wait for the
// running attempt; nil, which never is, without a held commit build.
func (c *CheckoutCoordinator) overdueCommitBuild() <-chan struct{} {
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	a := c.byteAttempt
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.overdue
}

// byteMutationWanted reports that a mutation has asked for the attempt that ctx
// belongs to, also when it has been refused meanwhile: it will come back.
func byteMutationWanted(ctx context.Context) bool {
	a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.wanted
}

// openToByteMutation suspends a hold for a stage that does stop when it is
// canceled; resume restores the hold after it. waiting reports a mutation that
// waits already: the caller skips the stage, and a hold stays. In a turn, which
// has no hold, it still says so.
func openToByteMutation(ctx context.Context) (waiting bool, resume func()) {
	a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	if a == nil {
		return false, func() {}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case !a.held && !a.turn:
		return false, func() {}
	case a.wanted:
		return true, func() {}
	case !a.held:
		return false, func() {}
	}
	a.held = false
	return false, func() { _ = holdByteMutation(ctx, true) }
}

func byteMutationOwnCancellation(ctx context.Context, err error) bool {
	a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	return a != nil && a.interrupted(err)
}
func byteMutationCycleOutcome(ctx context.Context, out CheckoutCycle) CheckoutCycle {
	if a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt); a != nil {
		return a.outcome(out)
	}
	return out
}
