package indexer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Text search over a routed checkout.
//
// The per-repository trigram searchers are built over the canonical checkout's
// root, so they answer about the bytes the primary working copy holds. A
// routed automatic checkout is a different working copy on a different branch
// with its own uncommitted edits, and searching the canonical root for it
// would return lines that exist nowhere in the tree the caller is reading.
//
// So each coordinator carries one searcher of its own, over its checkout root.
// It is built on first use rather than on every cycle — a checkout nobody
// searches never pays for an index — and it is keyed by the working tree and
// route it was built for, so the next search after an edit brings it up to
// date instead of answering out of stale postings. Bringing it up to date is a
// per-path patch driven by the working-tree chain's input manifest; a rebuild
// over the whole corpus is reserved for the cases with nothing to diff.
//
// What that means for the capability a generation declares is the other half of
// this file's contract, and it lives at textSearchProducer in
// builder_generation.go: the bytes below are the working copy's, so only the
// layer that IS the working copy claims graphview.CapSearchText, and the layers
// under it say nothing rather than narrowing a stack they do not answer for.
//
// The claim a generation cannot make is made here instead. Whether an answer
// off this root describes the view a caller is reading is a property of the
// checkout's ROUTE, not of any one generation in its stack — the same commit
// layer is served both with a working-tree layer over it and, for the window a
// commit slot is being moved, alone. GrepCheckout reads the route and refuses
// the second case.

// CheckoutTextQuery is one text search over a routed checkout's working tree.
type CheckoutTextQuery struct {
	// CheckoutID names the routed checkout whose working copy is searched.
	CheckoutID string
	// Query is the literal to find, or the source of the mandatory literals a
	// regexp search pre-filters candidate files with.
	Query string
	// Regexp, when set, verifies each candidate line against this expression
	// instead of testing it for the literal. The caller compiles it, so a
	// pattern that does not compile is reported as the caller's own error
	// rather than as a failure to search.
	Regexp *regexp.Regexp
	// PathPrefixes keeps the search to files under one of these paths, relative
	// to the checkout root. It applies before Limit, so matches elsewhere never
	// use up the limit. Empty means the whole tree.
	PathPrefixes []string
	// Limit bounds the matches returned; a non-positive limit returns every
	// match.
	Limit int
	// Since is when the caller's request began, or zero for now. While a build
	// keeps exchanging the route's layers, the search tries again until the
	// bound of its wait has passed, counted from here.
	Since time.Time
}

// CheckoutTextAnswer is one text search over a routed checkout.
type CheckoutTextAnswer struct {
	// Matches are the lines found; empty when the search was not served.
	Matches []trigram.Match
	// Served reports whether a searcher over the checkout's working copy
	// answered (GrepCheckout's served).
	Served bool
	// Unserved, when the search was not served, says why in a clause a
	// refusal can append to "nothing indexes its working copy for text
	// search". It is empty when there is nothing to add: the checkout is not
	// one a search starts a coordinator for.
	Unserved string
	// LookEpoch is the route's epoch after the coordinator's first look at the
	// files. A view selected under a smaller one is from before that look and
	// can lack files that Matches names. It does not grow with the route, so
	// it says nothing about a view selected later.
	LookEpoch int64
}

// GrepCheckout runs a text search over one routed checkout's working tree and
// reports whether anything served it. It is SearchCheckoutText without the
// reason an unserved search carries.
func (l *CheckoutLifecycle) GrepCheckout(ctx context.Context, q CheckoutTextQuery) ([]trigram.Match, bool, error) {
	answer, err := l.SearchCheckoutText(ctx, q)
	return answer.Matches, answer.Served, err
}

// SearchCheckoutText runs a text search over one routed checkout's working
// tree.
//
// Served is false in these cases, and none is a reason to look elsewhere:
// nothing else in the daemon indexes that working copy, and the canonical
// checkout's bytes describe a different tree.
//
//   - No coordinator holds the checkout, and none can be brought up within
//     the wait below, so no searcher exists for it.
//   - Its coordinator has not looked at the files within that wait. The route
//     may be from before a restart or a park, and files committed or saved
//     since then would be missing from the answer without a word.
//   - The checkout is routed, and its route names no working-tree layer. The
//     view a caller reads in that window is the committed tree alone, and this
//     root is free to hold edits that tree does not contain; answering would
//     return lines the view does not have.
//   - The checkout has no route at all, so nothing has published a view of it
//     and no layer vouches for what is on the root.
//
// A missing coordinator is waited for when the search can bring one up
// (coordinatorForText): a parked checkout, one a park or an activation is
// bringing back, or a routed one left dormant at startup or stopped with its
// route kept. So an idle or dormant worktree answers instead of reporting
// that nothing indexes it. When the wait cannot end in a coordinator,
// Unserved says why.
func (l *CheckoutLifecycle) SearchCheckoutText(ctx context.Context, q CheckoutTextQuery) (CheckoutTextAnswer, error) {
	if l == nil || q.CheckoutID == "" || q.Query == "" {
		return CheckoutTextAnswer{}, nil
	}
	since := q.Since
	if since.IsZero() {
		since = time.Now()
	}
	coordinator, unserved := l.coordinatorForText(ctx, q.CheckoutID)
	if coordinator == nil {
		return CheckoutTextAnswer{Unserved: unserved}, nil
	}
	describes, err := coordinator.routeDescribesTheWorkingCopy(ctx)
	if err != nil {
		return CheckoutTextAnswer{Served: true}, err
	}
	if !describes {
		return CheckoutTextAnswer{Unserved: searchUnservedIndexing}, nil
	}
	lookEpoch, err := coordinator.lookEpoch(ctx)
	if err != nil {
		return CheckoutTextAnswer{Served: true}, err
	}
	// Stamped before the searcher is prepared, so the searcher limits never
	// take a just-built index for an unused one.
	coordinator.noteTextUse(l.clock())
	bound, _ := l.searchActivationWait()
	searcher, err := coordinator.textSearcher(ctx)
	// No lock and no route lease is held between two attempts.
	for err == errTextRouteChanged && pauseBefore(ctx, since.Add(bound)) {
		searcher, err = coordinator.textSearcherAttempt(ctx, true, buildTextIndex)
	}
	if err == errCheckoutTextUnavailable || err == errTextRouteChanged {
		if coordinator.lifetimeContext().Err() != nil {
			return CheckoutTextAnswer{}, nil
		}
		return CheckoutTextAnswer{Unserved: searchUnservedIndexing}, nil
	}
	if err != nil {
		return CheckoutTextAnswer{Served: true}, err
	}
	if q.Regexp != nil {
		return CheckoutTextAnswer{
			Matches:   searcher.GrepRegexpPaths(q.Regexp, extractRegexLiterals(q.Query), q.PathPrefixes, q.Limit),
			Served:    true,
			LookEpoch: lookEpoch,
		}, nil
	}
	return CheckoutTextAnswer{
		Matches:   searcher.GrepPaths(q.Query, q.PathPrefixes, q.Limit),
		Served:    true,
		LookEpoch: lookEpoch,
	}, nil
}

