package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/reconcile"
)

// UntrackPlan names what an untrack of one checkout will actually do. Untrack
// is one verb over four quite different transactions, and which one it is
// depends on what else the family holds — so the plan is decided once, by the
// preview, and the confirm executes it rather than deciding again.
type UntrackPlan string

const (
	// UntrackPlanEvict has no catalog identity to reason about: a store with
	// no catalog, or a directory git does not administer. The repository
	// simply leaves the corpus.
	UntrackPlanEvict UntrackPlan = "evict"
	// UntrackPlanDemote hands a checkout to the family's automatic lane. Its
	// corpus goes; its identity, and the view a session gets for it, stay.
	UntrackPlanDemote UntrackPlan = "demote"
	// UntrackPlanAlreadyAutomatic leaves the checkout and its rows alone.
	// A previous demotion may still own the retirement of its former graph.
	UntrackPlanAlreadyAutomatic UntrackPlan = "already_automatic"
	// UntrackPlanForget removes the checkout and everything referencing it.
	// It is what an inaccessible checkout takes: there is no working tree to
	// build automatic layers from, so there is nothing to demote it to.
	UntrackPlanForget UntrackPlan = "forget"
	// UntrackPlanPrimaryClosure retires a primary graph and everything that
	// could only be served because of it.
	UntrackPlanPrimaryClosure UntrackPlan = "primary_closure"
	// UntrackPlanBlocked is an untrack that would leave the family with
	// nothing to serve the checkout from. It names the ways forward instead.
	UntrackPlanBlocked UntrackPlan = "blocked"
)

// ErrUntrackBlocked reports an untrack that cannot be carried out as asked.
// The error names the paths that can.
var ErrUntrackBlocked = errors.New("indexer: this checkout cannot be untracked on its own")

// ErrCheckoutTargetNotRoot reports a destructive target inside a tracked
// repository that cannot be resolved up to an enclosing checkout root (for
// example, `forget` of a subdirectory, `untrack` of a missing subpath, a path
// behind a nested `.git` marker, or a symlink that escapes the repository).
var ErrCheckoutTargetNotRoot = errors.New("indexer: path does not directly name a tracked checkout root")

// resolveDestructiveAfterLivePrefixHook, when non-nil, is invoked in tests
// between ResolvePrefix and GetMetadata in resolveDestructiveTarget to
// deterministically exercise concurrent eviction.
var resolveDestructiveAfterLivePrefixHook func(prefix string)

// UntrackPreview is what an untrack of one path or prefix would do.
//
// It is the payload the CLI and the tool surface render before asking, and the
// same value the confirm runs off, so what a user is shown and what happens
// cannot drift apart.
type UntrackPreview struct {
	uncatalogedOwner prefixOwnerWitness
	withdrawn        *repositoryUntrackState

	Prefix      string
	CheckoutID  string
	Incarnation string
	FamilyID    string
	GraphID     string
	// Plan is the transaction the confirm will run.
	Plan UntrackPlan
	// Accessible reports whether the checkout's root answered when the
	// catalog last looked.
	Accessible bool
	// IsPrimary reports that the checkout owns its family's base corpus.
	IsPrimary bool
	// SolePrimary reports that no dedicated graph in the family survives the
	// retirement, so the closure carries on into a family teardown. It is the
	// difference between "this repository stops being served from here" and
	// "the daemon forgets this repository", which is the whole of what a
	// caller has to be shown before it confirms.
	SolePrimary bool
	// PrimaryEpoch is the family's compare-and-set token, carried into the
	// confirm so a primary that moved between the two is refused.
	PrimaryEpoch int64
	// Closure is everything the confirm removes, for a plan that removes
	// anything beyond the checkout itself.
	Closure []reconcile.Dependent
	// Preserved is what survives it.
	Preserved []reconcile.Dependent
	// Blockers explains a blocked plan: what is missing, and what to do
	// instead.
	Blockers []string
}

