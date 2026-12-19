package indexer

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/search"
)

// ApplyConfirmedUntrack gives a confirmed public request ownership up to the
// SQL commit for an uncataloged repository on the native base SQLite store.
// Catalog-backed plans and stores without atomic teardown keep their own
// authorization and cleanup contracts.
func (l *CheckoutLifecycle) ApplyConfirmedUntrack(ctx context.Context, preview UntrackPreview) (UntrackResult, error) {
	if preview.Plan != UntrackPlanEvict || preview.CheckoutID != "" {
		return l.ApplyUntrack(ctx, preview)
	}
	store, ok := l.mi.graph.(repositoryPayloadSQLite)
	if (!ok || store.ViewGeneration() != 0) && preview.withdrawn == nil {
		return l.ApplyUntrack(ctx, preview)
	}
	out := UntrackResult{Prefix: preview.Prefix, Plan: preview.Plan, Dependents: preview.Closure}
	if preview.uncatalogedOwner.meta == nil && preview.withdrawn == nil {
		return out, errPrefixOwnerChanged
	}

	l.transitionMu.Lock()
	if l.transitionClosed {
		l.transitionMu.Unlock()
		return out, context.Canceled
	}
	l.transitionWG.Add(1)
	l.transitionMu.Unlock()
	defer l.transitionWG.Done()
	defer l.invalidateCheckoutObservationVerdicts()

	precommit, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(l.transitionCtx, cancel)
	defer stop()
	if l.transitionCtx.Err() != nil {
		cancel()
	}
	if err := precommit.Err(); err != nil {
		return out, err
	}
	if pending := preview.withdrawn; pending != nil {
		return l.retryWithdrawnUntrack(precommit, preview, pending)
	}
	a, err := l.mi.beginRepositoryUntrackAdmission(preview.uncatalogedOwner)
	if err != nil {
		return out, err
	}
	defer a.release()
	if err := a.wait(precommit); err != nil {
		return out, err
	}
	checkout, err := l.checkoutForPrefix(precommit, preview.Prefix)
	if err != nil {
		return out, err
	}
	if checkout != nil {
		return out, fmt.Errorf("%w: repository now has a checkout identity; preview the untrack again", ErrUntrackBlocked)
	}

	// Deferred semantic enrichment runs outside the drained lane.
	a.indexer.withdrawDeferredEnrichment()
	work, cancelWork := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelWork()
	stopWork := context.AfterFunc(l.transitionCtx, cancelWork)
	defer stopWork()
	if l.transitionCtx.Err() != nil {
		cancelWork()
	}
	progress, err := l.withdrawAndDrainConfirmedUntrack(precommit, work, store, a)
	if err != nil {
		a.indexer.reopenDeferredEnrichment()
		return out, err
	}
	commitCtx := precommit
	if progress != nil {
		commitCtx = work
		progress.setPhase("finalizing")
	}

	payload, committed, err := l.mi.commitConfirmedUntrackPayload(commitCtx, store, a)
	if !committed && progress == nil {
		a.indexer.reopenDeferredEnrichment()
		return out, err
	}
	if !committed {
		// Transfer the exact incumbent without releasing its admission. A
		// fallback purge failure retains the continuation and the closed lane.
		if closeErr := a.closeIrreversibleAdmission(); closeErr != nil {
			progress.setPhase("pending")
			l.logger.Error("untrack: withdrawn repository lost its reservation",
				zap.String("prefix", preview.Prefix), zap.Error(closeErr))
			out.Pending = true
			return out, nil
		}
		payload.admission = a
		payload.pendingPurge = store
	}
	payload.withdrawal = progress
	if committed && progress != nil {
		progress.payloadPurged()
	}

	// A committed transaction can still have a connection release error.
	// Carry the exact reservation through mandatory in-memory finalization.
	finishCtx := ctx
	if !committed {
		finishCtx = work
	}
	nodes, edges, finishErr := l.finishCommittedRepositoryUntrack(finishCtx, payload)
	out.NodesRemoved, out.EdgesRemoved = nodes, edges
	if progress != nil && finishErr != nil {
		progress.setPhase("pending")
		out.Pending = true
		l.logger.Warn("untrack: withdrawn repository removal is pending",
			zap.String("prefix", preview.Prefix), zap.NamedError("commit", err), zap.Error(finishErr))
		return out, nil
	}
	if progress != nil {
		return out, nil
	}
	return out, errors.Join(err, finishErr)
}

// repositoryBaseDrainer shrinks a departing repository's base rows in
// bounded, separately committed chunks (store_sqlite/repository_base_drain.go).
type repositoryBaseDrainer interface {
	BaseRepoRowsDrainableContext(context.Context, string) (bool, error)
	DrainUnreferencedBaseRepoRowsGatedContext(context.Context, string, store_sqlite.BaseDrainChunkGate, store_sqlite.BaseDrainProgress) error
}