// RecoveredTextOwner looks up the scope of paths recovered from the lower
// tree before a dedicated base was published. A batch shares one immutable
// corpus, but loses its evidence as soon as the searcher moves or is dropped.
func (l *CheckoutLifecycle) RecoveredTextOwner(route store_sqlite.CheckoutRoute, repo string) func(rel string) *graph.Node {
	if l == nil {
		return nil
	}
	c, _, _ := l.textCoordinatorState(route.CheckoutID)
	if c == nil || c.repoPrefix != repo {
		return nil
	}
	c.textMu.Lock()
	defer c.textMu.Unlock()
	state := &c.textState
	corpus := state.corpus
	if state.servingRoute != route || corpus.commit.lineage.BaseGenerationID != 0 || len(corpus.commit.recovered) == 0 {
		return nil
	}
	if state.recoveryRevoked == nil {
		state.recoveryRevoked = new(atomic.Bool)
	}
	revoked, lifetime := state.recoveryRevoked, c.lifetimeContext()
	owner := &graph.Node{RepoPrefix: repo, WorkspaceID: c.workspaceID, ProjectID: c.projectID}
	return func(rel string) *graph.Node {
		// recoverTextPaths retains git ls-tree's path order.
		if _, found := slices.BinarySearch(corpus.commit.recovered, rel); !found || !corpus.has(rel) || revoked.Load() || lifetime.Err() != nil {
			return nil
		}
		return owner
	}
}

// Callers hold textMu when replacing or dropping the serving corpus.
func (s *checkoutTextState) revokeRecovery() {
	if s.recoveryRevoked != nil {
		s.recoveryRevoked.Store(true)
		s.recoveryRevoked = nil
	}
}

// checkoutTextResumeWait bounds how long a text search waits for a checkout's
// coordinator to come up and look at the files before it reports that nothing
// serves the checkout. For an unchanged tree that look is one git status and
// builds nothing (settledWithoutBuild), so the wait normally ends well inside
// it.
const checkoutTextResumeWait = 5 * time.Second

// checkoutTextResumePoll is how often that wait looks at the registry, and the
// pause before a search tries again on a route that keeps changing.
const checkoutTextResumePoll = 10 * time.Millisecond

// pauseBefore waits checkoutTextResumePoll. It returns false at once when that
// would last beyond until.
func pauseBefore(ctx context.Context, until time.Time) bool {
	if !time.Now().Add(checkoutTextResumePoll).Before(until) {
		return false
	}
	select {
	case <-ctx.Done():
	case <-time.After(checkoutTextResumePoll):
	}
	return true
}

// coordinatorForText returns the coordinator that serves checkoutID's text
// search, or nil and, when there is one, the reason nothing will (a clause a
// refusal appends to "nothing indexes its working copy for text search").
//
// Graph reads of a parked checkout are answered from its route, but its text
// searcher sits in the restart slot with no coordinator to serve it, and a use
// resumes the coordinator asynchronously (NoteCheckoutUse starts
// ActivateCheckout and returns). A text search that is the first read after a
// park would otherwise be refused while the resume it just started is still
// running. So a checkout that is parked, being parked, or being activated is
// waited for, up to checkoutTextResumeWait or the caller's deadline.
//
// A routed checkout left dormant at startup, or stopped with its route kept,
// normally has a start on the way: the request's own use began it in the
// background (NoteCheckoutUse). When that use started nothing, because the
// daemon's own start is not over or a start of this checkout failed a moment
// ago, the search starts the checkout itself if it qualifies: ready, served
// automatically, and with a route that serves both slots
// (searchCatalogVerdict). Any other checkout with no coordinator is refused at
// once with no reason. The live-coordinator cap never refuses this activation:
// the park loop makes room by parking an idle checkout, or the daemon runs over
// the cap.
//
// A search never fights a deliberate stop. A checkout that is retiring, being
// demoted or moved to another primary, being untracked or already untracked,
// or a lifecycle that is shutting down, answers at once with the reason and
// starts nothing. The stop is checked before the activation, inside its
// admission and at its install (fenceActivation), and again after every poll,
// so one that lands mid-wait returns its reason rather than the coordinator.
//
// The wait starts at most one activation of its own. When the checkout stops
// being on its way (the activation ended without installing a coordinator,
// and no park or parked record will bring one), the wait ends at once with
// the recorded start failure instead of running out the bound.
//
// A coordinator serves only once the route describes files it has looked at
// itself (textUnchecked). The route it starts with is from before a restart or
// a park: a file committed or saved since then is not in its file list, so an
// answer from it would miss the file without a word. The same bound covers
// that first look, and running out of it is a refusal, never an answer from
// the old list. The first cycle may be queued behind another worktree's
// background build, so the search moves it forward, once. When the look takes
// longer than the bound, only the first search waits for all of it; the ones
// after it are refused at once until the look is done (textWaitSpent).
func (l *CheckoutLifecycle) coordinatorForText(ctx context.Context, checkoutID string) (*CheckoutCoordinator, string) {
	coordinator, resume, coming := l.textCoordinatorState(checkoutID)
	if coordinator != nil && !coordinator.textUnchecked.Load() {
		return coordinator, ""
	}
	bound, on := l.searchActivationWait()
	if !on {
		return coordinator, ""
	}
	if coordinator == nil {
		if stop := l.searchStopInMemory(checkoutID); stop != "" {
			return nil, stop
		}
		qualifies, stop := l.searchCatalogVerdict(ctx, checkoutID)
		if stop != "" {
			return nil, stop
		}
		if !coming && !qualifies {
			return nil, ""
		}
	}
	kicked := false
	kick := func(reason string) string {
		kicked = true
		if activateForTextSearch(l, checkoutID, reason) {
			return ""
		}
		// ActivateCheckout refuses only a closing lifecycle or a fenced
		// checkout; a fence that has lifted since is the closing case too.
		if stop := l.searchStopInMemory(checkoutID); stop != "" {
			return stop
		}
		return searchUnservedClosing
	}
	advanced := false
	advance := func() {
		if coordinator != nil && !advanced {
			advanced = true
			activateForTextSearch(l, checkoutID, "text search before the first look at the files")
		}
	}
	switch {
	case coordinator != nil:
		advance()
		if coordinator.textWaitSpent.Load() {
			return nil, searchUnservedIndexing
		}
	case resume:
		if why := kick("text search on a parked checkout"); why != "" {
			return nil, why
		}
	case !coming:
		if why := kick("text search on a routed checkout with no coordinator"); why != "" {
			return nil, why
		}
	}
	deadline := time.NewTimer(bound)
	defer deadline.Stop()
	poll := time.NewTicker(checkoutTextResumePoll)
	defer poll.Stop()
	expired := func() string {
		if coordinator != nil {
			return searchUnservedIndexing
		}
		return searchWaitExpired(ctx, bound)
	}
	for {
		select {
		case <-ctx.Done():
			return nil, expired()
		case <-deadline.C:
			if coordinator != nil {
				coordinator.textWaitSpent.Store(true)
			}
			return nil, expired()
		case <-poll.C:
		}
		if stop := l.searchStopInMemory(checkoutID); stop != "" {
			return nil, stop
		}
		coordinator, resume, coming = l.textCoordinatorState(checkoutID)
		if coordinator != nil && !coordinator.textUnchecked.Load() {
			if stop := l.searchStopNow(ctx, checkoutID); stop != "" {
				return nil, stop
			}
			return coordinator, ""
		}
		advance()
		if coordinator == nil && !coming {
			// Nothing will bring a coordinator back: a stop landed, or the
			// activation ended without installing one. Waiting out the bound
			// would not change either.
			if stop := l.searchStopNow(ctx, checkoutID); stop != "" {
				return nil, stop
			}
			return nil, l.searchStartFailure(checkoutID)
		}
		if resume && !kicked {
			if why := kick("text search on a parked checkout"); why != "" {
				return nil, why
			}
		}
	}
}

