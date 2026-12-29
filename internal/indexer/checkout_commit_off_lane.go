package indexer

import "context"

// The first part of a commit build (parse, resolve, type check) is nearly all of
// it, and its result is held in memory. It runs outside the build lane, so a save
// elsewhere does not wait for it. The build is back in the lane, and has checked
// that its commit, base and ancestors are still the same, before it writes the
// first row of its graph.
//
// A build stays in the lane when an ancestor can change in place, when it goes on
// from a parked or refused one, when an edit's type check could not run beside its
// own, and when its last pass outside the lane had to make room for another one.
// So does a type-check repair: it never queues, and its own checkout's edits end
// it through the lane it holds.

// offLanePass is the way back into the lane. A nil one is already there.
type offLanePass struct {
	enterLane  func(context.Context) error
	openWindow func(context.Context) error
	inLane     bool
	// stop ends the pass unless it is back in the lane.
	stop func()
}

func (p *offLanePass) enter(ctx context.Context) error {
	if p == nil || p.inLane {
		return nil
	}
	if err := p.enterLane(ctx); err != nil {
		return err
	}
	p.inLane = true
	if p.openWindow == nil {
		return nil
	}
	return p.openWindow(ctx)
}

// leaveLaneForCommitPass gives the lane back and waits for the one place there is
// for such a pass. It returns nil for a build that stays in the lane. finished
// gives the place back.
func (c *CheckoutCoordinator) leaveLaneForCommitPass(ctx context.Context, base primaryBase, identity GenerationIdentity, reader LayerBase) (pass *offLanePass, finished func(), err error) {
	stay := func() {}
	lane, _ := ctx.Value(importBuildLaneKey{}).(*importBuildLane)
	yield, _ := ctx.Value(buildCommitPointKey{}).(*backgroundLaneYield)
	// A promoted cycle also carries a yield for its eventual route flip,
	// but its current turn is interactive and must not queue to come back.
	if lane == nil || lane.detached || yield == nil || c.commitPassInLane || typecheckRepairFrom(ctx) != nil || c.gate.heldInteractive() || !c.builder.Semantic.CommittedPassLeavesRoom() {
		return nil, stay, nil
	}
	ancestry, immutable := captureCommitAncestry(c.store, reader)
	if !immutable {
		return nil, stay, nil
	}
	for next := yield; next != nil; next = next.following() {
		yield = next
	}
	lane.gate.letLaneGo(attemptFrom(ctx))
	if !lane.detach() {
		return nil, stay, ctx.Err()
	}
	lane.detached = true
	release, err := lane.gate.acquirePlace(ctx, &lane.gate.commitPass)
	if err != nil {
		return nil, stay, err
	}
	unchanged := c.commitInputsCheck(base, identity, ancestry)
	return &offLanePass{
		stop: yield.giveUp,
		enterLane: func(ctx context.Context) error {
			// Stopped while it writes its rows, the pass would start over.
			yield.hold()
			if _, err := lane.reenter(ctx, true); err != nil {
				return err
			}
			return unchanged(ctx)
		},
	}, func() {
		c.commitPassInLane = yield.Yielded()
		release()
	}, nil
}
