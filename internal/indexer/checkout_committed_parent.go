package indexer

import (
	"context"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A new checkout may reuse one complete committed delta above its dedicated
// base. Never consider a child of such a delta: repeated worktree creation
// must not grow the persisted ancestry. The small search budget also bounds
// Git subprocesses on the admission path.
//
// A borrowed parent is retained by its child's catalog ancestry, even if the
// originating checkout moves or is removed. This is intentional: dropping it
// would invalidate a still-routed child. The pin registry names the dedicated
// anchor, so its release recomposes borrowers onto the current primary. Once
// borrowers move/release/close and their superseded child generations retire,
// the catalog reference guard permits the borrowed parent to retire too.
const maxCommittedParentDiffs = 8

// A borrowed plan that truncates falls back to the primary. Retrying the
// speculative parent first would discard the primary's suspended flight or
// consume its WAL adoption permission before reaching that fallback again.
// This only steers selection; the normal resume and publication guards apply.
func (c *CheckoutCoordinator) pendingPrimaryCommit(primary primaryBase, targetTree string) bool {
	if c.declinedParentTree == targetTree {
		return true
	}
	if c.suspendedDeadline.Load() == 0 && c.walRetryCommitGen == 0 {
		return false
	}
	key := generationIdentityKey(c.commitIdentity(primary, targetTree))
	if c.walRetryCommitKey == key {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.suspendedCommit
	return f != nil && f.base == primary && f.key == key
}

// Borrowing a sibling's branch is a startup optimization, not a reason to
// keep undoing that branch after this checkout switches back to main. Only
// reconsider borrowed parents when this checkout's own committed tree moves;
// the existing dedicated-base pins keep their retention policy unchanged.
func (c *CheckoutCoordinator) preferPrimaryAfterCommitMove(
	ctx context.Context, primary, parent primaryBase, route store_sqlite.CheckoutRoute, targetTree string,
) (bool, int) {
	if parent.pinAnchor <= 0 {
		return false, -1
	}
	row, found, err := c.catalog.GetViewGeneration(ctx, route.CommitGenerationID)
	if err != nil || !found || row.TreeOID == targetTree {
		return false, -1
	}
	if primary.treeOID == targetTree || c.pendingPrimaryCommit(primary, targetTree) {
		return true, -1
	}
	direct, err := diffTreeChanges(ctx, c.root, primary.treeOID, targetTree)
	if err != nil {
		return false, -1
	}
	borrowed, err := diffTreeChanges(ctx, c.root, parent.treeOID, targetTree)
	return err == nil && len(direct) <= len(borrowed), len(direct)
}

// chooseCommittedParent substitutes a substantially closer immutable tree for
// a fresh checkout's physical build base. The returned release keeps its whole
// ancestry leased until the caller has published and routed the child.
// Every refusal keeps the ordinary primary-based build available.
func (c *CheckoutCoordinator) chooseCommittedParent(
	ctx context.Context, base primaryBase, targetTree string,
) (primaryBase, func(), bool) {
	parent, release, _, ok := c.chooseCommittedParentWithBudget(ctx, base, targetTree)
	return parent, release, ok
}

func (c *CheckoutCoordinator) chooseCommittedParentWithBudget(
	ctx context.Context, base primaryBase, targetTree string,
) (primaryBase, func(), int, bool) {
	if base.pinned || base.generationID <= 0 || !validGitOID(base.treeOID) || !validGitOID(targetTree) || base.treeOID == targetTree ||
		c.releaseRequestedBasePin() == base.generationID || c.pendingPrimaryCommit(base, targetTree) {
		return base, nil, -1, false
	}
	identity := c.commitIdentity(base, targetTree)
	// Preserve exact own-checkout adoption even when its row is older than
	// the bounded shared scan. This is metadata only: storedCommit can evict
	// cache entries, which requires build admission the caller has not taken.
	own, err := c.catalog.FindReusableViewGenerations(ctx, commitGenerationLookup(identity), maxStoredCommitLayerCandidates)
	if err != nil {
		return base, nil, -1, false
	}
	if _, ok := selectReusableCommitGeneration(own, generationIdentityKey(identity)); ok {
		return base, nil, -1, false
	}
	rows, err := c.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
		GraphID: base.graphID, OwnerKind: checkoutLayerOwnerKind,
		States: []store_sqlite.ViewGenerationState{store_sqlite.ViewGenerationReady, store_sqlite.ViewGenerationSuperseded},
		Limit:  maxSharedCommitLayerCandidates,
	})
	if err != nil {
		return base, nil, -1, false
	}
	candidates := make([]store_sqlite.ViewGeneration, 0, maxCommittedParentDiffs)
	for _, row := range rows {
		if row.GenerationKind != CommitLayerGenerationKind || !servableGeneration(row.State) {
			continue
		}
		if sameCommitLayerInputs(row, identity) {
			// Exact sharing is cheaper than any new build, including one over
			// a closer parent. Keep its established adoption path unchanged.
			return base, nil, -1, false
		}
		probe := c.commitIdentity(base, row.TreeOID)
		if row.CheckoutID != "" && validGitOID(row.TreeOID) && sameCommitLayerInputs(row, probe) && len(candidates) < maxCommittedParentDiffs {
			candidates = append(candidates, row)
		}
	}
	if len(candidates) == 0 {
		return base, nil, -1, false
	}
	primaryChanges, err := diffTreeChanges(ctx, c.root, base.treeOID, targetTree)
	if err != nil || len(primaryChanges) < 16 {
		return base, nil, -1, false
	}
	// A candidate must remove more than half the changed paths. Small wins
	// do not justify another layer in every subsequent graph read.
	bestChanges := (len(primaryChanges) + 1) / 2
	selected := base
	var release func()
	for _, row := range candidates {
		changes, err := diffTreeChanges(ctx, c.root, row.TreeOID, targetTree)
		if err != nil || len(changes) >= bestChanges {
			continue
		}
		parent, view, ok := c.openCommittedParent(ctx, base.graphID, row)
		if !ok {
			continue
		}
		if release != nil {
			release()
		}
		selected, release, bestChanges = parent, view.Close, len(changes)
	}
	if release == nil {
		return base, nil, -1, false
	}
	return selected, release, len(primaryChanges), true
}

