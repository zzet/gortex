package indexer

import (
	"context"
	"slices"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// A checkout may reuse one complete committed delta above its dedicated base:
// another checkout's when it is new, usually its own at its next commit. Never
// consider a child of such a delta: neither repeated worktree creation nor a
// long branch may grow the persisted ancestry. The small search budget also bounds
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

// minCommittedParentChanges is how far a target has to be from its dedicated
// base before a layer in between is worth one more step in every graph read.
const minCommittedParentChanges = 16

// closeCommittedParent reports whether a layer `parent` paths away from a
// target is worth building over when the dedicated base is `direct` paths away:
// it has to remove more than half of the changed paths. A new choice and a kept
// one use the same rule, so a parent a branch has moved away from is given up
// at the commit where it would no longer be chosen.
func closeCommittedParent(parent, direct int) bool {
	return direct >= minCommittedParentChanges && parent < (direct+1)/2
}

// Why a committed layer was not built over. They reach the log and the build
// attempt records, so they are fixed tokens.
const (
	parentRefusedInputs     = "inputs_changed"
	parentRefusedShape      = "not_a_direct_commit_layer"
	parentRefusedReleased   = "release_requested"
	parentRefusedAnchor     = "base_unavailable"
	parentRefusedUnreadable = "unreadable"
	parentRefusedDepth      = "depth_limit"
	parentRefusedIncomplete = "incomplete"
	parentRefusedSemantic   = "semantic_incomplete"
	parentRefusedClosure    = "closure_truncated"
)

// commitBaseChoice is what one cycle builds its commit layer over.
type commitBaseChoice struct {
	base primaryBase
	// fallback replaces base when the closure over a committed parent would be
	// cut short. A dedicated base accepts a truncated closure and records it.
	fallback primaryBase
	// anchorChanges counts the paths the target differs by from the dedicated
	// base beneath a committed parent, -1 when that was not counted here.
	anchorChanges int
	// release ends the lease on a newly chosen parent's ancestry.
	release func()
}

func (choice *commitBaseChoice) close() {
	if choice.release != nil {
		choice.release()
		choice.release = nil
	}
}

// chooseCommitBase picks the base for one cycle's commit layer. routed is what
// pinRoutedBase resolved: the family's primary, or the base or committed parent
// the routed layer stands on.
//
// A choice is made only for a checkout without a commit layer or one whose own
// committed tree moved. Everything else keeps its base, so an advance of the
// primary, or a poll, never rebuilds a checkout to improve its ancestry.
func (c *CheckoutCoordinator) chooseCommitBase(
	ctx context.Context, primary, routed primaryBase, route store_sqlite.CheckoutRoute, targetTree string,
) commitBaseChoice {
	stay := commitBaseChoice{base: routed, fallback: primary, anchorChanges: -1}
	search := committedParentSearch{anchor: primary, targetTree: targetTree}
	if route.CommitGenerationID > 0 {
		row, found, err := c.catalog.GetViewGeneration(ctx, route.CommitGenerationID)
		if err != nil || found && row.TreeOID == targetTree {
			return stay
		}
		if found {
			search.leaving = row
		}
	}
	switch {
	case routed.pinAnchor > 0:
		// Borrowing a branch is not a reason to keep undoing it after this
		// checkout switches back to main.
		if primary.treeOID == targetTree || c.pendingPrimaryCommit(primary, targetTree) {
			return commitBaseChoice{base: primary, fallback: primary, anchorChanges: -1}
		}
		search.held = routed
	case routed.pinned:
		// A replaced dedicated base keeps its retention policy: the choice is
		// made among the layers standing on it, unless the branch has caught up
		// with the base that replaced it.
		search.anchor, search.current = routed, primary
	}
	return c.searchCommitBase(ctx, search)
}

// committedParentSearch is one search for a layer to build targetTree over.
type committedParentSearch struct {
	// anchor is the dedicated base a new parent has to stand on, and the
	// answer when no parent is worth it.
	anchor primaryBase
	// held is the committed parent the routed layer stands on, if any.
	held primaryBase
	// leaving is the commit layer the checkout's tree has just moved off: the
	// usual parent of its next commit.
	leaving store_sqlite.ViewGeneration
	// current is the family's current base when anchor is one it has replaced.
	current    primaryBase
	targetTree string
}

// chooseCommittedParent substitutes a substantially closer immutable tree for a
// checkout's dedicated build base. The returned release keeps its whole
// ancestry leased until the caller has published and routed the child. Every
// refusal keeps the ordinary build over the dedicated base available.
func (c *CheckoutCoordinator) chooseCommittedParent(
	ctx context.Context, base primaryBase, targetTree string,
) (primaryBase, func(), bool) {
	choice := c.searchCommitBase(ctx, committedParentSearch{anchor: base, targetTree: targetTree})
	return choice.base, choice.release, choice.release != nil
}

// searchCommitBase decides in this order: a layer that already describes the
// target, whatever it was built over; the parent a parked build of the target
// stands on; the family's current base, once a checkout on a replaced one has
// caught up with it; the parent the checkout already holds, while it is close
// enough; the closest other layer; the dedicated base.
func (c *CheckoutCoordinator) searchCommitBase(ctx context.Context, search committedParentSearch) commitBaseChoice {
	anchor, held, targetTree := search.anchor, search.held, search.targetTree
	direct := commitBaseChoice{base: anchor, fallback: anchor, anchorChanges: -1}
	keep := func(changes int) commitBaseChoice {
		choice := commitBaseChoice{base: held, fallback: anchor, anchorChanges: -1}
		if held.pinAnchorTreeOID == anchor.treeOID {
			choice.anchorChanges = changes
		}
		return choice
	}
	// An unanswerable question keeps what the checkout has.
	undecided := direct
	if held.pinAnchor > 0 {
		undecided = keep(-1)
	}
	if anchor.pinAnchor > 0 || anchor.generationID <= 0 || !validGitOID(anchor.treeOID) || !validGitOID(targetTree) ||
		anchor.treeOID == targetTree || c.releaseRequestedBasePin() == anchor.generationID ||
		c.pendingPrimaryCommit(anchor, targetTree) {
		return direct
	}
	identity := c.commitIdentity(anchor, targetTree)
	// Preserve exact own-checkout adoption even when its row is older than
	// the bounded shared scan. This is metadata only: storedCommit can evict
	// cache entries, which requires build admission the caller has not taken.
	own, err := c.catalog.FindReusableViewGenerations(ctx, commitGenerationLookup(identity), maxStoredCommitLayerCandidates)
	if err != nil {
		return undecided
	}
	if _, ok := selectReusableCommitGeneration(own, generationIdentityKey(identity)); ok {
		return direct
	}
	rows, err := c.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
		GraphID: anchor.graphID, OwnerKind: checkoutLayerOwnerKind,
		States: []store_sqlite.ViewGenerationState{store_sqlite.ViewGenerationReady, store_sqlite.ViewGenerationSuperseded},
		Limit:  maxSharedCommitLayerCandidates,
	})
	if err != nil {
		return undecided
	}
	if search.leaving.GenerationID > 0 {
		// The likeliest parent goes first, so the difference budget below
		// cannot be spent on a busy family's newer layers.
		rows = slices.DeleteFunc(rows, func(row store_sqlite.ViewGeneration) bool {
			return row.GenerationID == search.leaving.GenerationID
		})
		rows = slices.Insert(rows, 0, search.leaving)
	}
	var candidates, built []store_sqlite.ViewGeneration
	for _, row := range rows {
		if row.GenerationKind != CommitLayerGenerationKind || !servableGeneration(row.State) {
			continue
		}
		if sameCommitLayerInputs(row, identity) {
			// Exact sharing is cheaper than any new build, including one over
			// a closer parent. Keep its established adoption path unchanged.
			return direct
		}
		if row.TreeOID == targetTree && row.BaseGenerationID != anchor.generationID {
			built = append(built, row)
			continue
		}
		switch {
		case row.CheckoutID == "" || !validGitOID(row.TreeOID):
		case sameCommitLayerInputs(row, c.commitIdentity(anchor, row.TreeOID)):
			candidates = append(candidates, row)
		case row.GenerationID != search.leaving.GenerationID || row.BaseGenerationID == held.generationID:
		case row.BaseGenerationID != anchor.generationID:
			c.noteParentRefused(ctx, row, parentRefusedAnchor)
		default:
			c.noteParentRefused(ctx, row, parentRefusedInputs)
		}
	}
	if choice, ok := c.builtOverParent(ctx, search, built); ok {
		return choice
	}
	if choice, ok := c.pendingOverParent(ctx, search, candidates); ok {
		return choice
	}

	if len(candidates) == 0 && held.pinAnchor <= 0 && search.current.generationID <= 0 {
		return direct
	}
	directChanges, err := diffTreeChanges(ctx, c.root, anchor.treeOID, targetTree)
	if err != nil {
		return undecided
	}
	if c.currentBaseIsCloser(ctx, search, len(directChanges)) {
		return c.searchCommitBase(ctx, committedParentSearch{anchor: search.current, targetTree: targetTree})
	}
	if held.pinAnchor > 0 {
		heldChanges, err := diffTreeChanges(ctx, c.root, held.treeOID, targetTree)
		if err != nil || closeCommittedParent(len(heldChanges), len(directChanges)) {
			return keep(len(directChanges))
		}
	}
	if len(directChanges) < minCommittedParentChanges {
		return direct
	}
	best := direct
	bestChanges := len(directChanges)
	for _, row := range candidates[:min(len(candidates), maxCommittedParentDiffs)] {
		changes, err := diffTreeChanges(ctx, c.root, row.TreeOID, targetTree)
		if err != nil || len(changes) >= bestChanges || !closeCommittedParent(len(changes), len(directChanges)) {
			continue
		}
		parent, view, refused := c.admitCommittedParent(ctx, anchor.graphID, row)
		if refused != "" {
			c.noteParentRefused(ctx, row, refused,
				zap.Int("changed_paths", len(changes)), zap.Int("base_changed_paths", len(directChanges)))
			continue
		}
		best.close()
		best = commitBaseChoice{base: parent, fallback: anchor, anchorChanges: len(directChanges), release: view.Close}
		bestChanges = len(changes)
	}
	if best.release != nil {
		c.logger.Info("checkout coordinator: commit layer builds over a closer committed layer",
			zap.String("checkout", c.checkoutID),
			zap.Int64("parent_generation", best.base.generationID),
			zap.Int64("base_generation", anchor.generationID),
			zap.Int("changed_paths", bestChanges),
			zap.Int("base_changed_paths", len(directChanges)))
	}
	return best
}

