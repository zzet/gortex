package indexer

import (
	"context"
	"errors"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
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
	payload, committed, err := l.mi.commitConfirmedUntrackPayload(precommit, store, a)
	defer payload.releaseRepoWithdrawal()
	if !committed {
		a.indexer.reopenDeferredEnrichment()
		return out, err
	}
	// The transaction may have committed even if connection release failed.
	// Mandatory vector, config and lifecycle cleanup still belong to this
	// operation, and Close joins it through the already-admitted lifetime.
	nodes, edges, finishErr := l.finishCommittedRepositoryUntrack(ctx, payload)
	out.NodesRemoved, out.EdgesRemoved = nodes, edges
	return out, errors.Join(err, finishErr)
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
		releaseWithdrawal := graph.WithdrawRepoPrefix(mi.graph, prefix)
		var purgeErr error
		payload.parkedGoCalls, committed, purgeErr = purgeSQLiteRepositoryPayload(ctx, store, prefix, true)
		if committed {
			payload.releaseWithdrawal = releaseWithdrawal
			purgeErr = errors.Join(purgeErr, a.commit())
		} else {
			// Rollback is confirmed with no retry pending: release immediately
			// so unscoped serving reads see the intact tracked repository again.
			releaseWithdrawal()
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
