package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/runtimeactivity"
)

// errOrphanedCommitReservation rejects an adopted building commit generation
// whose former process-local flight vanished (e.g. unclean restart) so the
// build retries once on a clean generation rather than inheriting unverified
// partial payload or sidecar rows.
var errOrphanedCommitReservation = errors.New("indexer: orphaned building commit generation reservation")

type commitBuildStage uint8

const (
	commitStagePassDone commitBuildStage = iota + 1
	commitStageEnriched
	commitStageSeparating
	commitStageSeparated
	commitStageMetadataWritten
)

type onDiskSepPhase uint8

const (
	sepPhaseContext onDiskSepPhase = iota
	sepPhaseUnanchored
	sepPhaseCarry
	sepPhaseRedundant
	sepPhaseDone
)

type onDiskSeparationState struct {
	session                      *store_sqlite.WithdrawalSession
	phase                        onDiskSepPhase
	withheld                     map[string]struct{}
	withheldPaths, retainedPaths []string
	declaredWithheld             bool
	nodes, edges, kept           int
	contextWork, unanchoredWork  *store_sqlite.PayloadWithdrawal
	carryWork, redundantWork     *store_sqlite.PayloadWithdrawal
}

// commitBindingWriteObserver wraps a generation handle during resumable
// committed type-checking so mid-apply cancellation after binding replacement
// latches goRederived without altering non-resumable paths.
type commitBindingWriteObserver struct {
	*store_sqlite.Store
	wrote atomic.Bool
}

func (o *commitBindingWriteObserver) ReplaceSemanticBindingTypes(repoPrefix string, rows []graph.SemanticBindingType) error {
	o.wrote.Store(true)
	return o.Store.ReplaceSemanticBindingTypes(repoPrefix, rows)
}

type commitAncestryStamp struct {
	generation int64
	epoch      uint64
	input      store_sqlite.PayloadInputRevision
}

// commitBuildState holds pure-value, copyable post-pass continuation state.
// Every fresh build initializes it on the stack; heap allocation of
// commitBuildFlight occurs only when a commit build actually suspends.
type commitBuildState struct {
	stage                       commitBuildStage
	plan                        buildPlan
	report                      BuildReport
	separation                  contextSeparation
	enrichmentOwed, goRederived bool
	// resumable: a stop after the current stage loses nothing.
	resumable bool
	onDiskSep *onDiskSeparationState
}

// commitBuildFlight owns one live suspended commit-layer build across
// interactive lane yields. It holds no scarce resources beyond the generation's
// process-local PayloadBuildFlight pin.
type commitBuildFlight struct {
	key, incarnation       string
	base                   primaryBase
	ancestry               []commitAncestryStamp
	generationID           int64
	handle                 *store_sqlite.Store
	flight                 *store_sqlite.PayloadBuildFlight
	state                  commitBuildState
	progressSeq            uint64
	resumes                int
	suspendedAt, expiresAt time.Time
	hardDeadline           time.Time
	expiryTimer            *time.Timer
	abandoned              atomic.Bool
}

func captureCommitAncestry(store *store_sqlite.Store, base LayerBase) ([]commitAncestryStamp, bool) {
	if store == nil {
		return nil, false
	}
	clb, ok := base.(commitLayerBase)
	if !ok || len(clb.stack) == 0 || len(clb.cloneSources) != len(clb.stack) {
		return nil, false
	}
	stamps := make([]commitAncestryStamp, 0, len(clb.cloneSources))
	for _, src := range clb.cloneSources {
		if src.Generation <= 0 || src.Handle == nil {
			return nil, false
		}
		layer, ok := src.Layer.(*graphview.GenerationLayer)
		if !ok {
			return nil, false
		}
		projRev := layer.ProjectionRevision()
		if projRev != src.Handle.PayloadInputRevision() {
			return nil, false
		}
		stamps = append(stamps, commitAncestryStamp{
			generation: src.Generation,
			epoch:      store.GenerationCorrectionEpoch(src.Generation),
			input:      projRev,
		})
	}
	return stamps, true
}