type destructiveTarget struct {
	prefix   string
	checkout *store_sqlite.Checkout
}

// resolveDestructiveTarget resolves only identities the caller named
// explicitly. Unlike ResolvePrefix, it never interprets a bare, unknown token
// relative to the daemon's working directory: doing that in a destructive
// flow can turn a typo into a path inside an unrelated tracked repository.
//
// Registered checkouts — including automatic worktrees nested inside a primary
// repository's `.worktrees/` directory — take precedence over ancestor corpus
// containment. Strict descendants never climb up to an ancestor repository when
// the target path is absent on disk, crosses a separate `.git` boundary, or is
// resolved for explicit forget.
func (l *CheckoutLifecycle) resolveDestructiveTarget(ctx context.Context, pathOrPrefix string, allowDescendant bool) (destructiveTarget, error) {
	if l == nil || l.mi == nil || pathOrPrefix == "" {
		return destructiveTarget{}, nil
	}
	if meta := l.mi.GetMetadata(pathOrPrefix); meta != nil {
		checkout, err := l.checkoutForPrefix(ctx, pathOrPrefix)
		if err != nil {
			return destructiveTarget{}, err
		}
		if checkout != nil && !matchesCheckoutRoot(meta.RootPath, checkout.RootPath) {
			return destructiveTarget{}, fmt.Errorf(
				"%w: %s: prefix %q is held live by %s",
				ErrUntrackBlocked, pathOrPrefix, pathOrPrefix, meta.RootPath)
		}
		return destructiveTarget{prefix: pathOrPrefix, checkout: checkout}, nil
	}
	if l.catalog != nil {
		graph, ok, err := l.catalog.GetDedicatedGraph(ctx, GraphIDFor(pathOrPrefix))
		if err != nil {
			return destructiveTarget{}, err
		}
		if ok && graph.RepoPrefix == pathOrPrefix {
			checkout, err := l.checkoutForPrefix(ctx, pathOrPrefix)
			return destructiveTarget{prefix: pathOrPrefix, checkout: checkout}, err
		}
	}
	if !filepath.IsAbs(pathOrPrefix) {
		return destructiveTarget{}, nil
	}
	var (
		catCheckout store_sqlite.Checkout
		hasCat      bool
	)
	if l.catalog != nil {
		var err error
		catCheckout, hasCat, err = l.checkoutForPath(ctx, pathOrPrefix)
		if err != nil {
			return destructiveTarget{}, err
		}
	}
	livePrefix := l.ResolvePrefix(pathOrPrefix)
	liveRoot := ""
	if livePrefix != "" {
		if hook := resolveDestructiveAfterLivePrefixHook; hook != nil {
			hook(livePrefix)
		}
		meta := l.mi.GetMetadata(livePrefix)
		if meta == nil || meta.RootPath == "" {
			// Concurrent eviction cleared the live repository between
			// ResolvePrefix and GetMetadata. Fail closed immediately rather
			// than falling through to an ancestor catalog checkout.
			return destructiveTarget{}, nil
		}
		liveRoot = meta.RootPath
	}
	// A deeper live uncataloged repository (for example, a nested repo whose
	// catalog admission failed or a tracked non-git directory) must take
	// precedence over an ancestor catalog checkout rather than being shadowed
	// or misattributed to the parent.
	useLive := livePrefix != "" && (!hasCat || (pathkey.CanonicalHasPathPrefix(liveRoot, catCheckout.RootPath) &&
		!matchesCheckoutRoot(liveRoot, catCheckout.RootPath)))
	if useLive {
		if !matchesCheckoutRoot(pathOrPrefix, liveRoot) {
			if err := validateDescendantTarget(pathOrPrefix, liveRoot, allowDescendant); err != nil {
				return destructiveTarget{}, err
			}
		}
		checkout, err := l.checkoutForPrefix(ctx, livePrefix)
		return destructiveTarget{prefix: livePrefix, checkout: checkout}, err
	}
	if hasCat {
		if !matchesCheckoutRoot(pathOrPrefix, catCheckout.RootPath) {
			if err := validateDescendantTarget(pathOrPrefix, catCheckout.RootPath, allowDescendant); err != nil {
				return destructiveTarget{}, err
			}
		}
		prefix, err := l.ownedPrefixOfCheckout(ctx, catCheckout.CheckoutID)
		if err != nil {
			return destructiveTarget{}, err
		}
		liveSameRoot := livePrefix != "" && matchesCheckoutRoot(liveRoot, catCheckout.RootPath)
		if liveSameRoot {
			if prefix != "" && prefix != livePrefix {
				// Live metadata at this root is loaded under a different prefix
				// than the catalog checkout's owned graph (for example after a
				// rename or with two catalog rows sharing a root). Fail closed
				// rather than cleaning up the old prefix or another repository.
				return destructiveTarget{}, fmt.Errorf(
					"%w: %s: live prefix %q conflicts with catalog prefix %q",
					ErrUntrackBlocked, pathOrPrefix, livePrefix, prefix)
			}
			liveOwner, err := l.checkoutForPrefix(ctx, livePrefix)
			if err != nil {
				return destructiveTarget{}, err
			}
			if liveOwner != nil && liveOwner.CheckoutID != catCheckout.CheckoutID {
				return destructiveTarget{}, fmt.Errorf(
					"%w: %s: live prefix %q belongs to checkout %s, not %s",
					ErrUntrackBlocked, pathOrPrefix, livePrefix, liveOwner.CheckoutID, catCheckout.CheckoutID)
			}
		}
		// Preserve live-corpus fallback for dedicated checkouts whose catalog
		// row exists without a DedicatedGraph row (e.g. failed bindDedicatedGraph
		// or demotion in progress), matching only the checkout's own root so a
		// nested automatic worktree never resolves to its parent primary.
		if prefix == "" {
			if liveSameRoot {
				prefix = livePrefix
			} else if reg := l.registeredPrefixForRoot(catCheckout.RootPath); reg != "" {
				regOwner, err := l.checkoutForPrefix(ctx, reg)
				if err != nil {
					return destructiveTarget{}, err
				}
				if regOwner != nil && regOwner.CheckoutID != catCheckout.CheckoutID {
					return destructiveTarget{}, fmt.Errorf(
						"%w: %s: live prefix %q belongs to checkout %s, not %s",
						ErrUntrackBlocked, pathOrPrefix, reg, regOwner.CheckoutID, catCheckout.CheckoutID)
				}
				prefix = reg
			}
		}
		if prefix != "" {
			if meta := l.mi.GetMetadata(prefix); meta != nil && !matchesCheckoutRoot(meta.RootPath, catCheckout.RootPath) {
				// Another live repository now holds this prefix at a different
				// root; fail closed instead of evicting that repository.
				return destructiveTarget{}, fmt.Errorf(
					"%w: %s: prefix %q is held live by %s",
					ErrUntrackBlocked, pathOrPrefix, prefix, meta.RootPath)
			}
			owner, err := l.checkoutForPrefix(ctx, prefix)
			if err != nil {
				return destructiveTarget{}, err
			}
			if owner != nil && owner.CheckoutID != catCheckout.CheckoutID {
				return destructiveTarget{}, fmt.Errorf(
					"%w: %s: prefix %q belongs to checkout %s, not %s",
					ErrUntrackBlocked, pathOrPrefix, prefix, owner.CheckoutID, catCheckout.CheckoutID)
			}
		} else if !isAutomaticModeCheckout(catCheckout) {
			// A dedicated checkout with neither a DedicatedGraph row nor live
			// metadata (for example, a configured root that never loaded) has
			// no corpus prefix to clean up or evict; refuse it instead of
			// producing an empty-prefix demote/forget plan that leaves config
			// behind.
			return destructiveTarget{}, nil
		}
		co := catCheckout
		return destructiveTarget{prefix: prefix, checkout: &co}, nil
	}
	return destructiveTarget{}, nil
}

