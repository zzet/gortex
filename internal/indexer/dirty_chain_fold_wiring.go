package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// The stepped chain fold, wired into the compactor.
//
// The background compaction folds the chain in steps (the store's ChainFold)
// instead of one long copy it has to abandon whenever an edit arrives:
//
//   - it takes the build lane only for its checks, and gives it back before
//     the first step; an edit builds and publishes above the chain while the
//     steps run, and the store hands a step back to an edit's write;
//   - the edit cycle no longer cancels it (cancelDirtyChainCompaction with
//     compactionYieldForegroundCycle stands down while it steps), nor does a
//     new schedule replace it;
//   - it lands under the cycle lock (landChainFold): a flip when nothing was
//     published above it, a re-base of the lowest layer above it otherwise,
//     and the preferred parent when the route moved on;
//   - while it runs, parent selection counts its layers as one
//     (chainBoundAction): an edit keeps chaining above it up to the physical
//     bound, and at the bound folds only the layers above it, in its own
//     cycle.

// steppedChainFoldEnabled is a test seam: off, the compactor copies the chain
// at once and yields to foreground work, as before.
var steppedChainFoldEnabled = true

// compactionYieldForegroundCycle is the reason the edit cycle gives when it
// asks the compaction to yield.
const compactionYieldForegroundCycle = "foreground cycle"

// compactionYieldsToEdits are the reasons an edit gives when it asks the
// compaction to yield: the edit cycle, and the synchronous republish of an
// MCP edit (CheckoutMutation.Refresh). A stepped fold stands down for them;
// a transition of the checkout or the coordinator's shutdown still cancels.
var compactionYieldsToEdits = map[string]bool{
	compactionYieldForegroundCycle:  true,
	compactionYieldCheckoutMutation: true,
}

// compactionYieldCheckoutMutation is the reason an MCP edit's republish gives.
const compactionYieldCheckoutMutation = "synchronous checkout mutation"

// storeChainFoldBackend is chainFoldBackend over the store.
type storeChainFoldBackend struct{ store *store_sqlite.Store }

// foldDestinationOwnership belongs to one compaction attempt, rather than
// one Begin call. Its Store flight protects the output even with no reader
// lease manager, across retry gaps and publication-to-landing handoff.
type foldDestinationOwnership struct {
	flight *store_sqlite.PayloadBuildFlight
}

type foldDestinationOwnershipKey struct{}

var errFoldDestinationNotOwned = errors.New("indexer: folded destination has another owner or is already ready")

func (b storeChainFoldBackend) BeginChainFold(ctx context.Context, chain []int64, to int64, owner string) (chainFoldSteps, error) {
	target := time.Duration(0)
	if fold, _ := ctx.Value(importFoldPublicationKey{}).(*importFoldPublication); fold != nil {
		target = 10 * time.Millisecond
	}
	var flight *store_sqlite.PayloadBuildFlight
	if destination, _ := ctx.Value(foldDestinationOwnershipKey{}).(*foldDestinationOwnership); destination != nil {
		flight = destination.flight
	}
	fold, err := b.store.BeginChainFold(ctx, store_sqlite.ChainFoldRequest{
		Chain: chain, To: to, Owner: owner, StepTarget: target, BuildFlight: flight,
		Repairable: graphview.RepairableByLayersAbove,
	})
	if err != nil {
		return nil, err
	}
	return fold, nil
}

func (b storeChainFoldBackend) RebaseViewGeneration(ctx context.Context, generationID, fromBase, toBase int64) error {
	err := b.rebaseViewGeneration(ctx, generationID, fromBase, toBase)
	if err == nil {
		// The layer no longer names fromBase: its "based" reference went.
		noteRetirementReferencesReleased(fromBase)
	}
	return err
}

func (b storeChainFoldBackend) rebaseViewGeneration(ctx context.Context, generationID, fromBase, toBase int64) error {
	return b.store.Catalog().RebaseViewGeneration(ctx, store_sqlite.RebaseViewGenerationRequest{
		GenerationID: generationID, FromBase: fromBase, ToBase: toBase,
	})
}

func (storeChainFoldBackend) StepRetryable(err error) bool {
	return errors.Is(err, store_sqlite.ErrChainFoldYielded) || errors.Is(err, store_sqlite.ErrChainFoldWALMark)
}

