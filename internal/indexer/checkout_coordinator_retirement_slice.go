package indexer

import (
	"context"
	"errors"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

const coordinatorRetireServabilityTimeout = 2 * time.Second

// retirementInUse reports whether this coordinator still requires generationID.
// Live reader leases always hold the generation; cache/route references are
// verified against the catalog so non-servable (retiring, failed, building) or
// missing rows are pruned instead of deadlocking retirement. Catalog read
// errors, timeouts, cancellations, or an unwired store/catalog fail closed.
func (c *CheckoutCoordinator) retirementInUse(generationID int64) bool {
	return c.retirementInUseContext(context.Background(), generationID)
}

// retirementInUseContext is the context-aware form of retirementInUse so
// bounded bursts and cancellation deadlines cap the catalog servability check.
// When generationID is only held in coordinator cache/route fields and the
// catalog confirms the row is missing or non-servable, it is pruned and false
// is returned. Read errors, context cancellation/timeout, or a nil catalog/store
// fail closed (returning true without pruning).
func (c *CheckoutCoordinator) retirementInUseContext(ctx context.Context, generationID int64) bool {
	if c == nil || generationID <= 0 {
		return false
	}
	if leased := c.inUse(); leased != nil && leased(generationID) {
		return true
	}
	retained, scratch := c.retirementHolds(generationID)
	if !scratch && !retained {
		return false
	}
	// Fail closed when no catalog/store handle is wired (unit test fixtures
	// using struct literals) or when a catalog read fails / times out.
	cat := c.catalogHandle()
	if cat == nil {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(ctx, coordinatorRetireServabilityTimeout)
	defer cancel()
	row, found, err := cat.GetViewGeneration(checkCtx, generationID)
	if err != nil {
		return true
	}
	if scratch {
		if found && row.State == store_sqlite.ViewGenerationBuilding {
			return true
		}
		// A retirement fence or an adopter may have won before the hold was
		// visible. Discard a hold on anything that can no longer be adopted.
		c.mu.Lock()
		if c.kept.id == generationID {
			c.kept = keptReservation{}
		}
		c.mu.Unlock()
	}
	if found && servableGeneration(row.State) && retained {
		return true
	}
	// Non-servable (retiring, failed, building) or missing rows can never be
	// routed again; prune them so coordinator caches/route hints cannot
	// deadlock retirement.
	c.pruneNonServableGeneration(generationID)
	return false
}

// holdsRetainedOrRouted reports whether generationID is held in this
// coordinator's reuse caches, routed dirty hint, or base pin. Standalone
// compaction.preferred and routedCommit are deliberately excluded here.
func (c *CheckoutCoordinator) holdsRetainedOrRouted(generationID int64) bool {
	retained, _ := c.retirementHolds(generationID)
	return retained
}

func (c *CheckoutCoordinator) retirementHolds(generationID int64) (retained, scratch bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.holdsRetainedOrRoutedLocked(generationID), c.kept.id == generationID
}

func (c *CheckoutCoordinator) holdsRetainedOrRoutedLocked(generationID int64) bool {
	if c.basePinned == generationID || c.routedDirty == generationID {
		return true
	}
	for _, retained := range c.retained {
		if retained.generationID == generationID {
			return true
		}
	}
	for _, retained := range c.retainedDirty {
		if retained.generationID == generationID {
			return true
		}
	}
	return false
}

// pruneNonServableGeneration removes generationID from all coordinator cache,
// route-hint, pin, and preferred-parent fields and notifies the retention sweep
// throttle sequence if anything was removed.
func (c *CheckoutCoordinator) pruneNonServableGeneration(generationID int64) bool {
	return c.pruneNonServableGenerationOpt(generationID, true)
}

func (c *CheckoutCoordinator) pruneNonServableGenerationOpt(generationID int64, bumpSeq bool) bool {
	if c == nil || generationID <= 0 {
		return false
	}
	// Acquire c.compaction.mu strictly before c.mu (matching lock order).
	removed := c.clearPreferredDirtyParentIf(generationID)

	c.mu.Lock()
	keptRetained := c.retained[:0]
	for _, entry := range c.retained {
		if entry.generationID == generationID {
			removed = true
			continue
		}
		keptRetained = append(keptRetained, entry)
	}
	c.retained = keptRetained

	keptDirty := c.retainedDirty[:0]
	for _, entry := range c.retainedDirty {
		if entry.generationID == generationID {
			removed = true
			continue
		}
		keptDirty = append(keptDirty, entry)
	}
	c.retainedDirty = keptDirty

	delete(c.retainedMeta, generationID)

	hintCleared := false
	if c.routedDirty == generationID {
		c.routedDirty = 0
		hintCleared = true
		removed = true
	}
	if c.routedCommit == generationID {
		c.routedCommit = 0
		hintCleared = true
		removed = true
	}
	if hintCleared {
		c.routedHintSeq++
	}
	if c.basePinned == generationID {
		c.basePinned = 0
		removed = true
	}
	c.mu.Unlock()

	if bumpSeq && removed {
		retainedLayerMutationSeq.Add(1)
	}
	return removed
}

func (c *CheckoutCoordinator) pendingRetirementGenerations() []int64 {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	pending := make([]int64, 0, len(c.backlog))
	for generationID := range c.backlog {
		pending = append(pending, generationID)
	}
	c.mu.Unlock()
	return pending
}

// retirePayloadGenerationSlice advances one coordinator-owned retirement while
// retaining the coordinator's full in-use predicate. A budget yield leaves the
// backlog entry in place so a later worker pass resumes the same generation.
func (c *CheckoutCoordinator) retirePayloadGenerationSlice(
	ctx context.Context,
	generationID int64,
	maxElapsed time.Duration,
) (retired bool, pending bool, err error) {
	if c == nil || c.store == nil || generationID <= 0 {
		return false, false, nil
	}
	c.mu.Lock()
	_, pending = c.backlog[generationID]
	c.mu.Unlock()
	if !pending {
		return false, false, nil
	}

	err = c.store.RetirePayloadGenerationSlice(ctx, generationID, func(id int64) bool {
		return c.retirementInUseContext(ctx, id)
	}, maxElapsed)
	switch {
	case err == nil, errors.Is(err, store_sqlite.ErrCatalogNotFound):
		c.mu.Lock()
		delete(c.backlog, generationID)
		c.mu.Unlock()
		viewmetrics.Count(viewmetrics.GenerationSweepCollectedTotal, viewmetrics.SweepCheckout)
		return true, false, nil
	case errors.Is(err, store_sqlite.ErrPayloadSweepBudgetExhausted),
		errors.Is(err, store_sqlite.ErrPayloadGenerationInUse):
		return false, true, nil
	default:
		return false, true, err
	}
}