// openCommittedParent is the common admission rule for selection, persisted
// pins and publication revalidation. It proves the physical parent's input
// identity and its direct dedicated anchor before acquiring the ancestry lease.
// Unknown producer state is a refusal; the materializer's compatibility default
// for legacy missing rows is not evidence that this parent can be extended.
func (c *CheckoutCoordinator) openCommittedParent(
	ctx context.Context, graphID string, row store_sqlite.ViewGeneration,
) (primaryBase, *graphview.RepoView, bool) {
	var empty primaryBase
	if !servableGeneration(row.State) || row.OwnerKind != checkoutLayerOwnerKind ||
		row.GraphID != graphID || row.GenerationKind != CommitLayerGenerationKind ||
		row.CheckoutID == "" || row.BaseGenerationID <= 0 || !validGitOID(row.TreeOID) {
		return empty, nil, false
	}
	released := c.releaseRequestedBasePin()
	if released == row.GenerationID || released == row.BaseGenerationID {
		return empty, nil, false
	}
	anchor, found, err := c.catalog.GetViewGeneration(ctx, row.BaseGenerationID)
	if err != nil || !found || !servableGeneration(anchor.State) ||
		anchor.GraphID != graphID || anchor.OwnerKind != checkoutLayerOwnerKind ||
		anchor.GenerationKind != DedicatedBaseGenerationKind || !validGitOID(anchor.TreeOID) {
		return empty, nil, false
	}
	base := primaryBase{graphID: graphID, generationID: anchor.GenerationID, treeOID: anchor.TreeOID}
	if !sameCommitLayerInputs(row, c.commitIdentity(base, row.TreeOID)) {
		return empty, nil, false
	}
	view, err := c.baseViewMaterializer().MaterializeRefView(ctx, graphID, row.GenerationID)
	if err != nil {
		return empty, nil, false
	}
	// Leave room for the child within the existing read-side depth bound.
	if view.ComposesBaseCorpus() || len(view.Generations()) >= graphview.MaxGenerationAncestryDepth {
		view.Close()
		return empty, nil, false
	}
	var parentSemantic, anchorSemantic store_sqlite.ProducerState
	for _, source := range view.GenerationSources() {
		states, err := source.Handle.ProducerStates()
		if err != nil || !completeCommittedParentProducers(states) {
			view.Close()
			return empty, nil, false
		}
		for _, state := range states {
			if state.Producer != string(graphview.CapSemantic) {
				continue
			}
			if source.Handle.ViewGeneration() == row.GenerationID {
				parentSemantic = state.State
			} else if source.Handle.ViewGeneration() == anchor.GenerationID {
				anchorSemantic = state.State
			}
		}
	}
	// Do not replace a usable compiler baseline with an interrupted pass.
	// Equal non-complete states remain eligible: without a semantic manager
	// both generations honestly declare the same structural-only capability.
	if parentSemantic != store_sqlite.ProducerStateComplete && parentSemantic != anchorSemantic {
		view.Close()
		return empty, nil, false
	}
	return primaryBase{
		graphID: graphID, generationID: row.GenerationID, treeOID: row.TreeOID,
		pinned: true, pinAnchor: anchor.GenerationID, pinAnchorTreeOID: anchor.TreeOID,
	}, view, true
}