// noteTextLook ends the wait of coordinatorForText once out left the route
// describing files this coordinator looked at itself. A working tree that is
// still being built in batches does not count: the route lacks the files of
// the batches to come.
func (c *CheckoutCoordinator) noteTextLook(out CheckoutCycle) {
	if out.Err == nil && (out.RebaseDeferred || out.DirtyGenerationID > 0 && out.DirtyBatchRemaining == 0) {
		c.textUnchecked.Store(false)
	}
}

// lookEpoch returns the epoch of the route that the first search after the
// first look reads. Views selected before the look have a smaller one if the
// look moved the route, and views selected later never do.
func (c *CheckoutCoordinator) lookEpoch(ctx context.Context) (int64, error) {
	if epoch := c.textLookEpoch.Load(); epoch >= 0 {
		return epoch, nil
	}
	route, _, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil {
		return 0, fmt.Errorf("indexer: read the route of checkout %q: %w", c.checkoutID, err)
	}
	c.textLookEpoch.CompareAndSwap(-1, route.RouteEpoch)
	return c.textLookEpoch.Load(), nil
}

// textCoordinatorState reads checkoutID's registered coordinator; when there
// is none, coming reports that one is on its way back (a park in progress, a
// parked record, an on-demand activation, or a started loop not installed
// yet), and resume that a parked record has no activation consuming it.
func (l *CheckoutLifecycle) textCoordinatorState(checkoutID string) (coordinator *CheckoutCoordinator, resume, coming bool) {
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	if coordinator = l.coordinators[checkoutID]; coordinator != nil || l.coordinatorClosing {
		return coordinator, false, false
	}
	_, parked := l.parked[checkoutID]
	_, activating := l.coordinatorActivating[checkoutID]
	coming = parked || l.parking[checkoutID] != nil || activating || l.runningLocked(checkoutID)
	return nil, parked && !activating, coming
}

// routeDescribesTheWorkingCopy reports whether some routed layer of this
// checkout describes the bytes on its root.
//
// The working-tree slot is that layer. A coordinator withdraws it whenever the
// commit slot moves under it (checkout_coordinator.go, moveCommitSlot and
// clearDirtySlot both flip the route to RoutePending with
// DirtyGenerationID = 0), and a view materialized in that window is the commit
// layer alone: graphview's MaterializeCheckout appends the dirty generation
// only when the route names one, and it serves a pending route. Searching this
// root for that view would answer with the working copy's uncommitted lines,
// which the committed tree the caller is reading does not contain — so nothing
// serves it, and the caller is told that rather than shown them.
//
// A checkout with no route at all is refused too, and this arm is the reason
// the gate is a predicate on the route rather than on the generation: an
// unrouted checkout has published nothing, so there is no evidence that any
// layer describes what is on the root. The only production caller reaches
// this through a materialized view, which cannot exist without a route
// (graphview's Materializer.route refuses an unrouted checkout with
// CodeCheckoutInaccessible), so no live request loses an answer here — and a
// future caller that arrives without one gets a refusal rather than a raw
// working-copy answer that no view vouches for.
func (c *CheckoutCoordinator) routeDescribesTheWorkingCopy(ctx context.Context) (bool, error) {
	route, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil {
		return false, fmt.Errorf("indexer: read the route of checkout %q: %w", c.checkoutID, err)
	}
	if !found {
		return false, nil
	}
	return route.DirtyGenerationID > 0, nil
}

// Reasons the checkout searcher is rebuilt over its whole corpus instead of
// patched path by path. Every other key change is a patch.
const (
	// textRebuildFirstUse: the coordinator has no searcher yet.
	textRebuildFirstUse = viewmetrics.CheckoutRebuildFirstUse
	// textRebuildNoRoute: the checkout has no route, or its route names no
	// working-tree layer, so there is no manifest to diff against.
	textRebuildNoRoute = "no_route"
	// textRebuildCommitMoved: the route's commit generation changed and the
	// two committed and dirty layers cannot prove a common patch basis.
	textRebuildCommitMoved = viewmetrics.CheckoutRebuildCommitMoved
	// textRebuildCommitMovedLarge: the proved patch can touch too much of
	// the checkout to favor reusing the searcher.
	textRebuildCommitMovedLarge = viewmetrics.CheckoutRebuildCommitMovedLarge
	// textRebuildCommitMovedAlias: some postings may depend on the target of
	// an admitted alias, whose bytes can move without changing the alias path.
	textRebuildCommitMovedAlias = viewmetrics.CheckoutRebuildCommitMovedAlias
	// textRebuildNoManifest: the routed working-tree chain, or the one the
	// searcher was built over, has no resolvable input manifest.
	textRebuildNoManifest = viewmetrics.CheckoutRebuildNoManifest
)