func (l *CheckoutLifecycle) ownedPrefixOfCheckout(ctx context.Context, checkoutID string) (string, error) {
	if l.catalog == nil || checkoutID == "" {
		return "", nil
	}
	owned, found, err := l.catalog.GetDedicatedGraphByOwner(ctx, checkoutID)
	if err != nil || !found {
		return "", err
	}
	return owned.RepoPrefix, nil
}

func matchesCheckoutRoot(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	if sameCheckoutRoot(path, root) {
		return true
	}
	cleanRoot := filepath.Clean(root)
	if absRoot, err := filepath.Abs(root); err == nil {
		cleanRoot = absRoot
	}
	for _, spelling := range pathSpellings(path) {
		if pathkey.EqualPaths(spelling, cleanRoot) {
			return true
		}
	}
	return pathkey.EqualPaths(pathkey.CanonicalPath(path), pathkey.CanonicalPath(cleanRoot))
}

func validateDescendantTarget(path, root string, allowDescendant bool) error {
	if !allowDescendant {
		return fmt.Errorf("%w: %s is inside %s; pass the checkout root or prefix directly",
			ErrCheckoutTargetNotRoot, path, root)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%w: %s does not exist on disk", ErrCheckoutTargetNotRoot, path)
	}
	canonCur := pathkey.CanonicalPath(path)
	if !info.IsDir() {
		canonCur = filepath.Dir(canonCur)
	}
	canonRoot := pathkey.CanonicalPath(root)
	if !pathkey.HasPathPrefix(canonCur, canonRoot) {
		return fmt.Errorf("%w: %s resolves outside checkout root %s",
			ErrCheckoutTargetNotRoot, path, root)
	}
	if hasSeparateGitBoundary(canonCur, canonRoot) {
		return fmt.Errorf("%w: %s crosses a separate .git boundary inside %s",
			ErrCheckoutTargetNotRoot, path, root)
	}
	return nil
}

