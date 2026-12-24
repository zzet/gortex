package indexer

import (
	"context"
	"errors"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

// UntrackRepoChecked hides and removes one live repository without changing
// its configured intent. It is used by promotion/replacement flows whose
// control-plane state is committed separately.
func (mi *MultiIndexer) UntrackRepoChecked(
	ctx context.Context, repoPrefix string,
) (nodesRemoved, edgesRemoved int, err error) {
	return mi.untrackRepoChecked(ctx, repoPrefix, false, nil)
}

// purgeRepoChecked is the authoritative lifecycle path. Unlike
// UntrackRepoChecked it also runs when no process-local registry entry exists,
// which is how a durable cleanup saga resumes after restart. finalize runs
// while the stable mutation lane is still closed; a failure therefore cannot
// open a retrack window before durable config removal succeeds.
func (mi *MultiIndexer) purgeRepoChecked(
	ctx context.Context,
	repoPrefix string,
	finalize func(*RepoMetadata) error,
) (nodesRemoved, edgesRemoved int, err error) {
	return mi.untrackRepoChecked(ctx, repoPrefix, true, finalize)
}

func (mi *MultiIndexer) untrackRepoChecked(
	ctx context.Context,
	repoPrefix string,
	force bool,
	finalize func(*RepoMetadata) error,
) (nodesRemoved, edgesRemoved int, err error) {
	return mi.untrackRepoCheckedRetainingAdmission(ctx, repoPrefix, force, finalize, false)
}

// untrackRepoCheckedRetainingAdmission is the lifecycle-only continuation path.
// Legacy callers keep the four-argument wrapper and release admission normally.
func (mi *MultiIndexer) untrackRepoCheckedRetainingAdmission(
	ctx context.Context,
	repoPrefix string,
	force bool,
	finalize func(*RepoMetadata) error,
	retainAdmission bool,
) (nodesRemoved, edgesRemoved int, err error) {
	return mi.untrackRepoWithOwner(ctx, repoPrefix, force, finalize, retainAdmission, nil, nil, nil)
}

// purgeRepoOwnedChecked is promotion rollback, not authoritative untrack. It
// may remove only the registration that attempt actually observed. The witness
// is checked again after the existing stable lane drains and before payload or
// registry teardown; a replacement owner is never selected by prefix alone.
func (mi *MultiIndexer) purgeRepoOwnedChecked(ctx context.Context, expected prefixOwnerWitness, stopWatcher func()) (int, int, error) {
	if expected.meta == nil || expected.prefix == "" {
		return 0, 0, errPrefixIdentityUnknown
	}
	return mi.untrackRepoWithOwner(ctx, expected.prefix, true, nil, false, &expected, stopWatcher, nil)
}

// committedRepositoryUntrack carries an irreversible untrack to finalization.
// Go-module impact and the contract frontier are sampled before the payload
// cut. pendingPurge is set when config withdrawal preceded a refused cut.
type committedRepositoryUntrack struct {
	admission        *repositoryUntrackAdmission
	nodesRemoved     int
	edgesRemoved     int
	goModuleAffected bool
	parkedGoCalls    []graph.EdgeIdentity
	contract         DerivedInvalidationPlan
	pendingPurge     repositoryPayloadSQLite
	withdrawal       *repoUntrackProgress
}

func (mi *MultiIndexer) untrackRepoWithOwner(
	ctx context.Context,
	repoPrefix string,
	force bool,
	finalize func(*RepoMetadata) error,
	retainAdmission bool,
	expected *prefixOwnerWitness,
	stopOwnedWatcher func(),
	committed *committedRepositoryUntrack,
) (nodesRemoved, edgesRemoved int, err error) {
	if repoPrefix == "" {
		return 0, 0, fmt.Errorf("indexer: repository teardown refuses an empty prefix")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if committed == nil && mi.isClosed() {
		return 0, 0, errMultiIndexerClosed
	}

	// Reuse the continuation first. The lane it owns stayed closed when the
	// earlier attempt failed, so no new repository generation can have crossed
	// the teardown boundary.
	mi.mu.RLock()
	state := mi.pendingRepositoryUntracks[repoPrefix]
	metaSnapshot, tracked := mi.repos[repoPrefix]
	idxSnapshot := mi.indexers[repoPrefix]
	ownerErr := mi.validatePrefixCleanupOwnerLocked(repoPrefix, expected)
	mi.mu.RUnlock()
	if ownerErr != nil {
		return 0, 0, ownerErr
	}

	var coordinator *repositoryMutationCoordinator
	if committed != nil {
		coordinator = committed.admission.coordinator
	} else if state != nil {
		coordinator = state.coordinator
	} else if tracked {
		var current bool
		coordinator, current = mi.repositoryMutationCoordinatorForTeardownSnapshot(
			repoPrefix, metaSnapshot, idxSnapshot,
		)
		if !current {
			mi.mu.RLock()
			state = mi.pendingRepositoryUntracks[repoPrefix]
			mi.mu.RUnlock()
			if state == nil {
				return 0, 0, fmt.Errorf("indexer: repository teardown for %s was superseded", repoPrefix)
			}
			coordinator = state.coordinator
		}
	} else {
		if !force {
			mi.slugRec.forget(repoPrefix)
			return 0, 0, nil
		}
		coordinator = mi.repositoryMutationCoordinator(repoPrefix)
	}
	if coordinator == nil {
		return 0, 0, fmt.Errorf("indexer: repository teardown for %s has no mutation lane", repoPrefix)
	}

	// Admission closes before the registry is hidden. Waiting outside mi.mu
	// lets the in-flight mutation tail finish without lock inversion.
	if committed == nil {
		if err := coordinator.closeAndWait(ctx); err != nil {
			return 0, 0, fmt.Errorf("indexer: drain repository %s before teardown: %w", repoPrefix, err)
		}
	}
	mi.mu.RLock()
	ownerErr = mi.validatePrefixCleanupOwnerLocked(repoPrefix, expected)
	mi.mu.RUnlock()
	if ownerErr != nil {
		return 0, 0, ownerErr
	}
	// Deferred semantic enrichment runs outside the lane drained above.
	// Withdraw it before the purge so it cannot write the repository back;
	// this waits for an in-flight write, not for the enrichment's compute.
	if committed == nil {
		idxSnapshot.withdrawDeferredEnrichment()
	}

	// Legacy and postcommit cleanup own publication once they reach this
	// point. A withdrawn payload still awaiting its final cut can instead
	// leave the exact continuation behind if topology admission is canceled.
	topologyCtx := context.WithoutCancel(ctx)
	withdrawn := (committed != nil && committed.pendingPurge != nil) || (state != nil && state.withdrawal != nil)
	if withdrawn {
		topologyCtx = ctx
	}
	finishTopologyMutation, topologyErr := mi.admitRepositoryTeardown(topologyCtx)
	topologyChanged := false
	if finishTopologyMutation != nil {
		defer func() { finishTopologyMutation(topologyChanged) }()
	}
	if topologyErr == nil && withdrawn {
		topologyErr = ctx.Err()
	}
	if topologyErr != nil && (committed == nil || committed.pendingPurge == nil) {
		return 0, 0, topologyErr
	}

	var goModuleAffected bool
	if committed != nil && committed.pendingPurge == nil {
		goModuleAffected = committed.goModuleAffected
	} else if topologyErr == nil && state == nil {
		goModuleAffected = mi.goModuleAffectedByRepositoryUntrack(repoPrefix)
	}
	mi.mu.Lock()
	if err := mi.validatePrefixCleanupOwnerLocked(repoPrefix, expected); err != nil {
		mi.mu.Unlock()
		return 0, 0, err
	}
	state = mi.pendingRepositoryUntracks[repoPrefix]
	if state == nil {
		meta := mi.repos[repoPrefix]
		idx := mi.indexers[repoPrefix]
		if meta == nil && !force {
			mi.mu.Unlock()
			mi.slugRec.forget(repoPrefix)
			return 0, 0, nil
		}
		if mi.existingRepositoryMutationCoordinator(repoPrefix) != coordinator ||
			(idx != nil && !idx.hasRepositoryMutationCoordinator(coordinator)) {
			mi.mu.Unlock()
			return 0, 0, fmt.Errorf("indexer: repository teardown for %s lost its mutation lane", repoPrefix)
		}
		var contract DerivedInvalidationPlan
		if committed != nil && committed.pendingPurge == nil {
			contract = committed.contract
		} else if topologyErr == nil {
			contract = mi.contractInvalidationPlanForRepo(idx)
		}
		state = &repositoryUntrackState{
			metadata:         meta,
			indexer:          idx,
			coordinator:      coordinator,
			contract:         contract,
			finalize:         finalize,
			goModuleAffected: goModuleAffected,
		}
		if committed != nil {
			state.nodesRemoved = committed.nodesRemoved
			state.edgesRemoved = committed.edgesRemoved
			state.payloadPurged = committed.pendingPurge == nil
			state.parkedGoCalls = committed.parkedGoCalls
			state.withdrawal = committed.withdrawal
			state.pendingPurge = committed.pendingPurge
			state.configFinalized = committed.withdrawal != nil
			state.planPending = topologyErr != nil
		}
		if mi.pendingRepositoryUntracks == nil {
			mi.pendingRepositoryUntracks = make(map[string]*repositoryUntrackState)
		}
		mi.pendingRepositoryUntracks[repoPrefix] = state
		if meta != nil {
			delete(mi.repos, repoPrefix)
			delete(mi.indexers, repoPrefix)
			mi.releaseBoundRecoveryRelationsLocked(repoPrefix, nil)
			topologyChanged = true
		}
		mi.markRemovedContractWorkspace(repoPrefix)
	}
	mi.mu.Unlock()
	mi.slugRec.forget(repoPrefix)
	if topologyErr != nil {
		return 0, 0, topologyErr
	}
	if committed != nil && committed.pendingPurge == nil {
		mi.clearPendingRetryForRepo(repoPrefix)
	}
	if state.metadata != nil && state.withdrawal == nil {
		mi.forgetRepoLoad(state.metadata.RootPath)
	}
	if expected != nil && stopOwnedWatcher != nil {
		// The witness was accepted inside the drained stable lane and the
		// registry is hidden. Stop only that owner's watcher, outside mi.mu
		// and the cleanup continuation lock.
		stopOwnedWatcher()
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	if state.planPending {
		state.goModuleAffected = mi.goModuleAffectedByRepositoryUntrack(repoPrefix)
		state.contract = mi.contractInvalidationPlanForRepo(state.indexer)
		state.planPending = false
	}
	if state.metadata != nil {
		invalidateResolutionInputs(state.metadata.RootPath)
	}
	state.retainAdmission = state.retainAdmission || retainAdmission
	if state.finalize == nil && finalize != nil {
		state.finalize = finalize
	}
	finalizeConfig := func() error {
		if state.configFinalized || state.finalize == nil {
			return nil
		}
		if err := state.finalize(state.metadata); err != nil {
			return fmt.Errorf("indexer: finalize repository cleanup for %s: %w", repoPrefix, err)
		}
		state.configFinalized = true
		return nil
	}
	if state.completed {
		if err := mi.finalizeCompletedRepositoryUntrackConfig(repoPrefix, state, coordinator); err != nil {
			return state.nodesRemoved, state.edgesRemoved, err
		}
		return state.nodesRemoved, state.edgesRemoved, nil
	}

	closeIndexer := func() {
		if state.indexerClosed {
			return
		}
		if state.indexer != nil {
			state.indexer.Close()
			state.indexer.releaseTrigramSearcher()
			state.indexer.trigramBudget().forget(state.indexer)
			state.indexer = nil
		}
		state.indexerClosed = true
	}
	if state.pendingPurge == nil {
		closeIndexer()
	}

	// Purge and aggregate-vector publication share the vector update lane with
	// sibling installs. Successful phases are explicit so a disk-full/config
	// retry does not repeat a completed destructive scan.
	refresh := func(sw *search.Swappable) error {
		if !state.payloadPurged {
			// Legacy teardown has already withdrawn the repository. Keep its
			// existing owned lifetime until the reversible admission composes
			// the request context with this storage cut.
			var result repositoryPayloadRemoval
			var purgeErr error
			if state.pendingPurge != nil {
				result.parkedGoCalls, result.committed, purgeErr = purgeSQLiteRepositoryPayload(ctx, state.pendingPurge, repoPrefix, true)
				result.nodesRemoved, result.edgesRemoved = state.metadata.NodeCount, state.metadata.EdgeCount
			} else {
				result, purgeErr = mi.purgeRepositoryPayloadStorage(context.Background(), repoPrefix, state.metadata)
			}
			if result.committed {
				if state.withdrawal != nil {
					state.withdrawal.payloadPurged()
				}
				state.nodesRemoved = result.nodesRemoved
				state.edgesRemoved = result.edgesRemoved
				state.parkedGoCalls = result.parkedGoCalls
				state.payloadPurged = true
				mi.clearPendingRetryForRepo(repoPrefix)
				topologyChanged = true
			}
			if purgeErr != nil {
				return purgeErr
			}
		}
		if len(state.parkedGoCalls) > 0 {
			if err := mi.finalizeUntrackedGoModuleCalls(state.parkedGoCalls); err != nil {
				return err
			}
			state.parkedGoCalls = nil
		}
		if !state.replacedSettled {
			// No later pass reads the links that ended here: they become
			// references by name now.
			if _, err := mi.resolveReplacedReferences(context.Background(), repoPrefix); err != nil {
				return err
			}
			state.replacedSettled = true
		}
		if !state.vectorPublished {
			if publishErr := mi.publishVectorCorpusAfterRepoRemoval(ctx, repoPrefix, sw); publishErr != nil {
				return publishErr
			}
			state.vectorPublished = true
		}
		return nil
	}
	if sw, ok := mi.search.(*search.Swappable); ok {
		if state.pendingPurge == nil || state.payloadPurged {
			err = sw.SerializeVectorUpdate(func() error { return refresh(sw) })
		} else {
			err = sw.SerializeVectorUpdateContext(ctx, func() error { return refresh(sw) })
		}
	} else {
		err = refresh(nil)
	}
	if state.payloadPurged {
		closeIndexer()
	}
	if err != nil {
		return state.nodesRemoved, state.edgesRemoved,
			fmt.Errorf("indexer: authoritative cleanup for %s: %w", repoPrefix, err)
	}

	if err := finalizeConfig(); err != nil {
		return state.nodesRemoved, state.edgesRemoved, err
	}
	if !state.contract.Empty() {
		mi.ReconcileContractEdgesForFrontier(state.contract)
	}
	if state.goModuleAffected {
		mi.goModuleRetry.Invalidate()
		cr := mi.newCrossRepoResolver()
		if err := cr.RetryGoModuleDeps(ctx); err != nil {
			// Removal and config finalization already committed. The invalidated
			// retry state lets the next module pass finish this optional tail.
			mi.logger.Warn("settle Go module callers after untrack deferred", zap.String("repo", repoPrefix), zap.Error(err))
		}
		// A canceled sweep can already have changed a bounded batch. Finish
		// the source/parallel tails it recorded before dropping this pass.
		mi.finishGoModuleCalls(cr)
		mi.reconcileRetargetedTestCalls(cr.TakeRetargetedTestCallFiles())
	}

	// A cleanup reservation wins atomically over continuation deletion and
	// keeps this exact closed lane for lifecycle finalization.
	state.completed = true
	if state.retainAdmission || committed != nil {
		return state.nodesRemoved, state.edgesRemoved, nil
	}
	retained, detached := mi.detachRepositoryUntrackContinuation(repoPrefix, state, coordinator, nil, nil)
	if retained {
		state.retainAdmission = true
		return state.nodesRemoved, state.edgesRemoved, nil
	}
	if !detached {
		return state.nodesRemoved, state.edgesRemoved,
			fmt.Errorf("%w for %s", errRepositoryUntrackContinuationChanged, repoPrefix)
	}
	if state.withdrawal != nil {
		mi.forgetRepoUntrackProgress(state.metadata.RootPath, state.withdrawal)
	}
	return state.nodesRemoved, state.edgesRemoved, nil
}

func (mi *MultiIndexer) goModuleAffectedByRepositoryUntrack(repoPrefix string) bool {
	return mi.hasRepositoryUntrackModuleMetadata(repoPrefix) ||
		len(graph.ReadRepoFilePaths(mi.graph, repoPrefix, "", []string{"go"}, nil)) > 0
}

func (mi *MultiIndexer) hasRepositoryUntrackModuleMetadata(repoPrefix string) bool {
	mi.goModuleMu.Lock()
	stamp := mi.goModuleFiles[repoPrefix]
	hadModule := mi.goModuleCache[repoPrefix] != "" || stamp.modified != 0
	mi.goModuleMu.Unlock()
	hadRules := mi.configMgr != nil && len(mi.configMgr.GetRepoConfig(repoPrefix).CrossWorkspaceDeps) > 0
	return hadModule || hadRules
}

var errRepositoryUntrackContinuationChanged = fmt.Errorf("indexer: repository teardown continuation changed")

// finalizeCompletedRepositoryUntrackConfig runs a callback supplied after the
// payload phases completed only while the same continuation and mutation lane
// still own the prefix. The caller owns state.mu through the callback.
func (mi *MultiIndexer) finalizeCompletedRepositoryUntrackConfig(
	repoPrefix string,
	state *repositoryUntrackState,
	coordinator *repositoryMutationCoordinator,
) error {
	if state == nil || coordinator == nil || state.coordinator != coordinator {
		return fmt.Errorf("%w for %s", errRepositoryUntrackContinuationChanged, repoPrefix)
	}
	if state.configFinalized || state.finalize == nil {
		return nil
	}
	mi.mu.RLock()
	mi.repositoryMutationMu.Lock()
	current := mi.pendingRepositoryUntracks[repoPrefix] == state &&
		mi.repositoryMutations[repoPrefix] == coordinator
	mi.repositoryMutationMu.Unlock()
	mi.mu.RUnlock()
	if !current {
		return fmt.Errorf("%w for %s", errRepositoryUntrackContinuationChanged, repoPrefix)
	}
	if err := state.finalize(state.metadata); err != nil {
		return fmt.Errorf("indexer: finalize repository cleanup for %s: %w", repoPrefix, err)
	}
	state.configFinalized = true
	return nil
}

type repositoryPayloadRemoval struct {
	committed                  bool
	nodesRemoved, edgesRemoved int
	parkedGoCalls              []graph.EdgeIdentity
}

// purgeRepositoryPayloadStorage reports the physical cut independently of the
// resolver and control-plane continuation. Only native base SQLite makes a
// failed precommit result reversible. Other handles and backends keep their
// existing purge and restub extensions.
func (mi *MultiIndexer) purgeRepositoryPayloadStorage(ctx context.Context, repoPrefix string, meta *RepoMetadata) (result repositoryPayloadRemoval, err error) {
	if store, ok := mi.graph.(*store_sqlite.Store); ok && store.ViewGeneration() == 0 {
		result.parkedGoCalls, result.committed, err = purgeSQLiteRepositoryPayload(ctx, store, repoPrefix, false)
	} else {
		// A refused npm binding write leaves the provider in place.
		if err := restubTrackedNpmRepoIncoming(mi.graph, repoPrefix); err != nil {
			return result, err
		}
		if result.parkedGoCalls, err = parkRepoIncoming(mi.graph, repoPrefix); err != nil {
			return result, err
		}
		if purger, ok := mi.graph.(interface{ PurgeRepo(string) error }); ok {
			err = purger.PurgeRepo(repoPrefix)
		} else {
			result.nodesRemoved, result.edgesRemoved, err = evictRepoAllGenerations(mi.graph, repoPrefix)
			result.committed = err == nil
			return result, err
		}
		result.committed = err == nil
	}
	if result.committed && meta != nil {
		result.nodesRemoved, result.edgesRemoved = meta.NodeCount, meta.EdgeCount
	}
	if err != nil {
		return result, fmt.Errorf("purge repository payload: %w", err)
	}
	return result, nil
}

func (mi *MultiIndexer) purgeRepositoryPayload(repoPrefix string, meta *RepoMetadata) (int, int, error) {
	result, err := mi.purgeRepositoryPayloadStorage(context.Background(), repoPrefix, meta)
	if result.committed {
		_, replacedErr := mi.resolveReplacedReferences(context.Background(), repoPrefix)
		err = errors.Join(err, mi.finalizeUntrackedGoModuleCalls(result.parkedGoCalls), replacedErr)
	}
	return result.nodesRemoved, result.edgesRemoved, err
}

func (mi *MultiIndexer) finalizeUntrackedGoModuleCalls(parked []graph.EdgeIdentity) error {
	if len(parked) == 0 {
		return nil
	}
	cr := mi.newCrossRepoResolver()
	if err := cr.ResolveDeferredGoModuleEdgeIdentities(parked); err != nil {
		return err
	}
	mi.finishGoModuleCalls(cr)
	mi.reconcileRetargetedTestCalls(cr.TakeRetargetedTestCallFiles())
	return nil
}