// currentBaseIsCloser reports whether a checkout on a replaced base builds its
// next commit over the base that replaced it. A branch that has merged or been
// rebased onto the new main differs from the old base by everything main gained,
// so staying makes every later commit pay for changes that are not its own, and
// keeps the old base stored.
//
// The checkout's own last layer still wins while it is much closer, and a current
// base without the type checker's rows never replaces one that has them.
func (c *CheckoutCoordinator) currentBaseIsCloser(ctx context.Context, search committedParentSearch, anchorChanges int) bool {
	if search.current.generationID <= 0 || !validGitOID(search.current.treeOID) ||
		c.typeCheckedLayer(search.anchor.generationID) && !c.typeCheckedLayer(search.current.generationID) {
		return false
	}
	current, err := diffTreeChanges(ctx, c.root, search.current.treeOID, search.targetTree)
	if err != nil || len(current) > anchorChanges {
		return false
	}
	if search.leaving.BaseGenerationID == search.anchor.generationID && validGitOID(search.leaving.TreeOID) {
		own, err := diffTreeChanges(ctx, c.root, search.leaving.TreeOID, search.targetTree)
		if err != nil || closeCommittedParent(len(own), len(current)) {
			return false
		}
	}
	c.logger.Info("checkout coordinator: commit layer leaves a replaced base",
		zap.String("checkout", c.checkoutID),
		zap.Int64("replaced_base", search.anchor.generationID),
		zap.Int64("current_base", search.current.generationID),
		zap.Int("replaced_changed_paths", anchorChanges),
		zap.Int("current_changed_paths", len(current)))
	return true
}

