package indexer

import (
	"context"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A large working-tree delta is imported in chained generations. Each link
// hands the build lane back, and progress survives a yield, abort or restart.
// The chain is folded by copy at the compaction depth. Only the last
// generation describes the entire working tree.
// A HEAD move's committed half is still one build of diff(base, new tree).

// Background imports (branch switches, restores, startup) yield between files.
var importBatchFiles = 1

// importInteractivePaths bounds one interactive delta. A group of small
// committed batches may share a publication, but not an unbounded lane hold.
var importInteractivePaths = 32

func (c *CheckoutCoordinator) workingTreeImportSize(ctx context.Context, changes []LayerPathChange) int {
	// Use the ticket cohort that took the lane, not a rider that arrived
	// during a background build. The rider can accelerate the next cycle.
	target, ok := ctx.Value(publicationTargetKey{}).(publicationTarget)
	if !ok {
		return importBatchFiles
	}
	// Avoid routing a chain of partial generations for one burst of edits.
	// A link of a burst takes up to four ordinary chunks, so a larger burst
	// yields the lane between those; a delta containing unrelated work still
	// yields at the ordinary limit. The incremental parser keeps its own
	// chunk caps.
	limit := importInteractivePaths
	if target.checkoutID != c.checkoutID || len(changes) <= limit {
		return limit
	}
	// This selects a scheduling budget only. Neither ticket membership nor
	// a path match is evidence for publication or ticket completion.
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	eligible := func(seq uint64, request *checkoutRefreshRequest) bool {
		return seq <= target.through && request.physicalBatch != nil && len(request.batchFiles) <= limit
	}
	// Most large imports are unrelated work: tickets that name fewer paths
	// than the import has cannot cover it, and this runs on every link.
	named := 0
	for seq, request := range c.refreshWaiters {
		if eligible(seq, request) {
			named += len(request.batchFiles)
		}
	}
	if named < len(changes) {
		return limit
	}
	remaining := make(map[string]struct{}, len(changes))
	for _, change := range changes {
		remaining[filepath.Join(c.root, change.Path)] = struct{}{}
	}
	for seq, request := range c.refreshWaiters {
		if !eligible(seq, request) {
			continue
		}
		for _, file := range request.batchFiles {
			delete(remaining, file.Path)
		}
		if len(remaining) == 0 {
			return min(len(changes), 4*limit)
		}
	}
	return limit
}

// foldImportChain folds the chain an import cycle just extended when it has
// reached the compaction depth, and routes the fold in the cycle's own route
// write. A fold that is refused leaves the chain routed; the next link then
// takes the chain's own depth rules.
func (c *CheckoutCoordinator) foldImportChain(
	ctx context.Context, commitGeneration int64, route *store_sqlite.CheckoutRoute, out *CheckoutCycle,
) {
	if out.DirtyChainDepth < dirtyChainCompactionDepth || out.DirtyGenerationID <= 0 {
		return
	}
	lane, _ := ctx.Value(importBuildLaneKey{}).(*importBuildLane)
	var releasePreparation, closeBase func()
	var releasePublished func()
	defer func() {
		if releasePublished != nil {
			releasePublished()
		}
	}()
	if lane != nil && lane.gate != nil && c.builder != nil && commitGeneration > 0 {
		// Catalog traversal and ancestry materialization can outlast a
		// foreground request too. Release the physical lane before this
		// read-only planning; the routed chain remains retained, and the
		// materializer pins its ancestry before assembling the reader.
		var err error
		releasePreparation, err = lane.begin(ctx)
		if err != nil {
			return
		}
		defer func() {
			// Every live decline restores the caller's ownership. Keep the
			// preparation slot and any ancestry lease through that reentry.
			// A routed fold leaves the caller nothing to write, so it must
			// not queue for the lane while it holds them.
			if ctx.Err() == nil && !out.ImportFolded {
				_, _ = lane.reenter(ctx, false)
			}
			releasePreparation()
			if closeBase != nil {
				closeBase()
			}
		}()
	}
	if c.importFoldPlanningBarrier != nil {
		c.importFoldPlanningBarrier(ctx)
	}
	commit, found, err := c.catalog.GetViewGeneration(ctx, commitGeneration)
	if err != nil || !found {
		return
	}
	copier := c.copyChainAtOnce
	if releasePreparation != nil {
		// The copied inputs are sealed generations, held throughout verification
		// and publication. The stepped copier also protects its copy reservation.
		var base LayerBase
		base, closeBase, err = c.generationLayerReader(ctx, out.DirtyGenerationID)
		if err != nil {
			return
		}
		epochs, eligible, err := c.builder.importPreparationEpochs(ctx, BuildRequest{
			Base: base, importBatch: true,
			Changes:            []LayerPathChange{{Path: "fold", Kind: LayerPathAdded}},
			importReadSetReady: func(context.Context) bool { return true },
		})
		if err != nil {
			return
		}
		if eligible {
			ctx = context.WithValue(ctx, importFoldPublicationKey{}, &importFoldPublication{
				beforePublish: func(ctx context.Context) error {
					if _, err := lane.reenter(ctx, false); err != nil {
						return err
					}
					return c.builder.checkImportPreparationEpochs(epochs)
				},
				// The sealed payload is immutable; its catalog readback and
				// copy-owner cleanup do not need the physical build lane. The
				// ancestry/preparation pins remain held until the guarded flip.
				afterPublish: func(generationID int64) {
					if c.leases != nil {
						releasePublished = c.leases.Acquire(generationID).Release
					}
					lane.leave()
				},
			})
			copier = c.copyChainInSteps
		} else {
			// An unqualified ancestry uses the ordinary one-shot copy; it
			// must own the physical lane before any payload mutation.
			ctx, err = lane.reenter(ctx, false)
			if err != nil {
				return
			}
		}
	}
	built, err := c.flattenDirtyChainOver(ctx, commit, commit, out.DirtyGenerationID, copier)
	if err != nil {
		c.logger.Debug("checkout coordinator: import chain not folded",
			zap.String("checkout", c.checkoutID), zap.Error(err))
		return
	}
	previous := route.DirtyGenerationID
	if err := c.flip(ctx, route, store_sqlite.RouteSlotDirty, built.GenerationID); err != nil {
		c.abandonCopiedGeneration(context.WithoutCancel(ctx), built.GenerationID, generationFailureReason(ctx, err, "folded import working-tree generation not routed"))
		return
	}
	c.retainDirty(ctx, built.Key, built.GenerationID)
	c.releaseImportPublicationLane(ctx)
	c.releaseDirtyChain(ctx, previous, built.GenerationID)
	out.DirtyGenerationID = built.GenerationID
	out.DirtyChainDepth = 1
	out.ImportFolded = true
}

// importInProgress reports whether the working-tree parent a build stands on
// is a batch of an import that has not reached the working tree yet: its
// fingerprint names a partial state (partialWorkingTreeManifest).
func (c *CheckoutCoordinator) importInProgress(ctx context.Context, parent int64) bool {
	if parent <= 0 {
		return false
	}
	row, found, err := c.catalog.GetViewGeneration(ctx, parent)
	return err == nil && found && strings.HasPrefix(row.LowerViewFingerprint, "partial:")
}

// releaseImportPublicationLane ends only the physical publication hold. The
// route CAS and retention have succeeded; ancestry/cache bookkeeping is not
// publication. The checkout cycle lock and existing ancestry/preparation
// ownership remain. Every later fold mutation or route flip explicitly reenters.
func (c *CheckoutCoordinator) releaseImportPublicationLane(ctx context.Context) {
	if lane, _ := ctx.Value(importBuildLaneKey{}).(*importBuildLane); lane != nil {
		c.gate.letLaneGo(attemptFrom(ctx))
		lane.leave()
		if c.importPublicationTailBarrier != nil {
			c.importPublicationTailBarrier(ctx)
		}
	}
}
