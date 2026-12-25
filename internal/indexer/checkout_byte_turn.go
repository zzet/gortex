package indexer

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// Writers go before builds: a physical edit interrupts this checkout's
// unpublished build and holds the next one back. Writers that never pause would
// keep every refresh waiting, so a refresh they held back for byteTurnAfter
// gets a turn between them:
//
//   - the turn is one cycle. Until byteTurnLimit it is not interrupted, and
//     writers that arrive wait for it; past the limit they interrupt it like
//     any build, so a working-tree pass that has begun still ends and is
//     published (holdByteMutation);
//   - the next turn is at least byteTurnAfter after the end of this one, and as
//     many writers as wait at its end go first. A turn that kept nothing or ran
//     past its limit doubles that pause, up to byteTurnMaxPause. Only a step that
//     fit ends the backoff, or a build that no writer waited for. A break alone
//     does not;
//   - what a turn does is kept. A commit layer does not depend on the working
//     tree, so it is built while writers pass and routed by the next turn. They
//     do not wait for it, so it needs no holdCommitBuild. A
//     working tree is built in steps: one that took too long makes the next one
//     smaller, one that left room lets it grow again.
var (
	byteTurnAfter = 3 * time.Second
	// byteTurnMaxPause bounds what turns that never fit cost the writers: on a
	// repository of 10,000 files about 1% of the time, as long as no build gets
	// through. Each one that does, in a break, starts the pauses over: with a
	// 30 s break after every minute or two of edits that is up to about 10%.
	byteTurnMaxPause = 5 * time.Minute
	// byteTurnLimit is not the longest hold. A build notices the interruption
	// only between its larger reads, up to 2 s later on a repository of 10,000
	// files, and what follows a commit, such as a chain fold, is not interrupted.
	byteTurnLimit = 1500 * time.Millisecond
)

const (
	// byteTurnShrink is how much smaller the step after an overrun is.
	byteTurnShrink = 4
	// byteTurnLoggedPaths bounds the paths the log names for one step.
	byteTurnLoggedPaths = 3
)

type byteTurnUnlockKey struct{}

// errCommitBuiltBesideWriters ends a turn whose commit layer was built without
// the cycle lock: the layer is kept, and the next cycle routes it.
var errCommitBuiltBesideWriters = errors.New("indexer: commit layer built beside writers")

// errCommitParentDeclined ends a turn that found, after it gave the cycle lock
// up, that the commit layer cannot be built over a borrowed parent.
var errCommitParentDeclined = errors.New("indexer: borrowed commit parent declined beside writers")

// noteHeldBackLocked records that writers hold a waiting refresh back. Caller
// holds byteMu.
func (c *CheckoutCoordinator) noteHeldBackLocked(oldest time.Time) {
	if c.byteHeldSince.IsZero() && !oldest.IsZero() {
		c.byteHeldSince = time.Now()
	}
}

// byteTurnDueLocked reports whether the next cycle is a turn. A refresh
// admitted after the holding back began counts from its own admission. Caller
// holds byteMu.
func (c *CheckoutCoordinator) byteTurnDueLocked(oldest time.Time) bool {
	if oldest.IsZero() || c.byteHeldSince.IsZero() || c.byteTurnPass > 0 {
		return false
	}
	since := c.byteHeldSince
	if oldest.After(since) {
		since = oldest
	}
	return time.Since(since) >= c.byteTurnPauseLocked()
}

// byteTurnPauseLocked is how long writers go undisturbed before the next turn.
// Caller holds byteMu.
func (c *CheckoutCoordinator) byteTurnPauseLocked() time.Duration {
	pause := byteTurnAfter
	for range c.byteTurnsLost {
		if pause *= 2; pause >= byteTurnMaxPause {
			return byteTurnMaxPause
		}
	}
	return pause
}

// finishByteTurnLocked settles the turn state at the end of an attempt and
// reports whether a turn that held writers kept nothing. One that kept its step
// but ran past the limit is no progress for the pause either: writers would wait
// for one such step after the other. Caller holds byteMu.
func (c *CheckoutCoordinator) finishByteTurnLocked(a *byteMutationAttempt, committed bool, oldest time.Time) (lost bool) {
	if a.turn {
		c.byteTurnPass = c.byteDemand
		kept := committed || a.kept || a.settled
		if kept && !a.expired {
			c.byteTurnsLost = 0
		} else if a.limit != nil {
			// Also a turn that began as the writers stopped, built on through
			// the break and was interrupted by the next edit.
			c.byteTurnsLost, lost = c.byteTurnsLost+1, !kept
		}
		if a.limit != nil { // it had the cycle lock
			a.limit.Stop()
			c.byteHeldSince = time.Now()
		}
		if took := time.Since(a.started); a.started.IsZero() {
			// Another checkout's build kept the lane: this says nothing about
			// the step.
		} else if a.expired {
			c.byteTurnFiles = max(1, a.files/byteTurnShrink)
		} else if committed {
			// A step costs at most in proportion to its files, so this many
			// times as many still leave a quarter of the limit.
			room := max(1, int(byteTurnLimit*3/4/max(took, time.Millisecond)))
			c.byteTurnFiles = min(importInteractivePaths, a.files*room)
		}
	}
	if oldest.IsZero() || committed && !a.turn {
		c.byteHeldSince = time.Time{}
		// The next edit of a steady writer finds no other refresh waiting if the
		// last step served them all. That is no reason to forget how long the
		// step took, so only one that held no writer too long starts over.
		if a.turn && !a.expired || !a.turn && !a.wanted {
			c.byteTurnFiles, c.byteTurnsLost = 0, 0
		}
	}
	return lost
}