// hasSeparateGitBoundary reports whether canonical dir canonCur, at or below
// canonRoot, crosses a directory holding its own `.git` marker before reaching canonRoot.
func hasSeparateGitBoundary(canonCur, canonRoot string) bool {
	for cur := canonCur; ; {
		if pathkey.EqualPaths(cur, canonRoot) {
			return false
		}
		if !pathkey.HasPathPrefix(cur, canonRoot) {
			return true
		}
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return true
		}
		cur = parent
	}
}

// PreviewUntrack decides what untracking one path or prefix would do, and
// enumerates what it would take with it.
//
// Nothing is written. Every branch below is a property of the catalog rows, so
// a preview and the confirm that follows it read the same evidence — the only
// thing that can come between them is another actor moving the rows, which is
// what the incarnation and epoch guards on the confirm are for.
func (l *CheckoutLifecycle) PreviewUntrack(ctx context.Context, pathOrPrefix string) (UntrackPreview, error) {
	return l.previewUntrack(ctx, pathOrPrefix, false)
}

// RetryPendingUntrack resumes only an already-withdrawn exact owner. It does
// not resolve a containing or newly registered repository.
func (l *CheckoutLifecycle) RetryPendingUntrack(ctx context.Context, target string) (UntrackResult, error) {
	if l == nil || l.mi == nil {
		return UntrackResult{}, errors.New("indexer: checkout lifecycle is not wired")
	}
	if state := l.mi.withdrawnUntrackFor(target); state != nil {
		return l.ApplyConfirmedUntrack(ctx, UntrackPreview{
			Prefix: state.metadata.RepoPrefix, Plan: UntrackPlanEvict, withdrawn: state,
		})
	}
	for _, rec := range l.mi.RepoUntracks() {
		if target == rec.Prefix || filepath.IsAbs(target) && pathkey.SamePathIdentity(target, rec.Root) {
			return UntrackResult{Prefix: rec.Prefix, Plan: UntrackPlanEvict, Pending: true}, nil
		}
	}
	return UntrackResult{}, fmt.Errorf("%w: %s", ErrCheckoutNotTracked, target)
}

