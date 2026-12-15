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
	if !ok || store.ViewGeneration() != 0 {
		return l.ApplyUntrack(ctx, preview)
	}
	out := UntrackResult{Prefix: preview.Prefix, Plan: preview.Plan, Dependents: preview.Closure}
	if preview.uncatalogedOwner.meta == nil {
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

	// Deferred semantic enrichment runs outside the drained lane. Withdraw it
	// before the purge so it cannot write the repository back; a purge that
	// does not commit leaves the repository tracked, so it enriches again.
	a.indexer.withdrawDeferredEnrichment()
	commitCtx, withdrawn, err := l.withdrawAndDrainConfirmedUntrack(ctx, precommit, store, a)
	if err != nil {
		a.indexer.reopenDeferredEnrichment()
		return out, err
	}
	payload, committed, err := l.mi.commitConfirmedUntrackPayload(commitCtx, store, a)
	if !committed {
		if !withdrawn {
			a.indexer.reopenDeferredEnrichment()
			return out, err
		}
		// The configuration no longer names the repository and part of its
		// payload may be gone: it must never be served as tracked again.
		// The owned teardown hides it and keeps a continuation that retries
		// the removal; a restart finishes it as an orphan prefix.
		a.release()
		nodes, edges, teardownErr := l.evictRepoChecked(context.WithoutCancel(ctx), preview.Prefix, a.expected.root, reconcile.CauseUntrack)
		out.NodesRemoved, out.EdgesRemoved = nodes, edges
		out.Pending = teardownErr != nil
		if teardownErr != nil {
			l.logger.Warn("untrack: withdrawn repository removal is pending",
				zap.String("prefix", preview.Prefix), zap.NamedError("commit", err), zap.Error(teardownErr))
			return out, nil
		}
		return out, nil
	}
	// The transaction may have committed even if connection release failed.
	// Mandatory vector, config and lifecycle cleanup still belong to this
	// operation, and Close joins it through the already-admitted lifetime.
	nodes, edges, finishErr := l.finishCommittedRepositoryUntrack(ctx, payload)
	out.NodesRemoved, out.EdgesRemoved = nodes, edges
	return out, errors.Join(err, finishErr)
}

// repositoryBaseDrainer shrinks a departing repository's base rows in
// bounded, separately committed chunks (store_sqlite/repository_base_drain.go).
type repositoryBaseDrainer interface {
	BaseRepoRowsDrainableContext(context.Context, string) (bool, error)
	DrainUnreferencedBaseRepoRowsGatedContext(context.Context, string, store_sqlite.BaseDrainChunkGate) error
}

// withdrawAndDrainConfirmedUntrack keeps a large repository's gated commit
// small. Removing a repository in one transaction holds the whole-graph
// topology writer for as long as the purge takes, and every other
// repository's patch waits behind it.
//
// A repository small enough for one chunk keeps today's reversible path: the
// returned context is the request's and nothing has changed. A larger one is
// withdrawn first: its configuration entry is removed, durably, before any
// row is deleted, so a crash leaves an orphan prefix for warmup to purge
// rather than a tracked repository with half its payload. From that point
// the removal does not reverse and no longer belongs to the request: the drain
// and the commit run until done or until the lifecycle shuts down. Each drain
// chunk holds only a topology writer scoped to the repository.
//
// The drain only shrinks what the commit must remove. If it stops early, the
// commit removes the rest in its single transaction, as before.
func (l *CheckoutLifecycle) withdrawAndDrainConfirmedUntrack(
	ctx, precommit context.Context, store repositoryPayloadSQLite, a *repositoryUntrackAdmission,
) (context.Context, bool, error) {
	drainer, ok := store.(repositoryBaseDrainer)
	if !ok {
		return precommit, false, nil
	}
	prefix := a.expected.prefix
	drainable, err := drainer.BaseRepoRowsDrainableContext(precommit, prefix)
	if err != nil || !drainable {
		return precommit, false, err
	}
	if err := l.repositoryConfigFinalizer(a.expected.root, reconcile.CauseUntrack)(a.expected.meta); err != nil {
		return precommit, false, err
	}
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(l.transitionCtx, cancel)
	go func() {
		<-work.Done()
		stop()
	}()
	if l.transitionCtx.Err() != nil {
		cancel()
	}
	gate := func(ctx context.Context) (func(bool), error) { return l.mi.admitRepositoryDrainChunk(ctx, prefix) }
	if err := drainer.DrainUnreferencedBaseRepoRowsGatedContext(work, prefix, gate); err != nil {
		l.logger.Warn("untrack: pre-commit drain stopped; the commit removes the rest",
			zap.String("prefix", prefix), zap.Error(err))
	}
	return work, true, nil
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