// logByteTurn says how a turn that held writers ended. One that keeps running
// into its limit keeps the refresh behind, so the log names what did not fit.
func (c *CheckoutCoordinator) logByteTurn(a *byteMutationAttempt, lost bool, turnsLost int, pause time.Duration) {
	if a.limit == nil || c.logger == nil {
		return
	}
	fields := []zap.Field{
		zap.String("checkout", c.checkoutID), zap.Duration("held", time.Since(a.locked)),
		zap.String("phase", a.build.progressPhase()), zap.Int("step_files", a.files),
		zap.Int("paths", a.carried), zap.Strings("first_paths", a.paths),
	}
	if !lost && !a.expired {
		c.logger.Debug("checkout coordinator: build turn between writers ended", fields...)
		return
	}
	fields = append(fields, zap.Bool("kept", !lost), zap.Int("turns_that_did_not_fit", turnsLost), zap.Duration("next_turn_in", pause))
	switch {
	case !lost:
		c.logger.Info("checkout coordinator: build turn between writers ran past its limit", fields...)
	case a.started.IsZero():
		c.logger.Info("checkout coordinator: build turn between writers did not get the build lane", fields...)
	case !a.expired:
		c.logger.Info("checkout coordinator: build turn between writers kept nothing", fields...)
	case a.carried > 1:
		c.logger.Info("checkout coordinator: build step does not fit between writers; trying a smaller one", fields...)
	default:
		c.logger.Warn("checkout coordinator: refresh is stuck, a single build step does not fit between writers", fields...)
	}
}

// byteTurnFrom is the turn a cycle runs in, nil for an ordinary cycle.
func byteTurnFrom(ctx context.Context) *byteMutationAttempt {
	if a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt); a != nil && a.turn {
		return a
	}
	return nil
}

// keepByteTurn notes that a turn's cycle did something that outlasts it without
// publishing a layer.
func keepByteTurn(ctx context.Context) {
	if a := byteTurnFrom(ctx); a != nil {
		a.kept = true
	}
}

// byteTurnStep is how many files a turn's working-tree build may carry, and what
// to tell the paths it does carry. Zero and nil outside a turn.
func byteTurnStep(ctx context.Context) (files int, carries func([]LayerPathChange)) {
	a := byteTurnFrom(ctx)
	if a == nil {
		return 0, nil
	}
	return a.files, func(step []LayerPathChange) {
		a.carried, a.paths = len(step), nil
		for _, change := range step[:min(len(step), byteTurnLoggedPaths)] {
			a.paths = append(a.paths, change.Path)
		}
	}
}

// holdWriters makes writers that arrive from now on wait for the turn, so the
// cycle is not outrun to the cycle lock. Its checks before this ran beside them.
func (c *CheckoutCoordinator) holdWriters(turn *byteMutationAttempt) {
	if turn == nil {
		return
	}
	c.byteMu.Lock()
	turn.holding = true
	if c.byteDemand > 0 {
		turn.interrupt() // cancels nothing before the limit
	}
	c.byteMu.Unlock()
}

// limitTurn starts the turn's clock. The caller has just taken the cycle lock.
func (c *CheckoutCoordinator) limitTurn(turn *byteMutationAttempt) {
	viewmetrics.Count(viewmetrics.CheckoutByteHandoffTotal, viewmetrics.ByteHandoffTurn)
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	turn.locked = time.Now()
	turn.limit = time.AfterFunc(byteTurnLimit, func() {
		c.byteMu.Lock()
		defer c.byteMu.Unlock()
		if c.byteAttempt != turn || !turn.holding {
			return
		}
		turn.mu.Lock()
		turn.expired = true
		turn.mu.Unlock()
		if c.byteDemand > 0 {
			turn.interrupt()
		}
	})
}

// startTurnStep notes that the turn got the build lane, and the build whose
// progress it is judged by.
func (c *CheckoutCoordinator) startTurnStep(ctx context.Context, turn *byteMutationAttempt) {
	if turn == nil {
		return
	}
	turn.build = attemptFrom(ctx)
	c.byteMu.Lock()
	turn.started = time.Now()
	c.byteMu.Unlock()
}

// letWritersPass gives the cycle lock up for the commit build that follows. The
// layer is a function of two committed trees, so edits do not outdate it; the
// caller must keep it without touching the route. It reports false when the
// cycle keeps the lock, because it runs in no turn.
func (c *CheckoutCoordinator) letWritersPass(ctx context.Context) bool {
	unlock, _ := ctx.Value(byteTurnUnlockKey{}).(func())
	turn := byteTurnFrom(ctx)
	if turn == nil || unlock == nil {
		return false
	}
	c.byteMu.Lock()
	if turn.expired {
		c.byteMu.Unlock()
		return false
	}
	turn.holding = false
	turn.limit.Stop()
	turn.mu.Lock()
	turn.wanted = false // nobody waits for this build any more
	turn.mu.Unlock()
	c.byteMu.Unlock()
	unlock()
	turn.release()
	return true
}