// validateWithdrawnUntrackPreview proves the process-local continuation still
// names a durably withdrawn uncataloged owner. A catalog identity carries its
// own checkout/incarnation guards and cannot be substituted for that owner.
func (l *CheckoutLifecycle) validateWithdrawnUntrackPreview(ctx context.Context, target string, pending *repositoryUntrackState) error {
	meta := pending.metadata
	if meta == nil || pending.withdrawal == nil || meta.RepoPrefix == "" || !filepath.IsAbs(meta.RootPath) {
		return errPrefixOwnerChanged
	}
	prefix, root := meta.RepoPrefix, meta.RootPath
	if target != prefix {
		if !filepath.IsAbs(target) {
			return errPrefixOwnerChanged
		}
		if filepath.Clean(target) != filepath.Clean(root) {
			targetInfo, targetErr := os.Stat(target)
			rootInfo, rootErr := os.Stat(root)
			if targetErr != nil || rootErr != nil || !targetInfo.IsDir() || !rootInfo.IsDir() ||
				!os.SameFile(targetInfo, rootInfo) {
				return errPrefixOwnerChanged
			}
		}
	}
	if l.cfgMgr == nil {
		return errPrefixOwnerChanged
	}
	cfg := l.cfgMgr.Global()
	if cfg == nil || cfg.FindRepoByPath(root) != nil || cfg.FindRepoByPrefix(prefix) != nil ||
		l.registeredPrefixForRoot(root) != "" {
		return errPrefixOwnerChanged
	}
	if l.catalog != nil {
		_, found, err := l.catalog.GetDedicatedGraph(ctx, GraphIDFor(prefix))
		if err != nil {
			return err
		}
		if found {
			return errPrefixOwnerChanged
		}
		checkout, found, err := l.checkoutForPath(ctx, root)
		if err != nil {
			return err
		}
		if found && matchesCheckoutRoot(root, checkout.RootPath) {
			return errPrefixOwnerChanged
		}
	}
	witness := prefixOwnerWitness{prefix: prefix, root: root, meta: meta, continuation: pending}
	l.mi.mu.RLock()
	defer l.mi.mu.RUnlock()
	return l.mi.validatePrefixCleanupOwnerLocked(prefix, &witness)
}