func (c *CheckoutCoordinator) completeCommittedLayer(ctx context.Context, generationID int64) bool {
	if ctx.Err() != nil {
		return false
	}
	readStates := c.committedLayerProducers
	if readStates == nil {
		readStates = func(id int64) ([]store_sqlite.ProducerCompleteness, error) {
			return c.store.AtGeneration(id).ProducerStates()
		}
	}
	states, err := readStates(generationID)
	if err != nil {
		// A transient producer-state read failure is a reuse miss, not a failed
		// cycle: the build below produces the same payload without backoff.
		c.logger.Debug("checkout coordinator: committed layer completeness check failed",
			zap.String("checkout", c.checkoutID),
			zap.Int64("generation", generationID),
			zap.Error(err))
		return false
	}
	return completeCommittedParentProducers(states)
}

// completeCommittedParentProducers reports whether a layer with these producer
// rows may be reused or built over. A layer marked only because its tree lacks
// an extended config qualifies: refusing it would rebuild the same layer, with
// the same mark, on every cycle.
func completeCommittedParentProducers(states []store_sqlite.ProducerCompleteness) bool {
	local, incoming := false, false
	for _, state := range states {
		switch state.Producer {
		case string(graphview.CapResolutionLocal):
			local = wholeForItsTree(state)
		case string(graphview.CapIncomingEdges):
			incoming = wholeForItsTree(state)
		}
	}
	return local && incoming
}

func (base primaryBase) retirementAnchor() int64 {
	if base.pinAnchor > 0 {
		return base.pinAnchor
	}
	return base.generationID
}

func commitGenerationLookup(identity GenerationIdentity) store_sqlite.ViewGeneration {
	return store_sqlite.ViewGeneration{
		OwnerKind: identity.OwnerKind, GraphID: identity.GraphID,
		LayerID: identity.LayerID, CheckoutID: identity.CheckoutID,
		GenerationKind: identity.GenerationKind, BaseGenerationID: identity.BaseGenerationID,
		LowerViewFingerprint: identity.LowerViewFingerprint, TreeOID: identity.TreeOID,
		ProvenanceCommitOID: identity.ProvenanceCommitOID, ConfigHash: identity.ConfigHash,
		ExtractorVersions: identity.ExtractorVersions, ResolverVersion: identity.ResolverVersion,
		DependencyRevision: identity.DependencyRevision,
	}
}
