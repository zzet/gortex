package indexer

import (
	"context"
	"fmt"
	"slices"
	"sync"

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

// changesGoModules reports whether a commit changes which Go modules its files
// see. Its build reads every file that imports a moved module again, which is
// most of what a layer in between would have saved, and calls can then be
// linked differently than over the dedicated base.
func changesGoModules(changes []LayerPathChange) bool {
	return slices.ContainsFunc(changes, func(change LayerPathChange) bool {
		return goModuleManifestPath(change.Path)
	})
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
	parentRefusedGoModules  = "go_modules_changed"
	parentRefusedConfig     = graphview.ReasonExtendedConfigMissing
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
	search := committedParentSearch{primary: primary, anchor: primary, targetTree: targetTree}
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
		search.held = routed
		// The held parent may itself stand on a replaced base. The checkout is on
		// that base too then, and leaves it by the same rule.
		replaced, ok, err := c.validatedPinnedCommitBaseFor(ctx, primary, routed.generationID)
		if err != nil {
			return stay
		}
		if ok {
			search.anchor = replaced
			search.mayLeave = c.answersNoLess(ctx, primary, replaced, targetTree)
		}
	case routed.pinned:
		// A replaced dedicated base keeps its retention policy: the choice is
		// made among the layers standing on it, unless the branch has caught up
		// with the base that replaced it.
		search.anchor = routed
		search.mayLeave = c.answersNoLess(ctx, primary, routed, targetTree)
	}
	return c.searchCommitBase(ctx, search)
}

// committedParentSearch is one search for a layer to build targetTree over.
type committedParentSearch struct {
	// primary is the family's current base.
	primary primaryBase
	// anchor is the dedicated base a new parent has to stand on, and the
	// answer when no parent is worth it: primary, or the replaced base the
	// checkout is pinned to.
	anchor primaryBase
	// mayLeave says that anchor is a replaced base and primary answers no less.
	mayLeave bool
	// held is the committed parent the routed layer stands on, if any.
	held primaryBase
	// leaving is the commit layer the checkout's tree has just moved off: the
	// usual parent of its next commit.
	leaving    store_sqlite.ViewGeneration
	targetTree string
}

// chooseCommittedParent substitutes a substantially closer immutable tree for a
// checkout's dedicated build base. The returned release keeps its whole
// ancestry leased until the caller has published and routed the child. Every
// refusal keeps the ordinary build over the dedicated base available.
func (c *CheckoutCoordinator) chooseCommittedParent(
	ctx context.Context, base primaryBase, targetTree string,
) (primaryBase, func(), bool) {
	choice := c.searchCommitBase(ctx, committedParentSearch{primary: base, anchor: base, targetTree: targetTree})
	return choice.base, choice.release, choice.release != nil
}