func commitAncestryUnchanged(store *store_sqlite.Store, stamps []commitAncestryStamp, baseReader LayerBase) bool {
	if store == nil || len(stamps) == 0 {
		return false
	}
	if baseReader != nil {
		clb, ok := baseReader.(commitLayerBase)
		if !ok || len(clb.stack) == 0 || len(clb.cloneSources) != len(clb.stack) || len(clb.cloneSources) != len(stamps) {
			return false
		}
		for i, stamp := range stamps {
			src := clb.cloneSources[i]
			layer, ok := src.Layer.(*graphview.GenerationLayer)
			if !ok || src.Generation != stamp.generation || src.Handle == nil {
				return false
			}
			if store.GenerationCorrectionEpoch(stamp.generation) != stamp.epoch {
				return false
			}
			if layer.ProjectionRevision() != stamp.input || src.Handle.PayloadInputRevision() != stamp.input {
				return false
			}
		}
		return true
	}
	for _, stamp := range stamps {
		if store.GenerationCorrectionEpoch(stamp.generation) != stamp.epoch {
			return false
		}
		if store.AtGeneration(stamp.generation).PayloadInputRevision() != stamp.input {
			return false
		}
	}
	return true
}

func (b *SparseGenerationBuilder) canSuspendCommitFlight(
	ctx context.Context,
	err error,
	req BuildRequest,
	stage commitBuildStage,
	existingAncestry []commitAncestryStamp,
) ([]commitAncestryStamp, bool) {
	if stage < commitStagePassDone {
		return nil, false
	}
	if req.Identity.BaseGenerationID <= 0 {
		return nil, false
	}
	if !isBackgroundLaneYieldCancel(ctx) {
		return nil, false
	}
	if !errors.Is(err, context.Canceled) {
		return nil, false
	}
	if errors.Is(err, store_sqlite.ErrWarmupWALPressure) ||
		errors.Is(err, errCommitTargetMoved) ||
		errors.Is(err, errCheckoutOwnershipLost) ||
		errors.Is(err, errDependencyRevisionChanged) ||
		errors.Is(err, errBaseMoved) ||
		errors.Is(err, errRouteMoved) {
		return nil, false
	}
	if len(existingAncestry) == 0 {
		return captureCommitAncestry(b.Store, req.Base)
	}
	if !commitAncestryUnchanged(b.Store, existingAncestry, nil) {
		return nil, false
	}
	return existingAncestry, true
}

func (f *commitBuildFlight) abandon(b *SparseGenerationBuilder, ctx context.Context, cause error) {
	if f == nil || !f.abandoned.CompareAndSwap(false, true) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), generationAbandonTimeout)
	defer cancel()
	if cause == nil {
		cause = fmt.Errorf("indexer: payload generation %d abandoned before publication", f.generationID)
	}
	attemptFrom(ctx).failed(f.generationID, generationFailureCause(ctx, cause))
	reason := generationFailureReason(ctx, cause, "build abandoned before publication")
	if b != nil {
		b.abandon(cleanupCtx, f.generationID, reason)
		f.state.report.Work.finish(b.Store, f.generationID, &f.state.report)
	}
	if f.flight != nil {
		f.flight.Complete(cause)
	}
}

func (b *SparseGenerationBuilder) withdrawalAfterCommit(onProgress func()) func(*store_sqlite.Store) error {
	if onProgress == nil {
		return b.withdrawalCommitted
	}
	next := b.withdrawalCommitted
	return func(store *store_sqlite.Store) error {
		onProgress()
		if next != nil {
			return next(store)
		}
		return nil
	}
}