func (c *CheckoutCoordinator) typeCheckedLayer(generationID int64) bool {
	states, err := c.store.AtGeneration(generationID).ProducerStates()
	return err == nil && typeChecked(states)
}

// typeChecked reports whether a generation carries the type checker's rows for
// every Go file in it.
func typeChecked(states []store_sqlite.ProducerCompleteness) bool {
	return slices.ContainsFunc(states, func(state store_sqlite.ProducerCompleteness) bool {
		return state.Producer == string(graphview.CapSemantic) && state.State == store_sqlite.ProducerStateComplete
	})
}

// builtOverParent finds a complete layer that already describes the target over
// a committed parent. Without it, returning to an earlier commit of a branch
// would index it again: its layer is filed under the parent it was built over,
// not under the dedicated base.
func (c *CheckoutCoordinator) builtOverParent(
	ctx context.Context, search committedParentSearch, built []store_sqlite.ViewGeneration,
) (commitBaseChoice, bool) {
	for _, row := range built[:min(len(built), maxCommittedParentDiffs)] {
		if search.held.pinAnchor > 0 && row.BaseGenerationID == search.held.pinAnchor {
			// The layer stands directly on the replaced base beneath the held
			// parent, or is that parent. The checkout stays on that base.
			if base, ok, err := c.validatedPinnedCommitBaseFor(ctx, search.anchor, row.GenerationID); err == nil && ok {
				return commitBaseChoice{base: base, fallback: search.anchor, anchorChanges: -1}, true
			}
			continue
		}
		parentRow, found, err := c.catalog.GetViewGeneration(ctx, row.BaseGenerationID)
		if err != nil || !found || !sameCommitLayerInputs(row, c.commitIdentity(rowAsBase(parentRow), row.TreeOID)) ||
			!c.completeCommittedLayer(ctx, row.GenerationID) {
			continue
		}
		if choice, ok := c.overParent(ctx, search, parentRow); ok {
			return choice, true
		}
	}
	return commitBaseChoice{}, false
}