// withdrawAndDrainConfirmedUntrack keeps a large repository's gated commit
// small. Removing a repository in one transaction holds the whole-graph
// topology writer for as long as the purge takes, and every other
// repository's patch waits behind it.
//
// A small repository stays reversible until the atomic payload transaction.
// A large repository is removed durably from configuration before the first
// chunk. A crash then leaves an orphan prefix for warmup. Each chunk excludes
// topology operations for the affected and coupled repositories while it
// commits. Existing readers can encounter intermediate states between
// chunks, including reads without a repository scope.
func (l *CheckoutLifecycle) withdrawAndDrainConfirmedUntrack(
	precommit, work context.Context, store repositoryPayloadSQLite, a *repositoryUntrackAdmission,
) (*repoUntrackProgress, error) {
	drainer, ok := store.(repositoryBaseDrainer)
	if !ok {
		return nil, nil
	}
	prefix := a.expected.prefix
	drainable, err := drainer.BaseRepoRowsDrainableContext(precommit, prefix)
	if err != nil || !drainable {
		return nil, err
	}
	if err := precommit.Err(); err != nil {
		return nil, err
	}
	if err := l.repositoryConfigFinalizer(a.expected.root, reconcile.CauseUntrack)(a.expected.meta); err != nil {
		return nil, err
	}

	progress := l.mi.beginRepoUntrackProgress(a.expected.meta)
	gate := func(ctx context.Context) (func(bool), error) { return l.mi.admitRepositoryDrainChunk(ctx, prefix) }
	if err := drainer.DrainUnreferencedBaseRepoRowsGatedContext(work, prefix, gate, progress.chunk); err != nil {
		l.logger.Warn("untrack: pre-commit drain stopped; the final cut will remove the rest",
			zap.String("prefix", prefix), zap.Error(err))
	}
	return progress, nil
}

func (l *CheckoutLifecycle) retryWithdrawnUntrack(
	ctx context.Context, preview UntrackPreview, state *repositoryUntrackState,
) (UntrackResult, error) {
	out := UntrackResult{Prefix: preview.Prefix, Plan: preview.Plan}
	witness := prefixOwnerWitness{
		prefix: out.Prefix, root: state.metadata.RootPath, meta: state.metadata, continuation: state,
	}
	stopWatcher := func() {
		if ctx.Err() == nil {
			_ = l.detachWatcherContext(ctx, out.Prefix)
		}
	}
	var err error
	out.NodesRemoved, out.EdgesRemoved, err = l.mi.untrackRepoWithOwner(ctx, out.Prefix, true, nil, false, &witness, stopWatcher, nil)
	if err != nil {
		if errors.Is(err, errPrefixOwnerChanged) {
			return out, err
		}
		out.Pending = true
		l.logger.Warn("untrack: withdrawn repository removal is pending", zap.String("prefix", out.Prefix), zap.Error(err))
	}
	return out, nil
}

func (mi *MultiIndexer) commitConfirmedUntrackPayload(
	ctx context.Context, store repositoryPayloadSQLite, a *repositoryUntrackAdmission,
) (payload committedRepositoryUntrack, committed bool, err error) {
	// The reservation already drained admitted workers. Taking the batch
	// gate now cannot invert their batch-before-repository ordering.
	finishTopology, err := mi.admitRepositoryTeardown(ctx)
	if err != nil {
		return payload, false, err
	}
	defer func() { finishTopology(committed) }()

	purge := func() error {
		if err := a.wait(ctx); err != nil {
			return err
		}
		prefix, meta := a.expected.prefix, a.expected.meta
		contract, err := contractUntrackFrontier(a.indexer, func(ids []string) ([]string, error) {
			incoming, err := store.GetInEdgeIdentitiesByNodeIDsContext(ctx, ids)
			if err != nil {
				return nil, err
			}
			var bridges []string
			for _, edges := range incoming {
				for _, edge := range edges {
					if edge.Kind == graph.EdgeBridges && edge.From != "" {
						bridges = append(bridges, edge.From)
					}
				}
			}
			return bridges, nil
		})
		if err != nil {
			return err
		}
		goModuleAffected := mi.hasRepositoryUntrackModuleMetadata(prefix)
		if !goModuleAffected {
			files, err := store.RepoFilePathsContext(ctx, prefix, "", []string{"go"}, nil)
			if err != nil {
				return err
			}
			goModuleAffected = len(files) > 0
		}
		payload = committedRepositoryUntrack{
			admission:        a,
			nodesRemoved:     meta.NodeCount,
			edgesRemoved:     meta.EdgeCount,
			goModuleAffected: goModuleAffected,
			contract:         contract,
		}
		var purgeErr error
		payload.parkedGoCalls, committed, purgeErr = purgeSQLiteRepositoryPayload(ctx, store, prefix, true)
		if committed {
			purgeErr = errors.Join(purgeErr, a.commit())
		}
		return purgeErr
	}
	if sw, ok := mi.search.(*search.Swappable); ok {
		err = sw.SerializeVectorUpdateContext(ctx, purge)
	} else {
		err = purge()
	}
	return payload, committed, err
}