func (b *SparseGenerationBuilder) initOnDiskSeparation(
	ctx context.Context,
	req BuildRequest,
	handle *store_sqlite.Store,
	s *commitBuildState,
	onProgress func(),
) (*onDiskSeparationState, error) {
	rederived := providerRederivedLanguages(&s.report)
	if s.goRederived {
		rederived["go"] = struct{}{}
	}
	session := handle.NewWithdrawalSession(string(graphview.CapSyntaxGraph))
	session.AfterCommit = b.withdrawalAfterCommit(onProgress)
	sp, err := b.planContextSeparation(ctx, req, s.plan, session, rederived)
	if err != nil {
		return nil, err
	}
	sep := &onDiskSeparationState{
		session:          session,
		withheld:         sp.withheld,
		withheldPaths:    sp.withheldPaths,
		retainedPaths:    sp.retainedPaths,
		declaredWithheld: sp.declaredWithheld,
	}
	if sp.empty {
		sep.phase = sepPhaseRedundant
		return sep, nil
	}
	if len(sp.carryReplaced)+len(sp.carryAddNodes)+len(sp.carryAddEdges) > 0 {
		sep.carryWork = &store_sqlite.PayloadWithdrawal{
			Edges:    sp.carryReplaced,
			AddNodes: sp.carryAddNodes,
			AddEdges: sp.carryAddEdges,
		}
	}
	if len(sp.withheldPaths) == 0 {
		if sep.carryWork != nil {
			sep.phase = sepPhaseCarry
		} else {
			sep.phase = sepPhaseRedundant
		}
		return sep, nil
	}
	ids, remove, surviving, err := sp.carried.withdrawalKeys(ctx, sp.carriedNodes, sp.withheld, len(sp.contractPaths) > 0)
	if err != nil {
		return nil, err
	}
	sep.contextWork = &store_sqlite.PayloadWithdrawal{
		RepoPrefix: req.RepoPrefix,
		Files:      sp.withheldPaths,
		NodeIDs:    ids,
		Edges:      remove,
	}
	sep.nodes = len(ids)
	sep.edges = len(remove)
	sep.kept = surviving
	sep.phase = sepPhaseContext
	return sep, nil
}

func (b *SparseGenerationBuilder) advanceOnDiskSeparation(
	ctx context.Context,
	req BuildRequest,
	handle *store_sqlite.Store,
	sep *onDiskSeparationState,
) error {
	for sep.phase != sepPhaseDone {
		switch sep.phase {
		case sepPhaseContext:
			if sep.contextWork != nil {
				if err := sep.session.WithdrawPayload(ctx, sep.contextWork); err != nil {
					return err
				}
				sep.contextWork = nil
			}
			if sep.declaredWithheld {
				sep.phase = sepPhaseUnanchored
			} else {
				sep.phase = sepPhaseCarry
			}
		case sepPhaseUnanchored:
			if sep.unanchoredWork == nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				pruned, remove := planUnanchoredPathless(req.RepoPrefix, handle, sep.withheld, true)
				if len(pruned) == 0 {
					sep.phase = sepPhaseCarry
					continue
				}
				sep.nodes += len(pruned)
				sep.edges += len(remove)
				sep.unanchoredWork = &store_sqlite.PayloadWithdrawal{
					NodeIDs: pruned,
					Edges:   remove,
				}
			}
			if err := sep.session.WithdrawPayload(ctx, sep.unanchoredWork); err != nil {
				return err
			}
			sep.unanchoredWork = nil
			sep.phase = sepPhaseCarry
		case sepPhaseCarry:
			if sep.carryWork != nil {
				if err := sep.session.WithdrawPayload(ctx, sep.carryWork); err != nil {
					return err
				}
				sep.carryWork = nil
			}
			sep.phase = sepPhaseRedundant
		case sepPhaseRedundant:
			if sep.redundantWork == nil {
				if err := ctx.Err(); err != nil {
					return err
				}
				rp, err := planRedundantPathless(handle, req.Base)
				if err != nil {
					return err
				}
				w := rp.withdrawal()
				if w == nil {
					sep.phase = sepPhaseDone
					continue
				}
				sep.redundantWork = w
			}
			if err := sep.session.WithdrawPayload(ctx, sep.redundantWork); err != nil {
				return err
			}
			sep.redundantWork = nil
			sep.phase = sepPhaseDone
		}
	}
	return nil
}