// Small moves always qualify when their possible changed-path set is proved.
// On larger corpora, allow patching up to one quarter of committed paths.
const textCommitPatchMinimumLimit = 50

// textRouteAttempts bounds how often textSearcher re-reads a route that moved
// while its generations were being pinned, the materializer's own retry. These
// attempts follow each other at once; SearchCheckoutText adds later ones.
const textRouteAttempts = 4

// buildTextIndex is trigram.Build; tests replace it to change a route during a
// build.
var buildTextIndex = trigram.Build

var (
	errTextRouteChanged        = errors.New("checkout route or cached searcher changed during text preparation")
	errCheckoutTextUnavailable = errors.New("checkout text became unavailable during search preparation")
)

// checkoutTextState is what the checkout's searcher was last built or patched
// to describe. It lives under textMu with the searcher itself.
type checkoutTextState struct {
	recoveryRevoked *atomic.Bool
	// routed records that the searcher was composed over a route; commit
	// and dirty are that route's generations.
	routed bool
	commit int64
	dirty  int64
	epoch  int64
	// servingRoute is the exact publication a replacement may adopt.
	servingRoute store_sqlite.CheckoutRoute
	// corpus is the repo-relative path set the searcher indexes.
	corpus textCorpusSet
	// commitSide caches the last commit-side inventory read. The serving
	// corpus separately retains the commit claims used by its searcher.
	commitSide textCommitCorpus
	// manifest is the resolved input manifest of the routed working-tree
	// chain the searcher describes; hasManifest is false when there was
	// none to resolve, which forces the next change to a rebuild.
	manifest    resolvedManifest
	hasManifest bool

	// claims caches the file claims of the generations in the routed stack
	// (cachedLayerClaims).
	claims map[int64][]textClaim

	stats checkoutTextStats
	// An in-progress full build owns this token. Only that builder closes
	// it, and waiters observe completion outside textMu.
	buildDone chan struct{}

	// skipPatch is a test seam: a path it reports is left out of a patch,
	// which is how a test proves the delta-equals-rebuild check can fail.
	skipPatch func(rel string) bool
}

// checkoutTextStats counts what the checkout searcher has done since the
// coordinator started: full rebuilds by reason, and patches with the paths
// each touched.
type checkoutTextStats struct {
	Rebuilds     map[string]int
	Patches      int
	PathsUpdated int
	PathsRemoved int
	// Last describes the most recent key change: the rebuild reason, or
	// "patch"; LastPaths is the corpus size for a rebuild and the number
	// of paths a patch touched.
	Last      string
	LastPaths int
}

// textSearchStats returns a copy of the searcher's counters.
func (c *CheckoutCoordinator) textSearchStats() checkoutTextStats {
	c.textMu.Lock()
	defer c.textMu.Unlock()
	out := c.textState.stats
	out.Rebuilds = make(map[string]int, len(c.textState.stats.Rebuilds))
	for reason, n := range c.textState.stats.Rebuilds {
		out.Rebuilds[reason] = n
	}
	return out
}

// textSearcher returns the checkout's trigram searcher, bringing it up to the
// checkout's current working tree and route first.
//
// The searcher is keyed by the last sampled working-tree fingerprint and the
// route's commit and working-tree generations. On a key change it is patched,
// not rebuilt: the routed chain's resolved input manifest is diffed against the
// manifest the searcher was last brought to, and every path whose admitted
// input changed — plus every path that entered or left the corpus — is
// re-read (trigram.Searcher.Update) or dropped (Remove). A rebuild over the
// whole corpus happens on first use, when evidence is missing, or when a
// commit move's change set is too large to patch (textRebuild*).
//
// The route is part of the key because the cycle records a new fingerprint
// before it builds: a search in between keeps the published state it has, and
// the publication that follows changes the key and brings the patch.
//
// Patches are serialized under textMu. Full rebuilds reserve one flight per
// checkout and run outside the lock. A search already running against the
// searcher when a patch lands sees each file either before or after it, and
// every candidate line is verified against the bytes on disk.
func (c *CheckoutCoordinator) textSearcher(ctx context.Context) (*trigram.Searcher, error) {
	for attempt := range textRouteAttempts {
		searcher, err := c.textSearcherAttempt(ctx, attempt > 0, buildTextIndex)
		if err != errTextRouteChanged {
			return searcher, err
		}
	}
	return nil, errTextRouteChanged
}