// pendingOverParent keeps the parent of a build of this target that was
// interrupted. Choosing again would give up its progress whenever another
// checkout published a closer layer in the meantime.
func (c *CheckoutCoordinator) pendingOverParent(
	ctx context.Context, search committedParentSearch, candidates []store_sqlite.ViewGeneration,
) (commitBaseChoice, bool) {
	if c.suspendedDeadline.Load() == 0 && c.walRetryCommitGen == 0 {
		return commitBaseChoice{}, false
	}
	if search.held.pinAnchor > 0 && c.pendingCommit(search.held, search.targetTree) {
		return commitBaseChoice{base: search.held, fallback: search.anchor, anchorChanges: -1}, true
	}
	for _, row := range candidates {
		if c.pendingCommit(rowAsBase(row), search.targetTree) {
			return c.overParent(ctx, search, row)
		}
	}
	return commitBaseChoice{}, false
}

// overParent opens one layer as the parent, provided it stands on a dedicated
// base this search may use.
func (c *CheckoutCoordinator) overParent(
	ctx context.Context, search committedParentSearch, row store_sqlite.ViewGeneration,
) (commitBaseChoice, bool) {
	parent, view, refused := c.admitCommittedParent(ctx, search.anchor.graphID, row)
	if refused != "" {
		return commitBaseChoice{}, false
	}
	if parent.pinAnchor != search.anchor.generationID && parent != search.held {
		view.Close()
		return commitBaseChoice{}, false
	}
	return commitBaseChoice{base: parent, fallback: search.anchor, anchorChanges: -1, release: view.Close}, true
}

// rowAsBase names a stored generation the way commitIdentity reads a base.
func rowAsBase(row store_sqlite.ViewGeneration) primaryBase {
	return primaryBase{graphID: row.GraphID, generationID: row.GenerationID, treeOID: row.TreeOID}
}

