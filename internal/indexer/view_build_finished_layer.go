package indexer

import "context"

// keepLaneFor keeps the lane for a cycle that has a finished layer in hand, until
// its last layer is in use (letLaneGo). Builds that serve an edit may take the lane
// meanwhile and may stop what is left of the cycle. Other builds wait: each is a
// whole one, the finished layer would stay unused for as long as that takes, and a
// checkout without its working-tree layer refuses text search and the edits that
// need its published state. A route flip is no whole build: it goes ahead too, since
// its own checkout waits behind it (AcquireFlipForFamily). What its cycle has left
// after the flip is one again, and waits like the others.
//
// While an edit waits for the finished layer, or for a build that wants the lane,
// that edit goes first: the build it waits for gets the kept lane as well, and
// saves and tickets wait until the layer is in use. A ticket's edit is on disk
// already, and its rebuild takes many times as long as what is left here.
//
// What is left is two route writes and a working-tree build, and it belongs to the
// turn the cycle already had (recordPriorityLocked). Every waiting build has its
// chance again when it ends, so a stream of finished layers starves no one. For the
// same reason a build that got in between does not take over the kept lane: one
// after the other could.
func (g *ViewBuildGate) keepLaneFor(build *buildAttempt) {
	if g == nil || build == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.keptFor == nil {
		g.keptFor, g.keptHolder = build, g.holder
	}
}

// letLaneGo ends what keepLaneFor began for the same build, if it still lasts.
func (g *ViewBuildGate) letLaneGo(build *buildAttempt) {
	if g == nil || build == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.keptFor != build {
		return
	}
	g.keptFor, g.keptHolder = nil, nil
	g.grantNextLocked()
}

// waitsForKeptLocked reports a build that has to wait because the lane is kept for
// another one (keepLaneFor). Caller holds g.mu.
func (g *ViewBuildGate) waitsForKeptLocked(build *buildAttempt) bool {
	if g.keptFor == nil || g.keptFor == build || build.awaitedByEdit() {
		return false
	}
	return g.keptFor.awaitedByEdit() || !build.servesEdit()
}

// servesEdit reports a build that an edit waits for, a save on disk, or a question
// about the newest state: their own one, or one that was queued before and that
// their ticket pushed.
func (a *buildAttempt) servesEdit() bool {
	return a != nil && (a.request.Kind == "checkout_mutation" || a.request.Kind == "save" || a.request.Kind == "refresh_ticket" ||
		a.request.PromotedBy == "refresh_ticket")
}

// awaitedByEdit reports a build that an edit cannot start without: the edit's own
// one, or one whose checkout a source mutation is waiting for.
func (a *buildAttempt) awaitedByEdit() bool {
	return a != nil && (a.request.Kind == "checkout_mutation" || a.editWaiting != nil && a.editWaiting())
}

// keepLane keeps the lane for this cycle's finished layers. A ticket's cycle holds
// it to the end anyway, and the fold of a large import has given it back before
// and waits in line.
func (c *CheckoutCoordinator) keepLane(ctx context.Context) {
	if lane, _ := ctx.Value(importBuildLaneKey{}).(*importBuildLane); lane != nil && !lane.detached {
		c.gate.keepLaneFor(attemptFrom(ctx))
	}
}