func (l *CheckoutLifecycle) previewUntrack(ctx context.Context, pathOrPrefix string, forget bool) (UntrackPreview, error) {
	if l == nil || l.mi == nil {
		return UntrackPreview{}, errors.New("indexer: checkout lifecycle is not wired")
	}
	// A repeated public untrack may name an exact, durably withdrawn
	// uncataloged owner. Forget still requires its ordinary catalog plan.
	if !forget {
		if pending := l.mi.withdrawnUntrackFor(pathOrPrefix); pending != nil {
			if err := l.validateWithdrawnUntrackPreview(ctx, pathOrPrefix, pending); err != nil {
				return UntrackPreview{}, err
			}
			return UntrackPreview{Prefix: pending.metadata.RepoPrefix, Plan: UntrackPlanEvict, withdrawn: pending}, nil
		}
	}
	resolved, err := l.resolveDestructiveTarget(ctx, pathOrPrefix, !forget)
	if err != nil {
		return UntrackPreview{}, err
	}
	if resolved.prefix == "" && resolved.checkout == nil {
		return UntrackPreview{}, fmt.Errorf("%w: %s", ErrCheckoutNotTracked, pathOrPrefix)
	}
	out := UntrackPreview{Prefix: resolved.prefix, Plan: UntrackPlanEvict}

	checkout := resolved.checkout
	if checkout == nil {
		if meta := l.mi.GetMetadata(resolved.prefix); meta != nil && l.ResolvePrefix(pathOrPrefix) == resolved.prefix {
			out.uncatalogedOwner = prefixOwnerWitness{prefix: resolved.prefix, root: meta.RootPath, meta: meta}
		}
		return out, nil
	}
	out.CheckoutID, out.Incarnation = checkout.CheckoutID, checkout.Incarnation
	out.FamilyID = checkout.FamilyID
	out.Accessible = checkout.State == store_sqlite.CheckoutStateReady

	graphs, err := l.catalog.ListDedicatedGraphs(ctx, checkout.FamilyID)
	if err != nil {
		return out, err
	}
	var owned, primary *store_sqlite.DedicatedGraph
	for i := range graphs {
		if graphs[i].OwnerCheckoutID == checkout.CheckoutID {
			owned = &graphs[i]
		}
		if graphs[i].IsPrimaryBase {
			primary = &graphs[i]
		}
	}
	if owned != nil {
		out.GraphID = owned.GraphID
		out.IsPrimary = owned.IsPrimaryBase
		if out.Prefix == "" {
			out.Prefix = owned.RepoPrefix
		}
	}

	if out.IsPrimary {
		closure, err := l.rec.PrimaryClosure(ctx, owned.GraphID)
		if err != nil {
			return out, err
		}
		out.Plan = UntrackPlanPrimaryClosure
		out.PrimaryEpoch = closure.PrimaryEpoch
		out.Closure, out.Preserved = closure.Dependents, closure.Preserved
		out.SolePrimary = closure.SoleGraph
		return out, nil
	}

	if !forget && automaticUntrackTarget(*checkout) {
		out.Plan = UntrackPlanAlreadyAutomatic
		return out, nil
	}

	if !out.Accessible {
		// A root that cannot be read cannot be rebuilt into automatic layers
		// either, so the only thing left to do with it is to let it go.
		dependents, err := l.rec.Dependents(ctx, checkout.CheckoutID)
		if err != nil {
			return out, err
		}
		out.Plan, out.Closure = UntrackPlanForget, dependents
		return out, nil
	}

	servable := primary != nil &&
		primary.OwnerCheckoutID != checkout.CheckoutID &&
		primary.State == reconcile.GraphStateReady
	if !servable {
		out.Plan = UntrackPlanBlocked
		out.Blockers = []string{
			"family " + checkout.FamilyID + " has no other ready primary corpus to serve this checkout from",
			"set another checkout's graph as the family primary, then untrack this one",
			"or preview a forget, which removes the checkout and its corpus outright",
		}
		return out, nil
	}
	family, found, err := l.catalog.GetRepositoryFamily(ctx, checkout.FamilyID)
	if err != nil {
		return out, err
	}
	if !found {
		return out, fmt.Errorf("%w: family %s", store_sqlite.ErrCatalogNotFound, checkout.FamilyID)
	}
	out.Plan = UntrackPlanDemote
	out.PrimaryEpoch = family.PrimaryEpoch
	if owned != nil {
		out.Closure = append(out.Closure, reconcile.Dependent{
			Kind:   reconcile.DependentGraph,
			ID:     owned.GraphID,
			Detail: "corpus " + owned.RepoPrefix + " is retired; the checkout is served from the family primary",
		})
	}
	views, err := l.catalog.ListRefViews(ctx, out.GraphID)
	if err != nil {
		return out, err
	}
	for _, view := range views {
		out.Closure = append(out.Closure, reconcile.Dependent{
			Kind:   reconcile.DependentRefView,
			ID:     view.RefViewID,
			Detail: "view " + view.SelectorValue + " is rooted in this graph",
		})
	}
	out.Preserved = append(out.Preserved, reconcile.Dependent{
		Kind:   reconcile.DependentCheckout,
		ID:     checkout.CheckoutID,
		Detail: "checkout " + checkout.AdminName + " keeps its identity and is served from graph " + primary.GraphID,
	})
	return out, nil
}

