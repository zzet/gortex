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
//     any build;
//   - as many writers as wait when it ends go before the next turn, and if it
//     did not even get the build lane, the next one is byteTurnAfter away;
//   - what it does is kept. A commit layer does not depend on the working tree,
//     so it is built while writers pass and routed by the next turn. A working
//     tree is built in steps; one that did not fit makes the next one smaller,
//     one that fit easily lets it grow again.
var (
	byteTurnAfter = 3 * time.Second
	// byteTurnLimit leaves a build time to notice the interruption, so that no
	// writer waits 2 s for one turn.
	byteTurnLimit = 1500 * time.Millisecond
)

// byteTurnScale is how much a step shrinks when a turn ran out, and how much it
// grows when the larger step should still fit.
const byteTurnScale = 4

type byteTurnUnlockKey struct{}

// errCommitBuiltBesideWriters ends a turn whose commit layer was built without
// the cycle lock: the layer is kept, and the next cycle routes it.
var errCommitBuiltBesideWriters = errors.New("indexer: commit layer built beside writers")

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
	return time.Since(since) >= byteTurnAfter
}

// finishByteTurnLocked settles the turn state at the end of an attempt. Caller
// holds byteMu.
func (c *CheckoutCoordinator) finishByteTurnLocked(a *byteMutationAttempt, committed bool, oldest time.Time) {
	if a.limit != nil {
		a.limit.Stop()
	}
	if a.turn {
		c.byteTurnPass = c.byteDemand
		switch {
		case a.started.IsZero():
			// Another checkout's build kept the lane. Holding writers again at
			// once would not get it any sooner.
			if a.expired {
				c.byteHeldSince = time.Now()
			}
		case context.Cause(a.ctx) == errByteMutationHandoff:
			c.byteTurnFiles = max(1, a.files/byteTurnScale)
		case committed && time.Since(a.started) < byteTurnLimit/byteTurnScale:
			c.byteTurnFiles = min(importInteractivePaths, a.files*byteTurnScale)
		}
	}
	if oldest.IsZero() || committed && !a.turn {
		c.byteHeldSince, c.byteTurnFiles = time.Time{}, 0
	}
}

// byteTurnFrom is the turn a cycle runs in, nil for an ordinary cycle.
func byteTurnFrom(ctx context.Context) *byteMutationAttempt {
	if a, _ := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt); a != nil && a.turn {
		return a
	}
	return nil
}

// byteTurnStepFiles is how many files a turn's working-tree build may carry,
// zero outside a turn.
func byteTurnStepFiles(ctx context.Context) int {
	if a := byteTurnFrom(ctx); a != nil {
		return a.files
	}
	return 0
}

// holdWriters makes writers that arrive from now on wait for the turn, so the
// cycle is not outrun to the cycle lock. Its checks before this ran beside them.
func (c *CheckoutCoordinator) holdWriters(turn *byteMutationAttempt) {
	if turn == nil {
		return
	}
	c.byteMu.Lock()
	turn.holding = true
	c.byteMu.Unlock()
}

// limitTurn starts the turn's clock. The caller has just taken the cycle lock.
func (c *CheckoutCoordinator) limitTurn(turn *byteMutationAttempt) {
	viewmetrics.Count(viewmetrics.CheckoutByteHandoffTotal, viewmetrics.ByteHandoffTurn)
	c.byteMu.Lock()
	defer c.byteMu.Unlock()
	turn.limit = time.AfterFunc(byteTurnLimit, func() {
		c.byteMu.Lock()
		defer c.byteMu.Unlock()
		if c.byteAttempt != turn || !turn.holding {
			return
		}
		turn.expired = true
		if c.byteDemand > 0 {
			turn.interrupt()
		}
		if c.logger != nil {
			c.logger.Debug("checkout coordinator: build turn reached its limit",
				zap.String("checkout", c.checkoutID), zap.Int("writers_waiting", c.byteDemand),
				zap.Int("step_files", turn.files))
		}
	})
}

// startTurnStep notes that the turn got the build lane.
func (c *CheckoutCoordinator) startTurnStep(turn *byteMutationAttempt) {
	if turn == nil {
		return
	}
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
	c.byteMu.Unlock()
	unlock()
	turn.release()
	return true
}