func (c *CheckoutCoordinator) textSearcherAttempt(ctx context.Context, retry bool, build func(string, []string) *trigram.Searcher) (*trigram.Searcher, error) {
	fingerprint := c.dirtyKey()
	route, routed, lease, err := c.pinTextRoute(ctx)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	if retry && (!routed || route.DirtyGenerationID <= 0) {
		return nil, errCheckoutTextUnavailable
	}
	key := fingerprint
	if routed {
		key = fmt.Sprintf("%s|%d|%d", fingerprint, route.CommitGenerationID, route.DirtyGenerationID)
	}

	c.textMu.Lock()
	if c.textIndex != nil && c.textKey == key {
		searcher := c.textIndex
		c.textMu.Unlock()
		return searcher, nil
	}
	if done := c.textState.buildDone; done != nil {
		return nil, c.waitCheckoutTextBuild(ctx, done)
	}
	defer c.textMu.Unlock()
	if c.textIndex == nil && c.adoptCheckoutText(ctx, route, fingerprint, key) {
		return c.textIndex, nil
	}
	chain := c.textChain(ctx, route, routed)
	corpus, err := c.textCorpus(ctx, route, routed, chain)
	if err != nil {
		return nil, err
	}
	manifest, hasManifest := c.textChainManifest(ctx, chain)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	state := &c.textState
	reason := ""
	switch {
	case c.textIndex == nil:
		reason = textRebuildFirstUse
	case !routed || route.DirtyGenerationID <= 0:
		reason = textRebuildNoRoute
	case state.commit != route.CommitGenerationID && c.textIndex.HasPathAliases():
		reason = textRebuildCommitMovedAlias
	case !hasManifest || !state.hasManifest:
		reason = textRebuildNoManifest
	}
	var changed map[string]struct{}
	var rebuildPaths []string
	if reason == "" {
		changed = textChangedPaths(state, corpus, manifest)
		if !state.routed || state.commit != route.CommitGenerationID {
			proven := c.canPatchTextCommit(state, corpus, manifest)
			var delta []LayerPathChange
			oldTree, newTree := state.corpus.commit.tree, corpus.commit.tree
			comparedTrees := proven && oldTree != newTree
			if comparedTrees {
				// The new route lease stays live. The serving corpus retained
				// the old claims and immutable tree OID even if it was retired.
				oldSearcher, oldKey, oldEpoch := c.textIndex, c.textKey, state.epoch
				c.textMu.Unlock()
				delta, err = diffTreeChanges(ctx, c.root, oldTree, newTree)
				c.textMu.Lock()
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				current, found, routeErr := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
				if routeErr != nil {
					return nil, routeErr
				}
				if c.textIndex == nil || !found || current.DirtyGenerationID <= 0 {
					return nil, errCheckoutTextUnavailable
				}
				if current != route || c.dirtyKey() != fingerprint || c.textIndex != oldSearcher || c.textKey != oldKey || state.epoch != oldEpoch || state.buildDone != nil {
					return nil, errTextRouteChanged
				}
				if c.store.AtGeneration(0).PayloadInputRevision() != corpus.commit.baseRevision {
					state.commitSide = textCommitCorpus{}
					return nil, errTextRouteChanged
				}
				proven = err == nil
			}
			if !proven {
				reason = textRebuildCommitMoved
			} else {
				addTextCommitChanges(state.corpus, corpus, delta, changed)
				if len(changed) > max(textCommitPatchMinimumLimit, len(corpus.commit.paths)/4) {
					reason = textRebuildCommitMovedLarge
				}
			}
			if comparedTrees {
				if reason != "" {
					rebuildPaths = corpus.paths()
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
		}
	}
	var rebuilt *trigram.Searcher
	if reason != "" {
		if !routed || route.DirtyGenerationID <= 0 {
			return nil, errCheckoutTextUnavailable
		}
		if rebuildPaths == nil {
			rebuildPaths = corpus.paths()
		}
		rebuilt, err = c.buildCheckoutText(ctx, route, fingerprint, corpus.commit.baseRevision, rebuildPaths, build)
		if err != nil {
			return nil, err
		}
		// Serialize the final install with Cancel's coordinator revocation.
		// The ordinary cache-hit and incremental paths do not take this lock.
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.sourceMutationsClosing || c.lifetimeContext().Err() != nil {
			return nil, errCheckoutTextUnavailable
		}
		if c.dirtyFingerprint != fingerprint {
			return nil, errTextRouteChanged
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	state.revokeRecovery()
	if c.textIndex != nil {
		viewmetrics.Count(viewmetrics.CheckoutSearcherInvalidatedTotal)
	}
	if state.stats.Rebuilds == nil {
		state.stats.Rebuilds = map[string]int{}
	}
	if reason != "" {
		c.textIndex = rebuilt
		viewmetrics.Count(viewmetrics.CheckoutSearcherBuiltTotal)
		viewmetrics.Count(viewmetrics.CheckoutSearcherRebuildTotal, reason)
		state.stats.Rebuilds[reason]++
		state.stats.Last, state.stats.LastPaths = reason, len(rebuildPaths)
	} else {
		updated, removed := c.patchTextSearcher(state, corpus, changed)
		state.stats.Patches++
		state.stats.PathsUpdated += updated
		state.stats.PathsRemoved += removed
		state.stats.Last, state.stats.LastPaths = "patch", updated+removed
	}
	state.routed = routed
	state.commit, state.dirty, state.epoch = route.CommitGenerationID, route.DirtyGenerationID, route.RouteEpoch
	state.servingRoute = route
	state.corpus = corpus
	state.manifest, state.hasManifest = manifest, hasManifest
	c.textKey = key
	c.textLive.Store(true)
	return c.textIndex, nil
}

// waitCheckoutTextBuild releases textMu before waiting on a selected build.
func (c *CheckoutCoordinator) waitCheckoutTextBuild(ctx context.Context, done <-chan struct{}) error {
	c.textMu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.lifetimeContext().Done():
		return errCheckoutTextUnavailable
	case <-done:
		return errTextRouteChanged
	}
}

// buildCheckoutText holds textMu on entry and return. The caller retains its
// route lease throughout construction and publication.
func (c *CheckoutCoordinator) buildCheckoutText(ctx context.Context, route store_sqlite.CheckoutRoute, fingerprint string, revision store_sqlite.PayloadInputRevision, paths []string, build func(string, []string) *trigram.Searcher) (*trigram.Searcher, error) {
	if c.lifetimeContext().Err() != nil {
		return nil, errCheckoutTextUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state := &c.textState
	done := make(chan struct{})
	state.buildDone = done
	defer func() {
		if state.buildDone == done {
			state.buildDone = nil
		}
		close(done)
	}()
	previous, key, epoch := c.textIndex, c.textKey, state.epoch
	built := func() *trigram.Searcher {
		c.textMu.Unlock()
		defer c.textMu.Lock()
		return build(c.root, paths)
	}()
	if c.lifetimeContext().Err() != nil || state.buildDone != done {
		return nil, errCheckoutTextUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	current, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil {
		return nil, err
	}
	if !found || current.DirtyGenerationID <= 0 {
		return nil, errCheckoutTextUnavailable
	}
	if current != route || c.dirtyKey() != fingerprint || c.textIndex != previous || c.textKey != key || state.epoch != epoch {
		return nil, errTextRouteChanged
	}
	if c.store.AtGeneration(0).PayloadInputRevision() != revision {
		// Every write to the main checkout's graph counts as a change, and
		// while it is indexed or enriched they follow each other closely. Only
		// its list of files matters here: the text comes from the worktree.
		state.commitSide = textCommitCorpus{}
		now, err := c.textCorpus(ctx, route, true, c.textChain(ctx, route, true))
		if err != nil {
			return nil, err
		}
		if !slices.Equal(now.paths(), paths) {
			return nil, errTextRouteChanged
		}
	}
	return built, nil
}

// textChangedPaths finds differences in the resolved dirty input and claims.
func textChangedPaths(state *checkoutTextState, corpus textCorpusSet, manifest resolvedManifest) map[string]struct{} {
	changed := map[string]struct{}{}
	for p, next := range manifest.entries {
		if prev, ok := state.manifest.entries[p]; !ok || !manifestEntriesEqual(prev, next) {
			changed[p] = struct{}{}
		}
	}
	for p := range state.manifest.entries {
		if _, ok := manifest.entries[p]; !ok {
			changed[p] = struct{}{}
		}
	}
	for p := range corpus.dirty {
		if corpus.has(p) != state.corpus.has(p) {
			changed[p] = struct{}{}
		}
	}
	for p := range state.corpus.dirty {
		if corpus.has(p) != state.corpus.has(p) {
			changed[p] = struct{}{}
		}
	}
	return changed
}

func (c *CheckoutCoordinator) canPatchTextCommit(state *checkoutTextState, corpus textCorpusSet, manifest resolvedManifest) bool {
	previous, next := state.corpus.commit, corpus.commit
	if !previous.stableBase || !next.stableBase || previous.baseRevision != next.baseRevision || previous.lineage != next.lineage {
		return false
	}
	// A file can disappear from the primary on disk without a write to
	// generation zero. Neither the tree diff nor the claims cover that move.
	if !slices.Equal(previous.recovered, next.recovered) {
		return false
	}
	// A dirty policy includes the HEAD tree. Bind each persisted manifest to
	// that tree under the same current policy before comparing their entries.
	oldPolicy, newPolicy := previous.lineage, next.lineage
	oldPolicy.TreeOID, newPolicy.TreeOID = previous.tree, next.tree
	return state.manifest.policy == c.builder.dirtyManifestPolicyDigest(oldPolicy) && manifest.policy == c.builder.dirtyManifestPolicyDigest(newPolicy)
}

// addTextCommitChanges uses the exact Git tree delta for bytes and the file
// claims for corpus membership. A changed path can produce no graph payload.
func addTextCommitChanges(previous, next textCorpusSet, delta []LayerPathChange, changed map[string]struct{}) {
	for _, change := range delta {
		if previous.has(change.Path) || next.has(change.Path) {
			changed[change.Path] = struct{}{}
		}
	}
	for _, claims := range [][]textClaim{previous.commit.claims, next.commit.claims} {
		for _, claim := range claims {
			if previous.has(claim.rel) != next.has(claim.rel) {
				changed[claim.rel] = struct{}{}
			}
		}
	}
}

// patchTextSearcher reloads changed paths still in the corpus and removes
// paths that left it. The caller has proved the complete changed-path set.
func (c *CheckoutCoordinator) patchTextSearcher(state *checkoutTextState, corpus textCorpusSet, changed map[string]struct{}) (updated, removed int) {
	for _, p := range sortedTextPaths(changed) {
		if state.skipPatch != nil && state.skipPatch(p) {
			continue
		}
		if corpus.has(p) {
			c.textIndex.Update(p)
			updated++
			continue
		}
		if state.corpus.has(p) {
			c.textIndex.Remove(p)
			removed++
		}
	}
	return updated, removed
}

// textCorpusSet is a checkout's text corpus as two halves: the commit side
// (the base inventory with the commit generation's claims) and the
// working-tree chain's claims over it, true for a path a generation puts in
// and false for one it takes out. The newest claim on a path wins.
type textCorpusSet struct {
	commit textCommitCorpus
	dirty  map[string]bool
}

// textCommitCorpus owns the exact folded inventory and its patch evidence.
// The evidence can outlive the generation whose immutable claims it copied.
type textCommitCorpus struct {
	generation   int64
	paths        map[string]struct{}
	claims       []textClaim
	recovered    []string
	lineage      GenerationIdentity
	tree         string
	baseRevision store_sqlite.PayloadInputRevision
	stableBase   bool
}

// has reports whether the corpus holds rel.
func (s textCorpusSet) has(rel string) bool {
	if present, claimed := s.dirty[rel]; claimed {
		return present
	}
	_, held := s.commit.paths[rel]
	return held
}

// paths lists the corpus in ascending order.
func (s textCorpusSet) paths() []string {
	out := make([]string, 0, len(s.commit.paths)+len(s.dirty))
	for rel := range s.commit.paths {
		if present, claimed := s.dirty[rel]; claimed && !present {
			continue
		}
		out = append(out, rel)
	}
	for rel, present := range s.dirty {
		if _, held := s.commit.paths[rel]; present && !held {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

// pinTextRoute reads the checkout's route and holds a lease on every
// generation the corpus is composed from — the commit generation and the
// routed working-tree chain — for as long as the caller reads them, the way
// the materializer pins a view: pin, then confirm the route did not move, and
// retry a bounded number of times when it did. An unrouted checkout pins
// nothing. The returned lease is never nil.
func (c *CheckoutCoordinator) pinTextRoute(ctx context.Context) (store_sqlite.CheckoutRoute, bool, *graphview.Lease, error) {
	for attempt := 0; ; attempt++ {
		route, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
		if err != nil {
			return store_sqlite.CheckoutRoute{}, false, nil, fmt.Errorf("indexer: read the route of checkout %q: %w", c.checkoutID, err)
		}
		if !found || c.leases == nil {
			return route, found, nil, nil
		}
		ids := []int64{}
		if route.CommitGenerationID > 0 {
			ids = append(ids, route.CommitGenerationID)
		}
		if route.DirtyGenerationID > 0 {
			ids = append(ids, c.dirtyChainMembers(ctx, route.DirtyGenerationID)...)
		}
		lease := c.leases.Acquire(ids...)
		current, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
		if err != nil {
			lease.Release()
			return store_sqlite.CheckoutRoute{}, false, nil, fmt.Errorf("indexer: read the route of checkout %q: %w", c.checkoutID, err)
		}
		if found && current == route {
			return route, true, lease, nil
		}
		lease.Release()
		if attempt+1 >= textRouteAttempts {
			return store_sqlite.CheckoutRoute{}, false, nil, errTextRouteChanged
		}
	}
}

// textChain lists the routed working-tree chain oldest first: the generation
// that stands on the commit generation, then each child up to the routed top.
// A route with no working-tree layer has no chain.
func (c *CheckoutCoordinator) textChain(ctx context.Context, route store_sqlite.CheckoutRoute, routed bool) []int64 {
	if !routed || route.DirtyGenerationID <= 0 {
		return nil
	}
	chain := c.dirtyChainMembers(ctx, route.DirtyGenerationID)
	slices.Reverse(chain)
	return chain
}

// textChainManifest resolves the input manifests of a working-tree chain,
// oldest first, into the chain's dirty state (resolveChainLinks). It reports
// false when the chain is empty or any link's manifest is missing, of another
// version, or under another policy. Unlike loadDirtyChainManifest it does not
// refuse a chain whose closure was truncated: that decides whether a build may
// stack on the chain, not which bytes the working copy holds.
func (c *CheckoutCoordinator) textChainManifest(ctx context.Context, chain []int64) (resolvedManifest, bool) {
	if len(chain) == 0 {
		return resolvedManifest{}, false
	}
	links := make([]chainManifestLink, 0, len(chain))
	for _, generationID := range chain {
		meta, entries, found, err := c.store.AtGeneration(generationID).InputManifest(ctx)
		if err != nil {
			return resolvedManifest{}, false
		}
		links = append(links, chainManifestLink{Meta: meta, Entries: entries, OK: found})
	}
	resolved, reason := resolveChainLinks(links...)
	if reason != "" {
		return resolvedManifest{}, false
	}
	return resolved, true
}

// noteDirtyFingerprint records the working tree the cycle just sampled.
//
// It does not rebuild, and it does not drop what is cached: a rebuild costs a
// pass over the checkout and only a search needs one. The recorded fingerprint
// is the invalidation — the next search finds the cached searcher keyed to a
// tree that has moved and brings it up to the current one.
func (c *CheckoutCoordinator) noteDirtyFingerprint(fingerprint string) {
	c.mu.Lock()
	c.dirtyFingerprint = fingerprint
	c.mu.Unlock()
}

// noteTextUse records that a search used the checkout's searcher at now.
func (c *CheckoutCoordinator) noteTextUse(now time.Time) {
	if c == nil {
		return
	}
	at := now.UnixNano()
	for {
		prev := c.textUsedAt.Load()
		if prev >= at || c.textUsedAt.CompareAndSwap(prev, at) {
			return
		}
	}
}

// dirtyKey is the working tree the searcher is keyed by: the fingerprint of
// the last sample a cycle took, which covers the checkout's HEAD commit and
// every path it differs from it by. A coordinator that has not run a cycle yet
// has no fingerprint, and the searcher it builds is re-keyed by the first one.
func (c *CheckoutCoordinator) dirtyKey() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dirtyFingerprint
}

// releaseTextSearcher drops the built index. It runs when the coordinator
// stops, so the searcher lives exactly as long as the checkout it describes.
func (c *CheckoutCoordinator) releaseTextSearcher() {
	c.textMu.Lock()
	c.textIncoming.Store(nil)
	state := &c.textState
	if destination := c.textDestination.Swap(nil); destination != nil &&
		c.textIndex != nil && state.buildDone == nil &&
		graphview.RouteReady(state.servingRoute) && state.servingRoute.GraphID == destination.owner.primary.GraphID {
		destination.snapshot.Store(&checkoutTextSnapshot{
			index:       c.textIndex,
			key:         c.textKey,
			route:       state.servingRoute,
			corpus:      state.corpus,
			manifest:    state.manifest,
			hasManifest: state.hasManifest,
			configHash:  c.configHash,
			usedAt:      c.textUsedAt.Load(),
		})
	}
	c.dropTextIndexLocked()
	c.textMu.Unlock()
}

// dropTextIndexLocked forgets the built index and the state it was keyed to,
// keeping the counters. The next search rebuilds from first use. Callers hold
// textMu.
func (c *CheckoutCoordinator) dropTextIndexLocked() {
	c.textState.revokeRecovery()
	c.textIndex = nil
	c.textKey = ""
	stats, skip := c.textState.stats, c.textState.skipPatch
	c.textState = checkoutTextState{stats: stats, skipPatch: skip}
	c.textLive.Store(false)
}

// textCorpus is the repo-relative file set the checkout's working tree
// presents to a search: the base corpus for this repository with the routed
// layers' file claims applied over it, bottom layer first — the commit
// generation, then every generation of the working-tree chain (chain, oldest
// first) up to the routed top.
//
// It is the composition the view's reader performs, expressed as paths, and
// it follows the reader's visibility rules. A replace claim puts the path in —
// which is how a file the branch added, and which the base corpus has never
// seen, becomes searchable — and a delete claim takes it out, so a file the
// checkout removed cannot match through the base corpus's copy of it. A
// context claim hides nothing: the generation read the path for other files'
// sake and the layer beneath still speaks for it. Every chain member counts: a
// chained child claims only its own delta, so a file added lower in the chain
// and untouched since is claimed by the lower generation alone.
//
// The commit side is composed once per commit generation and cached on the
// searcher's state; the chain's claims are read per generation through the
// claim cache, so a new child costs one generation's file claims.
//
// A checkout with no route yet is searched over the base corpus's paths alone.
// The bytes still come from the checkout root, so the answer is about the right
// working copy; what it cannot yet see is a path only the layers know about.
// Callers hold textMu.
func (c *CheckoutCoordinator) textCorpus(ctx context.Context, route store_sqlite.CheckoutRoute, routed bool, chain []int64) (textCorpusSet, error) {
	state := &c.textState
	commit := state.commitSide
	if !routed || route.CommitGenerationID <= 0 || commit.generation != route.CommitGenerationID {
		base := c.store.AtGeneration(0)
		revision := base.PayloadInputRevision()
		rows, err := base.FileMetasForRepoContext(ctx, c.repoPrefix)
		if err != nil {
			return textCorpusSet{}, fmt.Errorf("indexer: read the base file inventory of %q: %w", c.repoPrefix, err)
		}
		commit = textCommitCorpus{paths: make(map[string]struct{}, len(rows)), baseRevision: revision}
		for _, row := range rows {
			if rel, owned := builderRelPath(c.repoPrefix, row.FilePath); owned {
				commit.paths[rel] = struct{}{}
			}
		}
		state.commitSide = textCommitCorpus{}
		if routed && route.CommitGenerationID > 0 {
			row, found, err := c.catalog.GetViewGeneration(ctx, route.CommitGenerationID)
			if err != nil {
				return textCorpusSet{}, fmt.Errorf("indexer: read text corpus generation %d: %w", route.CommitGenerationID, err)
			}
			if found && validGitOID(row.LowerViewFingerprint) {
				if err := c.recoverTextPaths(ctx, row, &commit); err != nil {
					if ctx.Err() != nil {
						return textCorpusSet{}, err
					}
					// Best effort: the search still covers every other file.
					c.logger.Warn("checkout text search: files the main checkout has lost are left out",
						zap.String("checkout", c.checkoutID), zap.Error(err))
				}
			}
			if parentID, err := c.borrowedCommitParentID(ctx, row, found); err != nil {
				return textCorpusSet{}, err
			} else if parentID > 0 {
				parentClaims, err := c.cachedLayerClaims(ctx, parentID, nil)
				if err != nil {
					return textCorpusSet{}, err
				}
				foldTextClaims(commit.paths, parentClaims)
			}
			claims, err := c.cachedLayerClaims(ctx, route.CommitGenerationID, nil)
			if err != nil {
				return textCorpusSet{}, err
			}
			commit.generation = route.CommitGenerationID
			commit.claims = claims
			foldTextClaims(commit.paths, claims)
			if found && row.GraphID == route.GraphID && row.OwnerKind == checkoutLayerOwnerKind && row.GenerationKind == CommitLayerGenerationKind &&
				servableGeneration(row.State) && validGitOID(row.TreeOID) && validGitOID(row.LowerViewFingerprint) && row.DependencyRevision != "" {
				commit.tree = row.TreeOID
				commit.lineage = GenerationIdentity{
					GraphID:              row.GraphID,
					BaseGenerationID:     row.BaseGenerationID,
					LowerViewFingerprint: row.LowerViewFingerprint,
					ConfigHash:           row.ConfigHash,
					ExtractorVersions:    row.ExtractorVersions,
					ResolverVersion:      row.ResolverVersion,
					DependencyRevision:   row.DependencyRevision,
				}
				commit.stableBase = base.PayloadInputRevision() == revision
			}
			state.commitSide = commit
		}
	}
	dirty := map[string]bool{}
	for _, generationID := range chain {
		claims, err := c.cachedLayerClaims(ctx, generationID, chain)
		if err != nil {
			return textCorpusSet{}, err
		}
		for _, claim := range claims {
			dirty[claim.rel] = !claim.gone
		}
	}
	return textCorpusSet{commit: commit, dirty: dirty}, nil
}

// Keep generation zero's disk-only files (including submodules and explicit
// includes). A missing entry can also mean an exclusion, so only reconsider
// paths absent from the primary on disk. Use the layer's exact lower tree:
// a stored base can be sparse, borrowed, or not yet published at first use.
func (c *CheckoutCoordinator) recoverTextPaths(ctx context.Context, row store_sqlite.ViewGeneration, commit *textCommitCorpus) error {
	graph, found, err := c.catalog.GetDedicatedGraph(ctx, row.GraphID)
	if err != nil || !found {
		return err
	}
	primary, found, err := c.catalog.GetCheckout(ctx, graph.OwnerCheckoutID)
	if err != nil || !found {
		return err
	}
	listed, err := gitcmd.RunNoLazy(ctx, c.root, "ls-tree", "-r", "--name-only", "-z", row.LowerViewFingerprint)
	if err != nil {
		return fmt.Errorf("indexer: list the checkout's base tree: %w", err)
	}
	var probe *Indexer
	for entry := range bytes.SplitSeq(listed, []byte{0}) {
		if _, indexed := commit.paths[string(entry)]; indexed || len(entry) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel := string(entry)
		path, ok := absWithinRoot(primary.RootPath, rel)
		if !ok {
			continue
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if probe == nil {
			probe = New(c.store, c.builder.Registry, c.builder.Config, c.logger)
			defer probe.Close()
			probe.SetRootPath(c.root)
		}
		if skip, ok := probe.PathIndexability(rel); ok && !skip.Skipped {
			commit.paths[rel] = struct{}{}
			commit.recovered = append(commit.recovered, rel)
		}
	}
	return nil
}

func (c *CheckoutCoordinator) borrowedCommitParentID(ctx context.Context, row store_sqlite.ViewGeneration, found bool) (int64, error) {
	if !found || row.BaseGenerationID <= 0 {
		return 0, nil
	}
	baseRow, baseFound, err := c.catalog.GetViewGeneration(ctx, row.BaseGenerationID)
	if err != nil || !baseFound || baseRow.GenerationKind != CommitLayerGenerationKind {
		return 0, err
	}
	return baseRow.GenerationID, nil
}

// textClaim is one path a generation claims, as the text corpus folds it:
// present (a replace claim) or gone (a delete claim).
type textClaim struct {
	rel  string
	gone bool
}

// applyLayerClaims folds one routed generation's file claims into the path set.
func (c *CheckoutCoordinator) applyLayerClaims(generationID int64, paths map[string]struct{}) error {
	claims, err := c.loadLayerClaims(context.Background(), generationID)
	if err != nil {
		return err
	}
	foldTextClaims(paths, claims)
	return nil
}

// loadLayerClaims reads one generation's file claims through
// graphview.GenerationLayer, so the corpus follows the reader's ownership
// rules exactly and a generation the reader would refuse to compose is refused
// here too. A context path is not a claim (FilePaths leaves it out).
func (c *CheckoutCoordinator) loadLayerClaims(ctx context.Context, generationID int64) ([]textClaim, error) {
	layer, err := graphview.NewGenerationLayerContext(ctx, c.store.AtGeneration(generationID))
	if err != nil {
		return nil, fmt.Errorf("indexer: open generation %d: %w", generationID, err)
	}
	var claims []textClaim
	for _, graphPath := range layer.FilePaths() {
		rel, owned := builderRelPath(c.repoPrefix, graphPath)
		if !owned {
			continue
		}
		claims = append(claims, textClaim{rel: rel, gone: layer.IsTombstone(graphPath)})
	}
	return claims, nil
}

// cachedLayerClaims is loadLayerClaims through the searcher's per-generation
// cache. A published generation's claims never change, so a layer is read
// once for as long as it stays in the routed stack; keep, when not nil, is the
// working-tree chain being composed, and every other cached generation is
// forgotten. Callers hold textMu.
func (c *CheckoutCoordinator) cachedLayerClaims(ctx context.Context, generationID int64, keep []int64) ([]textClaim, error) {
	state := &c.textState
	if state.claims == nil {
		state.claims = map[int64][]textClaim{}
	}
	if keep != nil {
		for id := range state.claims {
			if id != generationID && !slices.Contains(keep, id) {
				delete(state.claims, id)
			}
		}
	}
	if claims, ok := state.claims[generationID]; ok {
		return claims, nil
	}
	claims, err := c.loadLayerClaims(ctx, generationID)
	if err != nil {
		return nil, err
	}
	state.claims[generationID] = claims
	return claims, nil
}

// foldTextClaims applies one generation's claims over the layers beneath it.
func foldTextClaims(paths map[string]struct{}, claims []textClaim) {
	for _, claim := range claims {
		if claim.gone {
			delete(paths, claim.rel)
			continue
		}
		paths[claim.rel] = struct{}{}
	}
}

// sortedTextPaths returns a path set in ascending order, the order a searcher
// is built in so docID order is path order.
func sortedTextPaths(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for rel := range set {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}