// PreviewForget decides what forgetting one path or prefix would do.
//
// Forget is the deliberate removal untrack refuses to be: where untrack looks
// for a way to keep the checkout — demoting it into the family's automatic
// lane, or refusing when it cannot — forget says the identity and its corpus
// are to go. The primary branch is unchanged, because retiring a primary is
// already the removal it looks like.
func (l *CheckoutLifecycle) PreviewForget(ctx context.Context, pathOrPrefix string) (UntrackPreview, error) {
	preview, err := l.previewUntrack(ctx, pathOrPrefix, true)
	if err != nil {
		return preview, err
	}
	switch preview.Plan {
	case UntrackPlanEvict, UntrackPlanForget, UntrackPlanPrimaryClosure:
		return preview, nil
	}
	// A demote or a blocked untrack both describe a checkout that could have
	// kept its identity. The closure is re-read as the removal it is instead.
	dependents, err := l.rec.Dependents(ctx, preview.CheckoutID)
	if err != nil {
		return preview, err
	}
	preview.Plan = UntrackPlanForget
	preview.Preserved, preview.Blockers = nil, nil
	preview.Closure = dependents
	if preview.GraphID != "" {
		preview.Closure = append([]reconcile.Dependent{{
			Kind:   reconcile.DependentGraph,
			ID:     preview.GraphID,
			Detail: "corpus " + preview.Prefix + " is retired with the checkout",
		}}, preview.Closure...)
	}
	preview.Closure = append(preview.Closure, reconcile.Dependent{
		Kind:   reconcile.DependentCheckout,
		ID:     preview.CheckoutID,
		Detail: "the checkout identity is removed rather than demoted to the automatic lane",
	})
	return preview, nil
}

func isAutomaticModeCheckout(checkout store_sqlite.Checkout) bool {
	return checkout.DesiredMode == store_sqlite.CheckoutModeAutomatic &&
		checkout.EffectiveMode == store_sqlite.CheckoutModeAutomatic
}

func automaticUntrackTarget(checkout store_sqlite.Checkout) bool {
	return isAutomaticModeCheckout(checkout) &&
		checkout.State != store_sqlite.CheckoutStateForgetting &&
		checkout.State != store_sqlite.CheckoutStatePrimaryClosureRetiring
}

