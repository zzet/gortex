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

// committedRepositoryUntrack holds the facts needed after an atomic payload
// removal. Go-module impact and the contract frontier must be sampled before
// deleting the provider.
type committedRepositoryUntrack struct {
	admission         *repositoryUntrackAdmission
	nodesRemoved      int
	edgesRemoved      int
	goModuleAffected  bool
	parkedGoCalls     []graph.EdgeIdentity
	contract          DerivedInvalidationPlan
	releaseWithdrawal func()
}

func (c *committedRepositoryUntrack) releaseRepoWithdrawal() {
	if c == nil || c.releaseWithdrawal == nil {
		return
	}
	fn := c.releaseWithdrawal
	c.releaseWithdrawal = nil
	fn()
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

	// The lane is already closed, so admission keeps the historical
	// wait-until-admitted contract rather than leaving a closed lane with no
	// continuation behind on cancellation.
	finishTopologyMutation, err := mi.admitRepositoryTeardown(context.WithoutCancel(ctx))
	if err != nil {
		return 0, 0, err
	}
	topologyChanged := false
	defer func() { finishTopologyMutation(topologyChanged) }()

	var goModuleAffected bool
	if committed != nil {
		goModuleAffected = committed.goModuleAffected
	} else {
		goModuleAffected = mi.goModuleAffectedByRepositoryUntrack(repoPrefix)
	}
	mi.mu.Lock()
	if committed == nil && mi.isClosed() {
		mi.mu.Unlock()
		return 0, 0, errMultiIndexerClosed
	}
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
		if committed != nil {
			contract = committed.contract
		} else {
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
			state.payloadPurged = true
			state.parkedGoCalls = committed.parkedGoCalls
		} else {
			// Withdraw from unscoped serving reads before hiding the repository
			// from MultiIndexer so no window exists between hiding and purge
			// commit where serving reads still observe its rows.
			state.setWithdrawalRelease(graph.WithdrawRepoPrefix(mi.graph, repoPrefix))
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
	if committed != nil {
		mi.clearPendingRetryForRepo(repoPrefix)
	}
	if state.metadata != nil {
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
	if state.abandoned {
		return 0, 0, errRepositoryUntrackAbandoned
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

	if !state.indexerClosed {
		if state.indexer != nil {
			state.indexer.Close()
			state.indexer.releaseTrigramSearcher()
			state.indexer.trigramBudget().forget(state.indexer)
			state.indexer = nil
		}
		state.indexerClosed = true
	}

	// Purge and aggregate-vector publication share the vector update lane with
	// sibling installs. Successful phases are explicit so a disk-full/config
	// retry does not repeat a completed destructive scan.
	refresh := func(sw *search.Swappable) error {
		if !state.payloadPurged {
			if state.abandoned {
				return errRepositoryUntrackAbandoned
			}
			// Guard against a purge retry racing or running after Close so we
			// never re-withdraw or mutate storage after MultiIndexer shutdown.
			if mi.isClosed() {
				return errMultiIndexerClosed
			}
			// Legacy teardown withdraws the repository on creation and keeps the
			// hold continuously across rollback retries until either the purge
			// commits, the pending untrack is explicitly abandoned, or Close runs.
			if !state.hasWithdrawal() {
				state.setWithdrawalRelease(graph.WithdrawRepoPrefix(mi.graph, repoPrefix))
			}
			result, purgeErr := mi.purgeRepositoryPayloadStorage(context.Background(), repoPrefix, state.metadata)
			if result.committed {
				state.nodesRemoved = result.nodesRemoved
				state.edgesRemoved = result.edgesRemoved
				state.parkedGoCalls = result.parkedGoCalls
				state.payloadPurged = true
				state.releaseRepoWithdrawal()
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
		err = sw.SerializeVectorUpdate(func() error { return refresh(sw) })
	} else {
		err = refresh(nil)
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
	return state.nodesRemoved, state.edgesRemoved, nil
}

func (mi *MultiIndexer) goModuleAffectedByRepositoryUntrack(repoPrefix string) bool {
	return mi.hasRepositoryUntrackModuleMetadata(repoPrefix) ||
		len(graph.ReadRepoFilePaths(graph.UnfilteredStore(mi.graph), repoPrefix, "", []string{"go"}, nil)) > 0
}

func (mi *MultiIndexer) hasRepositoryUntrackModuleMetadata(repoPrefix string) bool {
	mi.goModuleMu.Lock()
	stamp := mi.goModuleFiles[repoPrefix]
	hadModule := hasGoModule(mi.goModuleCache, repoPrefix) || stamp.modified != 0
	mi.goModuleMu.Unlock()
	hadRules := mi.configMgr != nil && len(mi.configMgr.GetRepoConfig(repoPrefix).CrossWorkspaceDeps) > 0
	return hadModule || hadRules
}

var (
	errRepositoryUntrackContinuationChanged = fmt.Errorf("indexer: repository teardown continuation changed")
	errRepositoryUntrackAbandoned           = fmt.Errorf("indexer: repository teardown was abandoned")
)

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
		rawGraph := graph.UnfilteredStore(mi.graph)
		// A refused npm binding write leaves the provider in place.
		if err := restubTrackedNpmRepoIncoming(rawGraph, repoPrefix); err != nil {
			return result, err
		}
		if result.parkedGoCalls, err = parkRepoIncoming(rawGraph, repoPrefix); err != nil {
			return result, err
		}
		if purger, ok := rawGraph.(interface{ PurgeRepo(string) error }); ok {
			err = purger.PurgeRepo(repoPrefix)
		} else {
			result.nodesRemoved, result.edgesRemoved, err = evictRepoAllGenerations(rawGraph, repoPrefix)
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

// abandonUnpurgedRepositoryUntrack cancels a rolled-back, unpurged repository
// untrack continuation owned by lane (or an unreserved continuation when lane
// is nil), seals the abandoned state so no stale caller can re-withdraw in
// refresh, and returns any metadata that had been evicted from MultiIndexer so
// the lifecycle can restore tracking.
func (mi *MultiIndexer) abandonUnpurgedRepositoryUntrack(repoPrefix string, lane *repositoryCleanupLane) (*RepoMetadata, bool) {
	if mi == nil || repoPrefix == "" {
		return nil, false
	}
	mi.mu.RLock()
	state := mi.pendingRepositoryUntracks[repoPrefix]
	mi.mu.RUnlock()
	if state != nil {
		state.mu.Lock()
		if state.payloadPurged || state.completed || state.abandoned {
			state.mu.Unlock()
			return nil, false
		}
		if lane != nil {
			if state.coordinator != lane.coordinator {
				state.mu.Unlock()
				return nil, false
			}
		} else if state.coordinator != nil {
			state.coordinator.mu.Lock()
			reserved := state.coordinator.cleanupReservation != nil
			state.coordinator.mu.Unlock()
			if reserved {
				state.mu.Unlock()
				return nil, false
			}
		}
		state.abandoned = true
		state.closeRepoWithdrawal()
		meta := state.metadata
		mi.mu.Lock()
		mi.repositoryMutationMu.Lock()
		coord := state.coordinator
		if coord != nil {
			coord.mu.Lock()
		}
		if mi.pendingRepositoryUntracks[repoPrefix] == state {
			delete(mi.pendingRepositoryUntracks, repoPrefix)
			if coord != nil {
				if lane != nil && coord.cleanupReservation == lane.reservation {
					coord.cleanupReservation = nil
				}
				if mi.repositoryMutations[repoPrefix] == coord &&
					coord.bareOwner == nil &&
					coord.untrackAdmission == nil &&
					coord.cleanupReservation == nil {
					delete(mi.repositoryMutations, repoPrefix)
				}
			}
		}
		if coord != nil {
			coord.mu.Unlock()
		}
		mi.repositoryMutationMu.Unlock()
		mi.mu.Unlock()
		state.mu.Unlock()
		// Set lane.finalized after releasing state.mu so lock ordering never
		// inverts finalizeRepositoryCleanupLane (which locks lane.mu before state.mu).
		if lane != nil {
			lane.mu.Lock()
			lane.finalized = true
			lane.mu.Unlock()
		}
		return meta, true
	}
	if lane != nil && lane.coordinator != nil {
		lane.mu.Lock()
		defer lane.mu.Unlock()
		if lane.finalized {
			return nil, false
		}
		coord := lane.coordinator
		mi.mu.Lock()
		mi.repositoryMutationMu.Lock()
		coord.mu.Lock()
		released := false
		if coord.cleanupReservation == lane.reservation {
			coord.cleanupReservation = nil
			released = true
		}
		if released && !mi.lifecycleClosed && mi.repos[repoPrefix] != nil &&
			mi.repositoryMutations[repoPrefix] == coord &&
			coord.workCount == 0 && !coord.running &&
			coord.bareOwner == nil && coord.untrackAdmission == nil {
			// The repository was never evicted from MultiIndexer; reopen its
			// drained mutation lane so watchers and checkout recovery continue
			// to serve live mutations without a restart.
			coord.closed = false
			coord.closeDrain = nil
		}
		if mi.pendingRepositoryUntracks[repoPrefix] == nil &&
			mi.repos[repoPrefix] == nil &&
			mi.repositoryMutations[repoPrefix] == coord &&
			coord.bareOwner == nil &&
			coord.untrackAdmission == nil &&
			coord.cleanupReservation == nil {
			delete(mi.repositoryMutations, repoPrefix)
		}
		coord.mu.Unlock()
		mi.repositoryMutationMu.Unlock()
		mi.mu.Unlock()
		if released {
			lane.finalized = true
		}
		return nil, released
	}
	return nil, false
}
