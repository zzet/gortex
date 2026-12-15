package indexer

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Generations a working-tree build never published.
//
// An interactive working-tree build can stop before publication when a newer
// save arrives, the tree moves under the build, or the build is preempted. Each one still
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
	unpublishedDeletedInline = viewmetrics.ScratchDeletedInline
	unpublishedDeferred      = viewmetrics.ScratchDeferred
)

// unpublishedDisposeTimeout bounds the inline delete on a failure path. The
// build's own context is usually what failed, so the dispose runs detached
// from it; past the bound the generation is owed to the sweep instead.
const unpublishedDisposeTimeout = 2 * time.Second

// noteUnpublishedOutcome counts one settled unpublished generation.
func noteUnpublishedOutcome(outcome string) {
	viewmetrics.Count(viewmetrics.GenerationScratchTotal, outcome)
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
	if err != nil {
		// Discovery can recover durable failed rows. A lookup error does not
		// establish that this generation belongs to this failed attempt.
		notifyDeferredRetirementWork()
		return ""
	}
	if !found {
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

// The retained reservation.
//
// A background build the WAL headroom refused can leave its generation
// building, unwritten or part-written, for the same input's retry to adopt
// and re-derive. That reservation is the one unpublished generation a
// coordinator retains. It is held here so the orphan discovery, which
// collects any building generation older than its grace with no flight, does
// not sweep it from under the retry, and so it is never retained past its
// use:
//
//   - a later build on the same layer that adopts it clears the slot;
//   - a later build on the same layer with another identity, a second
//     reservation, or the coordinator going away (DrainRetirements) releases
//     it: failed once no flight holds it, then settled by disposeUnpublished;
//   - after a restart no coordinator holds it, and discovery collects it.

// keptReservation is the retained reservation; the zero value is none.
type keptReservation struct {
	id    int64
	layer string
}

// keptReleaseReason is the error a released reservation's row records.
const keptReleaseReason = "build reservation not re-adopted"

// noteReservation is told every build attempt's outcome on a layer. It keeps
// a reservation the WAL headroom refused, clears the slot when an attempt
// adopted the kept generation, and releases the kept generation when an
// attempt on its layer built another one.
func (c *CheckoutCoordinator) noteReservation(ctx context.Context, layer string, generationID int64, report BuildReport, err error) {
	if c == nil || c.catalog == nil || report.Coalesced {
		return
	}
	if generationID <= 0 {
		generationID = report.GenerationID
	}
	if generationID > 0 && errors.Is(err, store_sqlite.ErrWarmupWALPressure) && c.ownsBuildingReservation(ctx, layer, generationID) {
		c.keepReservation(ctx, layer, generationID)
		return
	}
	if generationID <= 0 {
		return
	}
	c.mu.Lock()
	kept := c.kept
	switch {
	case kept.id == 0 || kept.layer != layer:
		c.mu.Unlock()
		return
	case kept.id == generationID:
		// Adopted: the attempt owns it now, published or failed.
		c.kept = keptReservation{}
		c.mu.Unlock()
		return
	}
	c.kept = keptReservation{}
	c.mu.Unlock()
	c.releaseKept(ctx, kept.id)
}

// keepReservation makes generationID the retained reservation, releasing the
// one it replaces.
func (c *CheckoutCoordinator) keepReservation(ctx context.Context, layer string, generationID int64) {
	c.mu.Lock()
	if c.sourceMutationsClosing {
		c.mu.Unlock()
		c.releaseKept(ctx, generationID)
		return
	}
	previous := c.kept
	c.kept = keptReservation{id: generationID, layer: layer}
	c.mu.Unlock()
	if previous.id > 0 && previous.id != generationID {
		c.releaseKept(ctx, previous.id)
	}
}

// ownsBuildingReservation verifies the returned generation belongs to this layer.
func (c *CheckoutCoordinator) ownsBuildingReservation(ctx context.Context, layer string, generationID int64) bool {
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unpublishedDisposeTimeout)
	defer cancel()
	row, found, err := c.catalog.GetViewGeneration(lookupCtx, generationID)
	return err == nil && found && row.State == store_sqlite.ViewGenerationBuilding &&
		row.OwnerKind == checkoutLayerOwnerKind && row.CheckoutID == c.checkoutID && row.LayerID == layer
}

// failKept moves a released reservation from building to failed, unless a
// build flight holds it — then whoever adopted it owns it — and reports
// whether the generation is still this coordinator's to settle.
func (c *CheckoutCoordinator) failKept(ctx context.Context, generationID int64) bool {
	if c.store == nil {
		return false
	}
	failed, err := c.store.FailIdlePayloadBuild(ctx, generationID, keptReleaseReason)
	if err != nil && !errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
		c.logger.Debug("checkout coordinator: could not fail a released build reservation",
			zap.String("checkout", c.checkoutID), zap.Int64("generation", generationID), zap.Error(err))
	}
	// If the write failed, durable orphan discovery can recover the building
	// row once its grace elapses. An adopted or advanced row is not ours to owe.
	return failed
}

// releaseKept fails a released reservation and settles it like any other
// unpublished generation: deleted when it holds nothing, owed otherwise.
func (c *CheckoutCoordinator) releaseKept(ctx context.Context, generationID int64) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unpublishedDisposeTimeout)
	defer cancel()
	if !c.failKept(releaseCtx, generationID) {
		return
	}
	c.disposeUnpublished(releaseCtx, generationID, false, "failed working-tree build")
}

// releaseKeptForOwing empties the slot for a coordinator going away and
// returns the reservation, failed, for the caller to owe (0 for none or for
// one a live flight adopted).
func (c *CheckoutCoordinator) releaseKeptForOwing(ctx context.Context) int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	kept := c.kept
	c.kept = keptReservation{}
	c.mu.Unlock()
	if kept.id <= 0 || c.catalog == nil {
		return kept.id
	}
	ctx, cancel := context.WithTimeout(ctx, unpublishedDisposeTimeout)
	defer cancel()
	if !c.failKept(ctx, kept.id) {
		return 0
	}
	return kept.id
}

// keptReservationID is the retained reservation's generation, 0 for none.
func (c *CheckoutCoordinator) keptReservationID() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kept.id
}

// keptReservationSet is every registered coordinator's retained build
// reservation. Discovery skips these and only these among failed and building
// rows: the other generations a coordinator caches are servable, and a cached
// row that stopped being servable must still be discovered so the in-use
// check prunes and collects it.
func (l *CheckoutLifecycle) keptReservationSet() map[int64]struct{} {
	if l == nil {
		return nil
	}
	var out map[int64]struct{}
	for _, c := range l.registeredCoordinators() {
		if id := c.keptReservationID(); id > 0 {
			if out == nil {
				out = make(map[int64]struct{})
			}
			out[id] = struct{}{}
		}
	}
	return out
}