// demote hands one dedicated checkout to the family's automatic lane.
//
// The whole automatic stack is built while the checkout is still being served
// from its own corpus, and the route that installs it is one write. Nothing a
// reader can see moves until that write lands: before it the checkout is
// dedicated and reads its own corpus, after it the checkout is automatic and
// reads the primary's corpus under its own layers, and there is no state in
// between in which it is neither.
//
// The corpus it is leaving goes last, after the flip and through the guarded
// retirement path, so a view materialized just before the flip keeps its lease
// on what it is reading.
func (l *CheckoutLifecycle) demote(
	ctx context.Context,
	checkout store_sqlite.Checkout,
	owned *store_sqlite.DedicatedGraph,
	authorization reconcile.DemotionAuthorization,
) error {
	coordinator, err := l.buildCoordinator(ctx, authorization.PrimaryGraphID, checkout)
	if err != nil {
		return err
	}
	if coordinator == nil {
		return fmt.Errorf("indexer: the primary graph %s cannot serve checkout %s yet",
			authorization.PrimaryGraphID, checkout.CheckoutID)
	}
	if _, err := coordinator.RehomeTo(ctx, authorization.PrimaryGraphID); err != nil {
		_ = coordinator.Close()
		return err
	}

	// Offer the private graph's payload before the catalog transaction journals
	// its retirement. The journal is the crash-recovery authority; this in-memory
	// backlog merely lets the current process reclaim generations promptly.
	if owned != nil {
		l.oweRetirement(l.graphGenerations(ctx, owned.GraphID)...)
	}
	commit, commitErr := l.rec.CommitAuthorizedDemotion(ctx, checkout, authorization)
	if commitErr != nil && !commit.Committed {
		// The route the rehome installed describes a checkout that is still
		// dedicated, so it is withdrawn again and the payload it named is
		// offered back. Intent revocation is not lost: the durable transition
		// remains and a retry adopts it.
		l.oweRetirement(coordinator.DrainRetirements()...)
		l.oweRoutedGenerations(ctx, checkout.CheckoutID)
		if deleteErr := l.catalog.DeleteCheckoutRoute(ctx, checkout.CheckoutID); deleteErr != nil &&
			!errors.Is(deleteErr, store_sqlite.ErrCatalogNotFound) {
			l.logger.Warn("checkout lifecycle: could not withdraw a rolled-back route",
				zap.String("checkout", checkout.CheckoutID), zap.Error(deleteErr))
		}
		_ = coordinator.Close()
		l.sweepRetirements(ctx)
		return commitErr
	}
	l.installCoordinator(checkout.CheckoutID, coordinator)

	if commitErr != nil {
		// The mode flip and graph-retirement journal committed together.
		// Queries already use the primary; Resume or the next retry finishes the
		// graph cleanup without replaying the demotion.
		l.logger.Warn("checkout lifecycle: demoted graph cleanup remains journalled",
			zap.String("checkout", checkout.CheckoutID),
			zap.String("graph", authorization.OwnedGraphID), zap.Error(commitErr))
	}

	prefix := ""
	if owned != nil {
		prefix = owned.RepoPrefix
	}
	if _, _, err := l.evictRepoChecked(ctx, prefix, checkout.RootPath, reconcile.CauseDemotion); err != nil {
		// Publication already committed. Keep the automatic route live and the
		// transition standing so restart can retry only the external cleanup.
		l.sweepRetirements(ctx)
		return fmt.Errorf("indexer: persist demoted checkout configuration: %w", err)
	}
	if err := l.catalog.CompleteIntentTransition(ctx, checkout.CheckoutID,
		authorization.Transition.TransitionID); err != nil {
		l.sweepRetirements(ctx)
		return fmt.Errorf("indexer: complete demotion transition: %w", err)
	}
	l.sweepRetirements(ctx)
	return nil
}

// graphGenerations lists the payload generations built over one graph, so a
// retirement can offer them once nothing routes to them any more.
func (l *CheckoutLifecycle) graphGenerations(ctx context.Context, graphID string) []int64 {
	rows, err := l.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{GraphID: graphID})
	if err != nil {
		l.logger.Debug("checkout lifecycle: could not list a graph's generations",
			zap.String("graph", graphID), zap.Error(err))
		return nil
	}
	out := make([]int64, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.GenerationID)
	}
	return out
}

// untrackTargetLabel names a checkout for error messages even when it has no
// dedicated corpus prefix (such as an automatic worktree).
func untrackTargetLabel(prefix string, checkout *store_sqlite.Checkout) string {
	if prefix != "" {
		return prefix
	}
	if checkout != nil {
		if checkout.RootPath != "" {
			return checkout.RootPath
		}
		if checkout.AdminName != "" {
			return checkout.AdminName
		}
		if checkout.CheckoutID != "" {
			return checkout.CheckoutID
		}
	}
	return ""
}

// blockedUntrack renders a blocked preview as the error the caller gets.
func blockedUntrack(preview UntrackPreview) error {
	label := preview.Prefix
	if label == "" {
		label = preview.CheckoutID
	}
	return fmt.Errorf("%w: %s: %s", ErrUntrackBlocked, label,
		strings.Join(preview.Blockers, "; "))
}