// foldBackend is the coordinator's backend: the store's, unless a test
// installed another.
func (c *CheckoutCoordinator) foldBackend() chainFoldBackend {
	if c.compaction.backend != nil {
		return c.compaction.backend
	}
	return storeChainFoldBackend{store: c.store}
}

// foldingChain is the chain (oldest first) a stepped fold of this checkout is
// folding now, nil when none runs.
func (c *CheckoutCoordinator) foldingChain() []int64 {
	if c == nil {
		return nil
	}
	c.compaction.mu.Lock()
	defer c.compaction.mu.Unlock()
	return slices.Clone(c.compaction.foldingChain)
}

// copyChainInSteps is the stepped copier: the store's ChainFold, stepped to
// its end. While it runs the chain is published as the folding chain.
func (c *CheckoutCoordinator) copyChainInSteps(ctx context.Context, oldestFirst []int64, to int64) (store_sqlite.GenerationCopyCounts, func(context.Context, bool), error) {
	if destination, _ := ctx.Value(foldDestinationOwnershipKey{}).(*foldDestinationOwnership); destination != nil {
		flight, leader, ready, err := c.store.JoinPayloadBuildFlight(ctx, to, false)
		if err != nil {
			return store_sqlite.GenerationCopyCounts{}, nil, err
		}
		if !leader || ready {
			return store_sqlite.GenerationCopyCounts{}, nil, fmt.Errorf("%w: generation %d", errFoldDestinationNotOwned, to)
		}
		destination.flight = flight
	}
	backend := c.foldBackend()
	watch := c.newFoldStepWatch(to)
	fold, beginRetries, err := beginChainFoldWatched(ctx, backend, oldestFirst, to, c.checkoutID, watch)
	if err != nil {
		return store_sqlite.GenerationCopyCounts{}, nil, err
	}
	c.compaction.mu.Lock()
	c.compaction.foldingChain = slices.Clone(oldestFirst)
	hook := c.compaction.stepHook
	c.compaction.mu.Unlock()
	finish := func(ctx context.Context, ok bool) {
		// Either way the fold is released: the caller marks an abandoned
		// target failed and owes it to the sweep.
		_ = fold.Release(ctx)
		c.compaction.mu.Lock()
		c.compaction.foldingChain = nil
		c.compaction.mu.Unlock()
	}
	if hook != nil {
		hook(ctx, 0)
	}
	started := time.Now()
	steps, retries, err := runChainFoldStepsWatched(ctx, fold, backend.StepRetryable, func(step int) {
		if hook != nil {
			hook(ctx, step)
		}
	}, watch)
	retries += beginRetries
	var counts store_sqlite.GenerationCopyCounts
	if stepped, ok := fold.(interface {
		Counts() (store_sqlite.GenerationCopyCounts, int, int)
	}); ok {
		counts, _, _ = stepped.Counts()
	}
	var interrupted, backoffs int
	if observed, ok := fold.(interface{ InterruptionCounts() (int, int) }); ok {
		interrupted, backoffs = observed.InterruptionCounts()
	}
	c.logger.Info("checkout coordinator: chain fold stepped",
		zap.String("checkout", c.checkoutID), zap.Int64s("chain", oldestFirst), zap.Int64("folded_generation", to),
		zap.Int("steps", steps), zap.Int("retries", retries), zap.Duration("elapsed", time.Since(started)),
		zap.Int("interrupted_transactions", interrupted), zap.Int("page_budget_reductions", backoffs),
		zap.Int64("rows", counts.Rows), zap.Int64("nodes", counts.Nodes), zap.Int64("edges", counts.Edges), zap.Error(err))
	if err == nil {
		err = c.afterFoldCopy(ctx, to)
	}
	if err != nil {
		finish(context.WithoutCancel(ctx), false)
		return counts, nil, err
	}
	return counts, finish, nil
}