// pendingCommit reports whether this coordinator can still resume or adopt an
// unpublished build of targetTree over base.
func (c *CheckoutCoordinator) pendingCommit(base primaryBase, targetTree string) bool {
	key := generationIdentityKey(c.commitIdentity(base, targetTree))
	if c.walRetryCommitGen != 0 && c.walRetryCommitKey == key {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.suspendedCommit != nil && c.suspendedCommit.key == key
}

// noteParentRefused reports a layer the commit could have been built over, were
// it not for reason.
func (c *CheckoutCoordinator) noteParentRefused(
	ctx context.Context, row store_sqlite.ViewGeneration, reason string, fields ...zap.Field,
) {
	attemptFrom(ctx).parentRefused(row.GenerationID, reason)
	c.logger.Info("checkout coordinator: committed layer not used as a build base", append([]zap.Field{
		zap.String("checkout", c.checkoutID),
		zap.Int64("parent_generation", row.GenerationID),
		zap.String("reason", reason),
	}, fields...)...)
}

// openCommittedParent is admitCommittedParent for callers that need no reason.
func (c *CheckoutCoordinator) openCommittedParent(
	ctx context.Context, graphID string, row store_sqlite.ViewGeneration,
) (primaryBase, *graphview.RepoView, bool) {
	parent, view, refused := c.admitCommittedParent(ctx, graphID, row)
	return parent, view, refused == ""
}

// admitCommittedParent is the common admission rule for selection, persisted
// pins and publication revalidation. It proves the physical parent's input
// identity and its direct dedicated anchor before acquiring the ancestry lease.
// Unknown producer state is a refusal; the materializer's compatibility default
// for legacy missing rows is not evidence that this parent can be extended.
// The last result names the refusal and is empty for an admitted parent.
func (c *CheckoutCoordinator) admitCommittedParent(
	ctx context.Context, graphID string, row store_sqlite.ViewGeneration,
) (primaryBase, *graphview.RepoView, string) {
	var empty primaryBase
	if !servableGeneration(row.State) || row.OwnerKind != checkoutLayerOwnerKind ||
		row.GraphID != graphID || row.GenerationKind != CommitLayerGenerationKind ||
		row.CheckoutID == "" || row.BaseGenerationID <= 0 || !validGitOID(row.TreeOID) {
		return empty, nil, parentRefusedShape
	}
	released := c.releaseRequestedBasePin()
	if released == row.GenerationID || released == row.BaseGenerationID {
		return empty, nil, parentRefusedReleased
	}
	anchor, found, err := c.catalog.GetViewGeneration(ctx, row.BaseGenerationID)
	if err != nil || !found || !servableGeneration(anchor.State) ||
		anchor.GraphID != graphID || anchor.OwnerKind != checkoutLayerOwnerKind ||
		anchor.GenerationKind != DedicatedBaseGenerationKind || !validGitOID(anchor.TreeOID) {
		return empty, nil, parentRefusedAnchor
	}
	if !sameCommitLayerInputs(row, c.commitIdentity(rowAsBase(anchor), row.TreeOID)) {
		return empty, nil, parentRefusedInputs
	}
	view, err := c.baseViewMaterializer().MaterializeRefView(ctx, graphID, row.GenerationID)
	if err != nil {
		return empty, nil, parentRefusedUnreadable
	}
	// Leave room for the child within the existing read-side depth bound.
	if view.ComposesBaseCorpus() || len(view.Generations()) >= graphview.MaxGenerationAncestryDepth {
		view.Close()
		return empty, nil, parentRefusedDepth
	}
	var parentSemantic, anchorSemantic store_sqlite.ProducerState
	for _, source := range view.GenerationSources() {
		states, err := source.Handle.ProducerStates()
		if err != nil {
			view.Close()
			return empty, nil, parentRefusedUnreadable
		}
		if !completeCommittedParentProducers(states) {
			view.Close()
			return empty, nil, parentRefusedIncomplete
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
		return empty, nil, parentRefusedSemantic
	}
	return primaryBase{
		graphID: graphID, generationID: row.GenerationID, treeOID: row.TreeOID,
		pinned: true, pinAnchor: anchor.GenerationID, pinAnchorTreeOID: anchor.TreeOID,
	}, view, ""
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
	if typecheckRepairFrom(ctx) != nil && !typeChecked(states) {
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