// runPostPassStages executes every stage after runPass completes through
// publication. Fresh builds invoke it inline with their stack-local state and
// bulk window; resumed commit builds invoke it with window == nil on the same
// building generation.
func (b *SparseGenerationBuilder) runPostPassStages(
	ctx context.Context,
	req BuildRequest,
	generationID int64,
	handle *store_sqlite.Store,
	window *generationBulkWindow,
	emptyInputs *contractCoreInputJournal,
	emptyWritten *bool,
	onProgress func(),
	s *commitBuildState,
) (bool, error) {
	stageDone := func() {
		if onProgress != nil {
			onProgress()
		}
		if s.resumable {
			endLaneHold(ctx)
		}
	}
	if s.stage == commitStagePassDone {
		if b.commitStageReached != nil {
			b.commitStageReached(ctx, commitStagePassDone)
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if req.checkNeeded != nil && len(s.plan.indexed) > 0 {
			if err := req.checkNeeded(ctx); err != nil {
				return false, err
			}
		}
		if s.enrichmentOwed {
			observeBindings := req.resumeSlot != nil && len(s.plan.indexed) > 0 &&
				req.Identity.BaseGenerationID > 0 && b.Semantic != nil && !s.goRederived &&
				req.committedTypecheck != nil && req.Enrich == nil && enrichesWorkingCopy(req.Identity)
			if observeBindings {
				obs := &commitBindingWriteObserver{Store: handle}
				b.runCommittedTypecheck(ctx, req, obs, &s.report)
				if obs.wrote.Load() {
					s.goRederived = true
				}
			} else {
				b.runEnrichment(ctx, req, handle, &s.report)
			}
			tc := s.report.CommittedTypecheck
			if tc.Compiler != nil || tc.Preempted || (tc.Ran && !tc.NothingToCheck) {
				s.goRederived = true
			}
			if err := ctx.Err(); err != nil {
				return false, err
			}
			s.enrichmentOwed = false
		}
		s.report.Work.mark("enrich")
		markPayloadPhase(ctx, generationID, PublicationSemanticDone)
		if s.separation.applied {
			s.stage = commitStageSeparated
		} else {
			s.stage = commitStageEnriched
		}
		stageDone()
	}

	if s.stage == commitStageEnriched || s.stage == commitStageSeparating {
		if s.stage == commitStageEnriched && b.commitStageReached != nil {
			b.commitStageReached(ctx, commitStageEnriched)
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		s.stage = commitStageSeparating
		if s.onDiskSep == nil {
			sep, err := b.initOnDiskSeparation(ctx, req, handle, s, onProgress)
			if err != nil {
				return false, err
			}
			s.onDiskSep = sep
		} else {
			s.onDiskSep.session.ResetWaitBudget()
			s.onDiskSep.session.AfterCommit = b.withdrawalAfterCommit(onProgress)
		}
		if err := b.advanceOnDiskSeparation(ctx, req, handle, s.onDiskSep); err != nil {
			return false, err
		}
		sep := s.onDiskSep
		s.separation = contextSeparation{
			applied:       true,
			withheld:      sep.withheld,
			withheldPaths: sep.withheldPaths,
			retainedPaths: sep.retainedPaths,
			nodes:         sep.nodes,
			edges:         sep.edges,
		}
		if len(sep.withheldPaths) > 0 {
			b.Logger.Debug("indexer: withheld read-only context payload",
				zap.String("repo", req.RepoPrefix),
				zap.Int("context_files", len(s.plan.context)),
				zap.Int("withheld_files", len(sep.withheldPaths)),
				zap.Int("retained_files", len(sep.retainedPaths)),
				zap.Int("withheld_nodes", sep.nodes),
				zap.Int("preserved_edges", sep.kept))
		}
		s.onDiskSep = nil
		s.stage = commitStageSeparated
		stageDone()
	}

	if s.stage == commitStageSeparated {
		if b.commitStageReached != nil {
			b.commitStageReached(ctx, commitStageSeparated)
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		s.separation.record(&s.plan, &s.report)
		if err := b.writeMasks(req, s.plan, handle, &s.report); err != nil {
			return false, err
		}
		if b.needsCloneFollowup(req, &s.report) {
			if err := b.projectSparseClones(ctx, req, handle, s.plan.withdrawn, &s.report); err != nil {
				return false, fmt.Errorf("indexer: project sparse clone follow-up: %w", err)
			}
		}
		if emptyInputs != nil {
			emptyInputs.written()
			*emptyWritten = true
		}
		if err := b.declareProducers(req, handle, &s.report); err != nil {
			return false, err
		}
		if req.inputManifest != nil {
			if err := handle.WriteInputManifest(ctx, req.inputManifest.meta, req.inputManifest.entries); err != nil {
				return false, fmt.Errorf("indexer: write input manifest for generation %d: %w", generationID, err)
			}
			s.report.ManifestEntriesWritten = len(req.inputManifest.entries)
		}
		s.report.Work.mark("separate_masks_producers")
		s.stage = commitStageMetadataWritten
		stageDone()
	}

	if s.stage == commitStageMetadataWritten {
		if b.commitStageReached != nil {
			b.commitStageReached(ctx, commitStageMetadataWritten)
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if window == nil && req.checkResumedReady != nil {
			if err := req.checkResumedReady(ctx); err != nil {
				return false, err
			}
		} else if req.PrePublish != nil {
			if err := b.measurePrepublish(&s.report, func() error {
				return req.PrePublish(withBuildReadSet(ctx, s.plan.indexed, s.plan.context, s.plan.deleted), generationID)
			}); err != nil {
				return false, err
			}
		}
		s.report.Work.mark("prepublish")
		// Commit point: a background build that gives the lane up to an
		// interactive one does it before here, never during publication.
		reachBuildCommitPoint(ctx)
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if emptyInputs != nil {
			if err := emptyInputs.accept(nil); err != nil {
				return false, err
			}
		}
		if window != nil {
			if err := window.close(); err != nil {
				return false, err
			}
			s.report.Work.mark("bulk_window_close")
		}
		if err := stampBuiltGeneration(ctx, handle); err != nil {
			return false, err
		}
		markPayloadPhase(ctx, generationID, PublicationPayloadFlushed)
		var err error
		if req.initialCopyWitness != nil {
			err = b.Store.PublishPayloadGenerationWithInputWitness(ctx, generationID, time.Now().Unix(), req.initialCopyWitness)
			if errors.Is(err, store_sqlite.ErrPayloadInputChanged) {
				err = fmt.Errorf("%w: %w", store_sqlite.ErrInitialCopyAbandoned, err)
			}
		} else {
			err = b.Store.PublishPayloadGeneration(ctx, generationID, time.Now().Unix())
		}
		if err != nil {
			return false, fmt.Errorf("indexer: publish generation %d: %w", generationID, err)
		}
		s.report.Work.mark("publish")
		markPayloadPhase(ctx, generationID, PublicationPublished)
		return true, nil
	}

	return false, fmt.Errorf("indexer: unexpected commit build stage %d", s.stage)
}

func (b *SparseGenerationBuilder) resumeCommitBuildFlight(
	ctx context.Context,
	req CommitLayerRequest,
	f *commitBuildFlight,
) (int64, BuildReport, bool, error) {
	switch {
	case b == nil || b.Store == nil:
		return 0, BuildReport{}, false, errors.New("indexer: sparse generation builder needs a store")
	case b.Logger == nil:
		return 0, BuildReport{}, false, errors.New("indexer: sparse generation builder needs a logger")
	case ctx == nil:
		return 0, BuildReport{}, false, errors.New("indexer: sparse generation build needs a context")
	case req.Base == nil:
		return 0, BuildReport{}, false, errors.New("indexer: sparse generation build needs a base reader")
	case req.Identity.OwnerKind == "":
		return 0, BuildReport{}, false, errors.New("indexer: sparse generation build needs an owner kind")
	}
	if f == nil || f.abandoned.Load() || f.handle == nil || f.flight == nil {
		*req.resumeSlot = nil
		return 0, BuildReport{}, true, nil
	}

	identity := req.Identity
	attemptFrom(ctx).payload(identity, f.generationID, true)

	buildReq := BuildRequest{
		checkNeeded:       req.checkNeeded,
		checkResumedReady: req.checkResumedReady,
		resumeSlot:        req.resumeSlot,
		Identity:          identity,
		Base:              req.Base,
		RootPath:          req.RootPath,
		RepoPrefix:        req.RepoPrefix,
		WorkspaceID:       req.WorkspaceID,
		ProjectID:         req.ProjectID,
	}
	if enrichesWorkingCopy(identity) {
		buildReq.committedTypecheck = &committedTypecheckStage{CheckoutID: identity.CheckoutID}
	}

	if !b.Store.PayloadBuildFlightActive(f.generationID) {
		f.abandon(b, ctx, fmt.Errorf("indexer: suspended commit build flight %d is no longer active", f.generationID))
		*req.resumeSlot = nil
		return 0, BuildReport{}, true, nil
	}
	row, found, err := b.Store.Catalog().GetViewGeneration(ctx, f.generationID)
	if err != nil {
		if _, keep := b.canSuspendCommitFlight(ctx, err, buildReq, f.state.stage, f.ancestry); keep {
			return 0, BuildReport{}, false, err
		}
		f.abandon(b, ctx, err)
		*req.resumeSlot = nil
		return 0, BuildReport{}, false, err
	}
	if !found || row.State != store_sqlite.ViewGenerationBuilding {
		f.abandon(b, ctx, fmt.Errorf("indexer: suspended commit generation %d is no longer building", f.generationID))
		*req.resumeSlot = nil
		return 0, BuildReport{}, true, nil
	}

	started := time.Now()
	runtimeactivity.Begin(sparseGenerationBuildActivity)
	defer runtimeactivity.End(sparseGenerationBuildActivity)
	defer prewarmRepoBuildBegin(req.RepoPrefix)()
	f.state.report.Work.startPhases()

	published := false
	physicalErr := func() (runErr error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				panicErr := fmt.Errorf("indexer: resumed commit generation %d build panicked: %v", f.generationID, recovered)
				f.abandon(b, ctx, panicErr)
				*req.resumeSlot = nil
				panic(recovered)
			}
			if published {
				f.state.report.Work.finish(b.Store, f.generationID, &f.state.report)
				f.state.report.Duration += time.Since(started)
				f.flight.Complete(nil)
				*req.resumeSlot = nil
				return
			}
			if _, keep := b.canSuspendCommitFlight(ctx, runErr, buildReq, f.state.stage, f.ancestry); keep {
				return
			}
			cause := runErr
			if cause == nil {
				cause = fmt.Errorf("indexer: resumed commit generation %d exited before publication", f.generationID)
			}
			f.abandon(b, ctx, cause)
			*req.resumeSlot = nil
		}()
		var err error
		published, err = b.runPostPassStages(ctx, buildReq, f.generationID, f.handle, nil, nil, nil, func() {
			f.progressSeq++
		}, &f.state)
		return err
	}()
	return f.generationID, f.state.report, false, physicalErr
}
