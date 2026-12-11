package indexer

import (
	"context"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Generations a working-tree build never published.
//
// Most interactive working-tree builds do not publish: a newer save arrives,
// the tree moves under the build, or the build is preempted. Each one still
// reserved a generation row before it gave up, and that row used to become
// retirement debt whether or not it held anything. disposeUnpublished settles
// such a generation for the coordinator that owns it:
//
//   - a coalesced follower owns nothing — the physical leader settles the row;
//   - a failed generation with no payload, no reference and no user is deleted
//     inline, one short catalog transaction (store_sqlite.DeleteUnpublishedIfEmpty);
//   - every other failed or superseded generation is owed to the background
//     sweep as before (deferRetire), which deletes payload in yielding steps.
//
// A building or ready generation is left alone: a building one is another
// writer's, and a ready one was published.

// Outcomes of a generation a build never published.
const (
	unpublishedDeletedInline = "deleted_inline"
	unpublishedDeferred      = "deferred"
)

// unpublishedDisposeTimeout bounds the inline delete on a failure path. The
// build's own context is usually what failed, so the dispose runs detached
// from it; past the bound the generation is owed to the sweep instead.
const unpublishedDisposeTimeout = 2 * time.Second

// unpublishedOutcomes counts disposeUnpublished's outcomes since start.
var unpublishedOutcomes struct {
	deletedInline atomic.Int64
	deferred      atomic.Int64
}

// noteUnpublishedOutcome counts one settled unpublished generation.
func noteUnpublishedOutcome(outcome string) {
	switch outcome {
	case unpublishedDeletedInline:
		unpublishedOutcomes.deletedInline.Add(1)
	case unpublishedDeferred:
		unpublishedOutcomes.deferred.Add(1)
	}
}

// disposeUnpublished settles a generation a build of this coordinator failed
// to publish, and reports what it did ("" when the generation was not its to
// settle). coalesced is the build report's verdict: a follower never touches
// the leader's row. why is the retirement reason when the generation is owed.
func (c *CheckoutCoordinator) disposeUnpublished(ctx context.Context, generationID int64, coalesced bool, why string) string {
	if c == nil || generationID <= 0 || coalesced || c.catalog == nil {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	disposeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unpublishedDisposeTimeout)
	defer cancel()
	row, found, err := c.catalog.GetViewGeneration(disposeCtx, generationID)
	if err != nil || !found {
		return ""
	}
	switch row.State {
	case store_sqlite.ViewGenerationFailed:
		if c.deleteUnpublishedIfEmpty(disposeCtx, generationID) {
			noteUnpublishedOutcome(unpublishedDeletedInline)
			// The row's error column went with it: say why here, once.
			c.logger.Info("checkout coordinator: deleted an empty unpublished generation",
				zap.String("checkout", c.checkoutID),
				zap.Int64("generation", generationID),
				zap.String("why", why),
				zap.String("cause", row.Error))
			return unpublishedDeletedInline
		}
	case store_sqlite.ViewGenerationSuperseded:
		// Refused at the pre-publish fence. Superseded is servable, and leases
		// on it live in memory, so it keeps the sweep's full handshake.
	default:
		return ""
	}
	c.deferRetire(generationID, why)
	noteUnpublishedOutcome(unpublishedDeferred)
	return unpublishedDeferred
}

// deleteUnpublishedIfEmpty seals a failed generation and deletes it when it
// holds no payload and nothing references or leases it.
func (c *CheckoutCoordinator) deleteUnpublishedIfEmpty(ctx context.Context, generationID int64) bool {
	if c.store == nil {
		return false
	}
	if err := c.store.SealUnpublished(ctx, generationID); err != nil {
		c.logger.Debug("checkout coordinator: could not seal an unpublished generation",
			zap.String("checkout", c.checkoutID), zap.Int64("generation", generationID), zap.Error(err))
		return false
	}
	deleted, err := c.store.DeleteUnpublishedIfEmpty(ctx, generationID, c.inUse())
	if err != nil {
		c.logger.Debug("checkout coordinator: inline delete of an unpublished generation refused",
			zap.String("checkout", c.checkoutID), zap.Int64("generation", generationID), zap.Error(err))
		return false
	}
	return deleted
}