// landSteppedFold lands a published stepped fold of folded (oldest first)
// under the cycle lock, waiting for a running cycle to finish. It reports
// whether the fold entered the route (flip or re-base).
func (c *CheckoutCoordinator) landSteppedFold(ctx context.Context, commitGeneration int64, folded []int64, built dirtyLayerBuild, pub *foldPublication) (foldLanding, bool) {
	c.retainDirty(ctx, built.Key, built.GenerationID)
	ticker := time.NewTicker(dirtyChainCompactionYieldPoll)
	defer ticker.Stop()
	for !c.cycleMu.TryLock() {
		select {
		case <-ctx.Done():
			c.setPreferredDirtyParent(built.GenerationID, "folded; the landing was canceled")
			return foldLanding{kind: foldLandMoved}, false
		case <-ticker.C:
		}
	}
	defer c.cycleMu.Unlock()
	if c.foldLandingClaimed(pub) {
		// An edit at the cap waited for this fold and landed it.
		c.logger.Info("checkout coordinator: chain fold landed",
			zap.String("checkout", c.checkoutID), zap.String("landing", foldLandByEdit),
			zap.Int64("folded_generation", built.GenerationID), zap.Int("folded_layers", len(folded)))
		return foldLanding{kind: foldLandByEdit}, true
	}
	route, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil || !found || route.State != store_sqlite.RouteActive ||
		route.CommitGenerationID != commitGeneration || route.DirtyGenerationID <= 0 {
		c.setPreferredDirtyParent(built.GenerationID, "folded while the route moved on")
		return foldLanding{kind: foldLandMoved}, false
	}
	routed := c.dirtyChainMembers(ctx, route.DirtyGenerationID)
	slices.Reverse(routed)
	flip := func(ctx context.Context, to int64) error {
		if err := c.flip(ctx, &route, store_sqlite.RouteSlotDirty, to); err != nil {
			return err
		}
		markPublicationPhase(ctx, PublicationRouteFlipped)
		return nil
	}
	release := func(ctx context.Context, members []int64) {
		for _, id := range members {
			c.releaseDirty(ctx, id)
		}
	}
	// The registry the chain's edits kept is the fold's: filed under the
	// stack the landing makes before the landing, so the first edit over the
	// fold does not reload it.
	var above []int64
	if len(routed) >= len(folded) && slices.Equal(routed[:len(folded)], folded) {
		above = routed[len(folded):]
	}
	c.handOverFoldRegistry(ctx, commitGeneration, nil, folded, built.GenerationID, above)
	landing, err := c.landChainFold(ctx, c.foldBackend(), routed, folded, built.GenerationID, flip, release)
	if err != nil {
		// A re-base guard miss (the layer above moved between the read and
		// the write) or a lost flip: the fold is still a valid parent.
		c.logger.Info("checkout coordinator: chain fold landing refused",
			zap.String("checkout", c.checkoutID), zap.String("landing", landing.kind), zap.Error(err))
		c.setPreferredDirtyParent(built.GenerationID, "fold landing refused")
		return landing, false
	}
	return landing, landing.kind == foldLandFlip || landing.kind == foldLandRebase
}

// parentChainBound is the depth bound parent selection walks the route's chain
// under: with the stepped fold, the physical cap (an edit chains until it and
// the background fold keeps the chain short); otherwise the effective bound.
func (c *CheckoutCoordinator) parentChainBound(_ context.Context, _ store_sqlite.CheckoutRoute) int {
	if steppedChainFoldEnabled {
		return maxChainWalkDepth
	}
	return maxDirtyChainDepth
}

// foldAtCap is the fold an edit makes when it finds the routed chain at the
// physical cap: the layers above a running fold, or the whole chain when none
// runs, inline, bounded and unverified (foldInlineAtCap). 0 when refused.
func (c *CheckoutCoordinator) foldAtCap(ctx context.Context, route store_sqlite.CheckoutRoute, commitGeneration int64) int64 {
	if !foldChainAtBoundEnabled || route.DirtyGenerationID <= 0 {
		return 0
	}
	commit, found, err := c.catalog.GetViewGeneration(ctx, commitGeneration)
	if err != nil || !found {
		return 0
	}
	folding := c.foldingChain()
	routed := c.dirtyChainMembers(ctx, route.DirtyGenerationID)
	slices.Reverse(routed)
	switch chainBoundAction(routed, folding) {
	case chainActionFoldUpper:
		if len(routed)-len(folding) <= 1 {
			// Nothing above the fold worth folding: wait for the fold.
			return c.awaitRunningFold(ctx, commitGeneration, routed, folding)
		}
		root, found, err := c.catalog.GetViewGeneration(ctx, folding[len(folding)-1])
		if err != nil || !found {
			return 0
		}
		return c.foldInlineAtCap(ctx, commit, root, route.DirtyGenerationID, chainActionFoldUpper)
	case chainActionFoldAll:
		return c.foldInlineAtCap(ctx, commit, commit, route.DirtyGenerationID, chainActionFoldAll)
	}
	return 0
}