// searchCommitBase decides in this order: a whole layer that already describes
// the target, whatever it was built over; the parent a parked build of the
// target stands on; the family's current base, once a checkout on a replaced one
// has caught up with it; the parent the checkout already holds, while it is close
// enough; the closest other layer; the dedicated base. Neither parent may
// differ from the target in its Go modules (changesGoModules). Over that base an
// incomplete layer of the target is adopted too, so nothing builds it twice,
// but only after everything that could give a whole one.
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
	// Borrowing a branch is not a reason to keep undoing it after this checkout
	// switches back to main: that is the anchor's own tree.
	if anchor.pinAnchor > 0 || anchor.generationID <= 0 || !validGitOID(anchor.treeOID) || !validGitOID(targetTree) ||
		anchor.treeOID == targetTree || c.releaseRequestedBasePin() == anchor.generationID {
		return direct
	}
	lacksConfig := sync.OnceValues(func() (bool, error) { return treeLacksExtendedConfig(ctx, c.root, targetTree) })
	dedicated := []int64{anchor.generationID, held.pinAnchor}
	if search.mayLeave {
		dedicated = append(dedicated, search.primary.generationID)
	}
	left, err := c.leftBases(ctx, search.primary, targetTree)
	if err != nil {
		return undecided
	}
	base, ok, err := c.exactCommitLayer(ctx, search.primary, targetTree, lacksConfig, append(dedicated, left...)...)
	if err != nil {
		return undecided
	}
	if ok {
		return commitBaseChoice{base: base, fallback: anchor, anchorChanges: -1}
	}
	if c.pendingPrimaryCommit(anchor, targetTree) {
		return direct
	}
	if choice, ok := c.pendingOverParent(ctx, search); ok {
		return choice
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
	var candidates []store_sqlite.ViewGeneration
	for _, row := range rows {
		if row.GenerationKind != CommitLayerGenerationKind || !servableGeneration(row.State) {
			continue
		}
		switch {
		case row.CheckoutID == "" || !validGitOID(row.TreeOID) || row.TreeOID == targetTree:
		case sameCommitLayerInputs(row, c.commitIdentity(anchor, row.TreeOID)):
			candidates = append(candidates, row)
		case row.GenerationID != search.leaving.GenerationID || row.BaseGenerationID == held.generationID:
		case row.BaseGenerationID != anchor.generationID:
			c.noteParentRefused(ctx, row.GenerationID, parentRefusedAnchor)
		default:
			c.noteParentRefused(ctx, row.GenerationID, parentRefusedInputs)
		}
	}
	if len(candidates) == 0 && held.pinAnchor <= 0 && anchor.generationID == search.primary.generationID {
		return direct
	}
	directChanges, err := diffTreeChanges(ctx, c.root, anchor.treeOID, targetTree)
	if err != nil {
		return undecided
	}
	if c.currentBaseIsCloser(ctx, search, len(directChanges)) {
		return c.searchCommitBase(ctx, committedParentSearch{primary: search.primary, anchor: search.primary, targetTree: targetTree})
	}
	overAnchor, err := c.completenessOver(ctx, anchor.generationID)
	if err != nil {
		return undecided
	}
	// outlived reports whether a layer over a parent would keep a mark for a
	// missing config that the target no longer deserves.
	outlived := func(parent int64) (bool, error) {
		overParent, err := c.completenessOver(ctx, parent)
		if err != nil {
			return false, err
		}
		return overParent.keepsOutlivedMark(overAnchor, lacksConfig)
	}
	if held.pinAnchor > 0 {
		heldChanges, err := diffTreeChanges(ctx, c.root, held.treeOID, targetTree)
		switch {
		case ctx.Err() != nil:
			return undecided
		case err != nil:
			// Git no longer has the parent's tree, for example after an amend and
			// a prune. A build over it would fail on the same difference in every
			// cycle, and the one from the base has just worked.
			c.noteParentRefused(ctx, held.generationID, parentRefusedUnreadable,
				zap.Int("base_changed_paths", len(directChanges)), zap.Error(err))
		case !closeCommittedParent(len(heldChanges), len(directChanges)):
		case changesGoModules(heldChanges):
			c.noteParentRefused(ctx, held.generationID, parentRefusedGoModules,
				zap.Int("changed_paths", len(heldChanges)), zap.Int("base_changed_paths", len(directChanges)))
		default:
			if marked, err := outlived(held.generationID); err != nil || !marked {
				return keep(len(directChanges))
			}
			c.noteParentRefused(ctx, held.generationID, parentRefusedConfig,
				zap.Int("changed_paths", len(heldChanges)), zap.Int("base_changed_paths", len(directChanges)))
		}
	}
	if len(directChanges) < minCommittedParentChanges {
		return direct
	}
	best := direct
	bestChanges := len(directChanges)
	for _, row := range candidates[:min(len(candidates), maxCommittedParentDiffs)] {
		if row.GenerationID == held.generationID {
			continue // given up above
		}
		changes, err := diffTreeChanges(ctx, c.root, row.TreeOID, targetTree)
		if err != nil || len(changes) >= bestChanges || !closeCommittedParent(len(changes), len(directChanges)) {
			continue
		}
		if changesGoModules(changes) {
			c.noteParentRefused(ctx, row.GenerationID, parentRefusedGoModules,
				zap.Int("changed_paths", len(changes)), zap.Int("base_changed_paths", len(directChanges)))
			continue
		}
		parent, view, refused := c.admitCommittedParent(ctx, anchor.graphID, row)
		if refused == "" {
			if marked, err := outlived(row.GenerationID); err != nil {
				refused = parentRefusedUnreadable
			} else if marked {
				refused = parentRefusedConfig
			}
			if refused != "" {
				view.Close()
			}
		}
		if refused != "" {
			c.noteParentRefused(ctx, row.GenerationID, refused,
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
// keeps the checkout's own pin on the old base.
//
// The parent the checkout holds, or else its own last layer, still wins while it
// is much closer and the commit can be built over it. A current base that answers
// less never replaces the old one (mayLeave).
func (c *CheckoutCoordinator) currentBaseIsCloser(ctx context.Context, search committedParentSearch, anchorChanges int) bool {
	if !search.mayLeave || !validGitOID(search.primary.treeOID) {
		return false
	}
	current, err := diffTreeChanges(ctx, c.root, search.primary.treeOID, search.targetTree)
	if err != nil || len(current) > anchorChanges {
		return false
	}
	parent := search.held.treeOID
	if search.leaving.BaseGenerationID == search.anchor.generationID {
		parent = search.leaving.TreeOID
	}
	if validGitOID(parent) {
		changes, err := diffTreeChanges(ctx, c.root, parent, search.targetTree)
		if ctx.Err() != nil {
			return false
		}
		// Git may no longer have the parent's tree: nothing is built over it then.
		if err == nil && closeCommittedParent(len(changes), len(current)) && !changesGoModules(changes) {
			return false
		}
	}
	c.logger.Info("checkout coordinator: commit layer leaves a replaced base",
		zap.String("checkout", c.checkoutID),
		zap.Int64("replaced_base", search.anchor.generationID),
		zap.Int64("current_base", search.primary.generationID),
		zap.Int("replaced_changed_paths", anchorChanges),
		zap.Int("current_changed_paths", len(current)))
	return true
}

// answersNoLess reports whether a layer for targetTree over current could answer
// everything that one over replaced can. A gap in any generation beneath a base
// reaches every layer over it, so both are judged by their whole ancestry. When
// that is unknown for either, the checkout keeps the base it has.
func (c *CheckoutCoordinator) answersNoLess(ctx context.Context, current, replaced primaryBase, targetTree string) bool {
	overReplaced, err := c.completenessOver(ctx, replaced.generationID)
	if err != nil {
		return false
	}
	overCurrent, err := c.completenessOver(ctx, current.generationID)
	if err != nil || overCurrent.worseThan(overReplaced) {
		return false
	}
	marked, err := overCurrent.keepsOutlivedMark(overReplaced, func() (bool, error) {
		return treeLacksExtendedConfig(ctx, c.root, targetTree)
	})
	return err == nil && !marked
}

// exactCommitLayer finds a whole layer that already describes targetTree and
// returns the base it was built over, which is what the layer is filed under.
// Without it, returning to an earlier commit of a branch would index it again.
//
// The layer stands directly on one of the dedicated bases, or on a committed
// parent that does, and an earlier base in the list wins. The first is the one a
// new layer would be built over, so a match must be as whole as that layer could
// be. An incomplete layer is no match: it hides neither a whole one nor a build
// that could be whole.
func (c *CheckoutCoordinator) exactCommitLayer(
	ctx context.Context, primary primaryBase, targetTree string, lacksConfig func() (bool, error), dedicated ...int64,
) (primaryBase, bool, error) {
	var found primaryBase
	rows, err := c.commitLayersOfTree(ctx, primary.graphID, targetTree)
	if err != nil {
		return found, false, err
	}
	best := 2 * len(dedicated)
	for _, row := range rows {
		base := primary
		if row.BaseGenerationID != primary.generationID {
			pinned, ok, err := c.validatedPinnedCommitBaseFor(ctx, primary, row.GenerationID)
			if err != nil || !ok {
				continue
			}
			base = pinned
		} else if !servableGeneration(row.State) || !sameCommitLayerInputs(row, c.commitIdentity(primary, targetTree)) {
			continue
		}
		// Over the same dedicated base, a layer directly on it reads faster.
		rank := 2 * slices.Index(dedicated, base.retirementAnchor())
		if base.pinAnchor > 0 {
			rank++
		}
		if rank < 0 || rank >= best {
			continue
		}
		layer, err := c.completenessOver(ctx, row.GenerationID)
		if err != nil || !layer.resolvesItsTree() {
			continue
		}
		if layer.configMissing {
			fresh, err := c.completenessOver(ctx, dedicated[0])
			if err != nil {
				continue
			}
			if outlived, err := layer.keepsOutlivedMark(fresh, lacksConfig); err != nil || outlived {
				continue
			}
		}
		found, best = base, rank
	}
	return found, best < 2*len(dedicated), nil
}

// leftBases lists the replaced dedicated bases beneath this checkout's own stored
// layers of targetTree, so that a commit from before a merge of main is not
// indexed again once the merge has moved the checkout to the current base. They
// come from the catalog: a coordinator only remembers the base it is on now. A
// base that a sweep has asked for back is not among them.
func (c *CheckoutCoordinator) leftBases(ctx context.Context, primary primaryBase, targetTree string) ([]int64, error) {
	rows, err := c.commitLayersOfTree(ctx, primary.graphID, targetTree)
	var left []int64
	for _, row := range rows {
		if row.CheckoutID != c.checkoutID {
			continue
		}
		base, ok, err := c.validatedPinnedCommitBaseFor(ctx, primary, row.GenerationID)
		if err == nil && ok && base.retirementAnchor() != primary.generationID {
			left = append(left, base.retirementAnchor())
		}
	}
	return left, err
}

// commitLayersOfTree lists the stored commit layers of one tree, newest first,
// whoever built them and over whatever base. Asking for the tree keeps an older
// layer in reach however many others the family has published since.
func (c *CheckoutCoordinator) commitLayersOfTree(ctx context.Context, graphID, treeOID string) ([]store_sqlite.ViewGeneration, error) {
	return c.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
		GraphID: graphID, OwnerKind: checkoutLayerOwnerKind,
		GenerationKind: CommitLayerGenerationKind, TreeOID: treeOID,
		States: []store_sqlite.ViewGenerationState{store_sqlite.ViewGenerationReady, store_sqlite.ViewGenerationSuperseded},
		Limit:  maxSharedCommitLayerCandidates,
	})
}

// viewCompleteness is what a view over one stored generation and its whole
// ancestry can answer, for the capabilities a checkout must not lose when it
// moves to another layer or base. A state is the hardest denial any of the
// generations declares, as graphview combines them for a view.
type viewCompleteness struct {
	local, incoming, semantic graphview.CapabilityState
	// configMissing says that a generation is marked because its own tree lacks
	// a config it extends (graphview.ReasonExtendedConfigMissing). The states
	// leave the mark out: a layer for another tree may not deserve it.
	configMissing bool
}

// resolvesItsTree reports whether every generation derived all its own tree allows.
func (v viewCompleteness) resolvesItsTree() bool {
	return v.local == graphview.StateComplete && v.incoming == graphview.StateComplete
}

// worseThan reports whether v answers less than current in any of the three
// capabilities. The config mark is a separate question (keepsOutlivedMark).
func (v viewCompleteness) worseThan(current viewCompleteness) bool {
	return v.local.WorseThan(current.local) || v.incoming.WorseThan(current.incoming) ||
		v.semantic.WorseThan(current.semantic)
}

// keepsOutlivedMark reports whether a layer over v would inherit the mark for a
// missing extended config although its own tree no longer deserves it and a layer
// over instead would be free of it. While its tree lacks a config itself, a layer
// is marked over any base, so the mark is no reason to choose another one.
// lacksConfig answers for that tree and is asked only when the answer matters.
func (v viewCompleteness) keepsOutlivedMark(instead viewCompleteness, lacksConfig func() (bool, error)) (bool, error) {
	if !v.configMissing || instead.configMissing {
		return false, nil
	}
	lacks, err := lacksConfig()
	return err == nil && !lacks, err
}

// completenessOver combines the producer states of one generation and its whole
// ancestry. An error means the answer is unknown: a read that failed, or a
// generation that says nothing about one of the capabilities.
func (c *CheckoutCoordinator) completenessOver(ctx context.Context, generationID int64) (viewCompleteness, error) {
	ancestry, err := c.baseViewMaterializer().RouteAncestry(ctx, generationID)
	if err != nil {
		return viewCompleteness{}, err
	}
	return c.addCompleteness(completeView, ancestry...)
}

// completeView is where a stack starts: nothing in it denies anything yet.
var completeView = viewCompleteness{
	local: graphview.StateComplete, incoming: graphview.StateComplete, semantic: graphview.StateComplete,
}

// addCompleteness stacks generations on a view that answers as below says.
func (c *CheckoutCoordinator) addCompleteness(below viewCompleteness, generations ...int64) (viewCompleteness, error) {
	for _, id := range generations {
		rows, err := c.producerStates(id)
		if err != nil {
			return viewCompleteness{}, err
		}
		declared := 0
		for _, row := range rows {
			var state *graphview.CapabilityState
			switch row.Producer {
			case string(graphview.CapResolutionLocal):
				state = &below.local
			case string(graphview.CapIncomingEdges):
				state = &below.incoming
			case string(graphview.CapSemantic):
				state = &below.semantic
			default:
				continue
			}
			declared++
			if row.Reason == graphview.ReasonExtendedConfigMissing && wholeForItsTree(row) {
				below.configMissing = true
			} else if next := graphview.CapabilityState(row.State); next.WorseThan(*state) {
				*state = next
			}
		}
		if declared < 3 {
			return viewCompleteness{}, fmt.Errorf("indexer: generation %d does not declare how complete it is", id)
		}
	}
	return below, nil
}

// pendingOverParent keeps the parent of a build of this target that was
// interrupted. Choosing again would give up its progress whenever another
// checkout published a closer layer in the meantime. The build itself names the
// parent: the family may have moved to another base since, and then no search
// among the layers over the current one finds it.
func (c *CheckoutCoordinator) pendingOverParent(ctx context.Context, search committedParentSearch) (commitBaseChoice, bool) {
	for _, id := range c.interruptedCommits() {
		build, found, err := c.catalog.GetViewGeneration(ctx, id)
		if err != nil || !found {
			continue
		}
		row, found, err := c.catalog.GetViewGeneration(ctx, build.BaseGenerationID)
		if err != nil || !found || !c.pendingCommit(rowAsBase(row), search.targetTree) {
			continue
		}
		if parent, view, refused := c.admitCommittedParent(ctx, search.anchor.graphID, row); refused == "" {
			return commitBaseChoice{base: parent, fallback: search.anchor, anchorChanges: -1, release: view.Close}, true
		}
	}
	return commitBaseChoice{}, false
}

// interruptedCommits lists the unpublished builds this coordinator may still
// resume or adopt.
func (c *CheckoutCoordinator) interruptedCommits() []int64 {
	var builds []int64
	if c.walRetryCommitGen != 0 {
		builds = append(builds, c.walRetryCommitGen)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.suspendedCommit != nil {
		builds = append(builds, c.suspendedCommit.generationID)
	}
	return builds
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
	ctx context.Context, generationID int64, reason string, fields ...zap.Field,
) {
	attemptFrom(ctx).parentRefused(generationID, reason)
	c.logger.Info("checkout coordinator: committed layer not used as a build base", append([]zap.Field{
		zap.String("checkout", c.checkoutID),
		zap.Int64("parent_generation", generationID),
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
	generations := view.Generations()
	overAnchor, err := c.addCompleteness(completeView, generations[:len(generations)-1]...)
	overParent := overAnchor
	if err == nil {
		overParent, err = c.addCompleteness(overAnchor, row.GenerationID)
	}
	refused := ""
	switch {
	case err != nil:
		refused = parentRefusedUnreadable
	case !overParent.resolvesItsTree():
		refused = parentRefusedIncomplete
	case overParent.worseThan(overAnchor):
		// Do not replace a usable compiler baseline with an interrupted pass.
		// A parent that is no worse than its base remains eligible: without a
		// semantic manager both honestly declare the same structural-only
		// capability.
		refused = parentRefusedSemantic
	}
	if refused != "" {
		view.Close()
		return empty, nil, refused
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
	states, err := c.producerStates(generationID)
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

func (c *CheckoutCoordinator) producerStates(generationID int64) ([]store_sqlite.ProducerCompleteness, error) {
	if c.committedLayerProducers != nil {
		return c.committedLayerProducers(generationID)
	}
	return c.store.AtGeneration(generationID).ProducerStates()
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