// compactDirtyChainStepped is the rest of a compaction attempt with the fold
// in steps: it stops yielding to foreground work, gives the build lane back,
// folds the routed chain in steps and lands the fold. The edit cycle no
// longer cancels it; only ctx (the coordinator's shutdown or a transition of
// the checkout) does.
func (c *CheckoutCoordinator) compactDirtyChainStepped(
	ctx context.Context, trigger CheckoutCycle, commit store_sqlite.ViewGeneration, route store_sqlite.CheckoutRoute,
	report *DirtyChainCompaction, stopYielding, releaseLane func(),
) string {
	destination := &foldDestinationOwnership{}
	ctx = context.WithValue(ctx, foldDestinationOwnershipKey{}, destination)
	defer func() {
		// A published result is now routed, preferred, or retained; an
		// abandoned result has already been failed and offered to retirement.
		// Only this final handoff releases the destination's physical owner.
		err := report.Err
		if report.Canceled && err == nil {
			err = ctx.Err()
		}
		destination.flight.Complete(err)
	}()
	k := &c.compaction
	k.mu.Lock()
	k.foldOwner = k.running
	k.stepping.Store(true)
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		k.foldOwner = nil
		k.stepping.Store(false)
		k.mu.Unlock()
	}()
	stopYielding()
	releaseLane()
	if ctx.Err() != nil {
		report.Outcome, report.Canceled = dirtyChainCompactionCanceled, true
		return ""
	}
	var folded []int64
	copier := func(ctx context.Context, oldestFirst []int64, to int64) (store_sqlite.GenerationCopyCounts, func(context.Context, bool), error) {
		folded = slices.Clone(oldestFirst)
		return c.copyChainInSteps(ctx, oldestFirst, to)
	}
	pub := c.offerFoldPublication()
	defer c.retireFoldPublication(pub)
	started := time.Now()
	built, err := c.flattenDirtyChainOver(ctx, commit, commit, route.DirtyGenerationID, copier)
	report.BuildDuration = time.Since(started)
	if err != nil || route.State == store_sqlite.RoutePending {
		// Pending-source folds are offered only through the guarded parent
		// handoff below, never through an edit's route-landing publication.
		c.settleFoldPublication(pub, dirtyLayerBuild{}, nil)
	} else {
		c.settleFoldPublication(pub, built, folded)
	}
	switch {
	case err == nil:
		report.GenerationID = built.GenerationID
		if route.State == store_sqlite.RoutePending {
			if c.leases != nil {
				pin := c.leases.Acquire(built.GenerationID)
				defer pin.Release()
			}
			// The source lease may still own cycleMu. Offer only the exact,
			// verified copy as its next parent, without restoring its route.
			if c.offerWithdrawnCompactionParent(ctx, route, built) {
				report.Outcome = dirtyChainCompactionPreferred
			} else {
				c.deferRetire(built.GenerationID, "withdrawn compaction parent superseded")
				if ctx.Err() != nil {
					report.Outcome, report.Canceled = dirtyChainCompactionCanceled, true
				} else {
					report.Outcome = dirtyChainCompactionNotNeeded
				}
			}
			return ""
		}
		landing, entered := c.landSteppedFold(context.WithoutCancel(ctx), trigger.CommitGenerationID, folded, built, pub)
		report.Landing = landing.kind
		if entered {
			report.Outcome = dirtyChainCompactionFlipped
		} else {
			report.Outcome = dirtyChainCompactionPreferred
		}
	case ctx.Err() != nil:
		report.Outcome, report.Canceled = dirtyChainCompactionCanceled, true
	case errors.Is(err, errFlattenRefused), errors.Is(err, store_sqlite.ErrChainFoldBusy), errors.Is(err, store_sqlite.ErrChainFoldStale),
		errors.Is(err, errChainFoldStarved), errors.Is(err, errFoldDestinationNotOwned):
		c.logger.Debug("checkout coordinator: stepped chain fold refused; the chain stays routed",
			zap.String("checkout", c.checkoutID), zap.Error(err))
		report.Outcome, report.Err = dirtyChainCompactionFoldRefused, err
	default:
		report.Outcome, report.Err = dirtyChainCompactionFailed, err
	}
	return ""
}
