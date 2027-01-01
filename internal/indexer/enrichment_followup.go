package indexer

import (
	"context"
	"errors"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// Enrichment after publication.
//
// A working-tree edit publishes and flips its route without the semantic
// enrichment stage. Its generation records graph.semantic incomplete with
// graphview.ReasonDeferredToFollowup (and, holding a changed function body,
// graph.similarity the same way, clone_carry.go). Once the checkout has been
// quiet for enrichmentFollowupQuiet, one follow-up builds a working-tree
// generation over the routed top: the owed paths forced into its change set
// (content unchanged), enrichment on, and clone rows recomputed when
// similarity is owed (RecomputeDerivedPaths). It is published and flipped
// like any edit, if the route still names the top it was built over.
//
// Nothing about the debt is stored beyond those producer rows and the
// generations' file masks: derivedDebt reads it off the routed chain
// bottom-up, so a restart, an undo, a fold and a HEAD move follow from the
// one rule. A view counts a deferred or failed layer satisfied when complete
// layers above it cover its paths (graphview.followupSatisfied). A fold drops
// the rows of the layers that are satisfied within it; it has one row for all
// its paths, so a debt still open on one of them becomes a debt on all of them.
//
// An edit that enriches in its own build owes the same debt when its Go pass
// was cut short (unfinishedGoPassReason). It then schedules a follow-up even
// with GORTEX_ENRICHMENT_FOLLOWUP off, and the checkout's edits defer their
// enrichment until that debt is paid.
//
// No edit waits for a follow-up: the follow-up takes the build lane at
// background priority and yields to the checkout's foreground work
// (yieldToForeground); an edit that arrives while it builds cancels it, and
// the edit's own follow-up owes, and later enriches, the same paths. A cycle
// of this checkout that needs the lane, with a ticket or without one (a
// filesystem edit, the poll), cancels it and keeps it out until the cycle ends
// (holdFollowups), and a build the working tree moved under is not repeated
// at once (followupTreeMoved).

// enrichmentFollowupQuiet is how long the checkout must have had no
// foreground activity before a follow-up starts. Two seconds: an editor's
// save bursts and an agent's multi-file edits arrive well under a second
// apart, so a burst finishes before its follow-up starts and pays for one
// follow-up layer; an agent working at its usual pace (about five seconds
// between edits) leaves three seconds after the quiet period, enough for the
// follow-up of an ordinary file (0.3-1 s of go/types) to land before the next
// edit.
const enrichmentFollowupQuiet = 2 * time.Second

// enrichmentFollowupStarveAfter and enrichmentFollowupStarvedQuiet are the
// guard against starvation. Under steady editing whose gaps never reach the
// quiet period, the debt only grows; once its oldest path has been owed this
// long, the follow-up waits only enrichmentFollowupStarvedQuiet. It still runs
// at background priority and yields to the next edit, so it never blocks one:
// a checkout edited without any half-second pause keeps its debt, marked,
// until the first such pause (or a fold, which carries the marker).
const (
	enrichmentFollowupStarveAfter  = 30 * time.Second
	enrichmentFollowupStarvedQuiet = 500 * time.Millisecond
)

// followupProducers are the producers a follow-up completes. Never
// graph.resolution.local or graph.incoming_edges: an older binary reads those
// as a truncated closure and refuses to chain on the generation.
var followupProducers = []graphview.CapabilityID{graphview.CapSemantic, graphview.CapSimilarity}

// enrichmentFollowupEnabled reports whether working-tree edits defer their
// semantic enrichment to a follow-up. Off until the owner switches the
// default (GORTEX_ENRICHMENT_FOLLOWUP=on enables it): with it off every edit
// enriches inside its own build, as before.
func enrichmentFollowupEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GORTEX_ENRICHMENT_FOLLOWUP"))) {
	case "1", "on", "true", "yes":
		return true
	}
	return false
}

// A broken clone corpus is unlikely to change between settled cycles. Limit
// rebuilds of the same routed generation, but allow a repair in place to be
// picked up even if the checkout never moves. No retry timer is needed.
var errCloneProjectionIntegrity = errors.New("clone projection integrity check failed")

const cloneProjectionRetryDelay = time.Minute

// errFollowupRefused ends a follow-up that has nothing to publish: the
// workspace cap refused its Go pass, no other language's pass ran and no clone
// rows were owed. Its generation would only lengthen the chain; the debt stands
// for the follow-up of the next edit.
var errFollowupRefused = errors.New("the workspace cap refused the follow-up's Go pass")

// errFollowupYieldedToCycle is the cancellation cause of a follow-up that gave
// way to a cycle of its own checkout (holdFollowups).
var errFollowupYieldedToCycle = errors.New("the follow-up gave way to a cycle of its checkout")

// enrichmentFollowup is a coordinator's follow-up schedule, not its debt.
type enrichmentFollowup struct {
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	// yieldBuild cancels the build of the running follow-up, queued for the
	// lane or holding it; nil outside of one.
	yieldBuild context.CancelFunc
	// cycle is open while a cycle of the checkout keeps follow-ups out
	// (holdFollowups), and closed when it ends; nil without one.
	cycle chan struct{}
	// movedOnce is set when the last follow-up ended followupTreeMoved and
	// asked for the next one itself; that one does not ask again.
	movedOnce bool
	// again is set when a follow-up was asked for while one ran: the running
	// one reschedules when it ends.
	again bool
	wg    sync.WaitGroup
	stats EnrichmentFollowupStats

	cloneFailureTop int64
	cloneRetryAfter time.Time
	// motionAt is when a working-tree build last found the tree moving under
	// it (noteBuildMotion); zero once a follow-up has caught up with every
	// such build. While it is set, edits defer their enrichment.
	motionAt time.Time
	// contractDemandAt records owned attempt deferral for this checkout,
	// separately from byte movement. It lasts until a follow-up pays its debt.
	contractDemandAt time.Time
	// recoveredDebt is set when a build that ran its enrichment still owes it
	// (noteOwedEnrichment), and restored from persisted deferred producer rows
	// when a route is reused after restart, without inventing a cancellation
	// cause.
	recoveredDebt bool

	// quiet is a test seam: the quiet interval (<0: none, 0: the default).
	quiet time.Duration
	// manual is a test seam: no follow-up is scheduled after a cycle; the
	// test runs runEnrichmentFollowup itself.
	manual atomic.Bool
	// admitted is a test seam: it runs once a follow-up holds the lane,
	// before it reads what is owed, with the follow-up's context.
	admitted func(context.Context)
}

// EnrichmentFollowupStats counts what the follow-ups of one checkout did.
type EnrichmentFollowupStats struct {
	Started, Landed, Canceled, HeadMoved, TreeMoved, NotNeeded, Refused, Failed int
	// LastPaths is how many paths the last landed follow-up enriched.
	LastPaths int
}

// DerivedDebt is what a checkout owes one producer: the graph paths published
// without its data, and when the oldest generation owing them was created.
type DerivedDebt struct {
	Paths []string
	Since time.Time
}

// derivedDebtLayer is one generation of a routed chain as the derivation reads
// it: the paths its file masks cover and its rows of the follow-up producers.
type derivedDebtLayer struct {
	generation int64
	createdAt  time.Time
	// covered is the paths the generation replaces; deleted the paths it
	// removes (nothing is owed for a file that is gone).
	covered []string
	deleted []string
	rows    map[string]store_sqlite.ProducerCompleteness
}

// derivedDebt is the debt of a routed chain, per producer, bottom-up:
//
//	debt[p] = debt[p] − deleted(g)   always (a removed file owes nothing)
//	debt[p] = debt[p] − covered(g)   when g records p complete, or failed in a
//	                                 way a retry would repeat
//	debt[p] = debt[p] ∪ covered(g)   when g records p incomplete with the token
//	debt[p] unchanged                otherwise (no row, or incomplete for good)
//
// covered(g) rather than the manifest's changed paths: a delta re-derives
// dependents it did not change, and they are published without enrichment
// just as the edited file is. A generation incomplete for good (a sparse
// generation's similarity, the corpus reason) neither adds nor clears.
func derivedDebt(layers []derivedDebtLayer) map[graphview.CapabilityID]DerivedDebt {
	out := map[graphview.CapabilityID]DerivedDebt{}
	for _, producer := range followupProducers {
		owed := map[string]time.Time{}
		for _, g := range layers {
			for _, p := range g.deleted {
				delete(owed, p)
			}
			row, ok := g.rows[string(producer)]
			if !ok {
				continue
			}
			switch {
			case row.State == store_sqlite.ProducerStateComplete,
				row.State == store_sqlite.ProducerStateIncomplete && row.Reason == graphview.ReasonGoTypecheckFailed:
				for _, p := range g.covered {
					delete(owed, p)
				}
			case row.State == store_sqlite.ProducerStateIncomplete && row.Reason == graphview.ReasonDeferredToFollowup:
				for _, p := range g.covered {
					if _, already := owed[p]; !already {
						owed[p] = g.createdAt
					}
				}
			}
		}
		if len(owed) == 0 {
			continue
		}
		d := DerivedDebt{}
		for p, at := range owed {
			d.Paths = append(d.Paths, p)
			if d.Since.IsZero() || at.Before(d.Since) {
				d.Since = at
			}
		}
		sort.Strings(d.Paths)
		out[producer] = d
	}
	return out
}

// derivedDebtLayers reads a routed working-tree chain, oldest first.
func (c *CheckoutCoordinator) derivedDebtLayers(ctx context.Context, top int64) ([]derivedDebtLayer, error) {
	chain := c.dirtyChainMembers(ctx, top)
	slices.Reverse(chain)
	out := make([]derivedDebtLayer, 0, len(chain))
	for _, id := range chain {
		handle := c.store.AtGeneration(id)
		rows, err := handle.ProducerStates()
		if err != nil {
			return nil, err
		}
		masks, err := handle.FileMasksContext(ctx)
		if err != nil {
			return nil, err
		}
		layer := derivedDebtLayer{generation: id, rows: map[string]store_sqlite.ProducerCompleteness{}}
		for _, r := range rows {
			layer.rows[r.Producer] = r
		}
		for _, m := range masks {
			if m.Mode == store_sqlite.OwnershipDelete {
				layer.deleted = append(layer.deleted, m.FilePath)
				continue
			}
			layer.covered = append(layer.covered, m.FilePath)
		}
		if row, found, err := c.catalog.GetViewGeneration(ctx, id); err == nil && found {
			layer.createdAt = time.Unix(row.CreatedAt, 0)
		}
		out = append(out, layer)
	}
	return out, nil
}

// PendingDerived reports, per producer, the paths the checkout's routed
// working-tree chain publishes without their derived data (the debt a
// follow-up owes), and the routed top they stand under. Empty when nothing is
// owed. It is what an answer's rider reads (semantic_pending and the clone
// equivalent): SemanticPending and SemanticComplete below.
func (c *CheckoutCoordinator) PendingDerived(ctx context.Context) (map[graphview.CapabilityID]DerivedDebt, int64, error) {
	if c == nil || c.catalog == nil {
		return nil, 0, nil
	}
	route, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil || !found || route.State != store_sqlite.RouteActive || route.DirtyGenerationID <= 0 {
		return nil, 0, err
	}
	layers, err := c.derivedDebtLayers(ctx, route.DirtyGenerationID)
	if err != nil {
		return nil, 0, err
	}
	return derivedDebt(layers), route.DirtyGenerationID, nil
}

// SemanticPending is the rider's semantic_pending: the graph paths whose
// go/types facts are owed, and since when. Empty when nothing is owed.
func (c *CheckoutCoordinator) SemanticPending(ctx context.Context) (DerivedDebt, error) {
	debt, _, err := c.PendingDerived(ctx)
	if err != nil {
		return DerivedDebt{}, err
	}
	return debt[graphview.CapSemantic], nil
}

// SemanticComplete is the rider's semantic_complete for an answer whose
// scope touches paths: false when any of them is owed. A nil scope asks about
// the whole checkout.
func (c *CheckoutCoordinator) SemanticComplete(ctx context.Context, paths []string) (bool, error) {
	pending, err := c.SemanticPending(ctx)
	if err != nil {
		return false, err
	}
	if len(pending.Paths) == 0 {
		return true, nil
	}
	if paths == nil {
		return false, nil
	}
	owed := make(map[string]struct{}, len(pending.Paths))
	for _, p := range pending.Paths {
		owed[p] = struct{}{}
	}
	for _, p := range paths {
		if _, ok := owed[p]; ok {
			return false, nil
		}
	}
	return true, nil
}

// EnrichmentFollowupStats reports what this checkout's follow-ups did.
func (c *CheckoutCoordinator) EnrichmentFollowupStats() EnrichmentFollowupStats {
	if c == nil {
		return EnrichmentFollowupStats{}
	}
	c.followup.mu.Lock()
	defer c.followup.mu.Unlock()
	return c.followup.stats
}

// defersEnrichment reports whether this checkout's working-tree edits publish
// without their semantic enrichment: always with the follow-up switched on,
// and otherwise while the working tree moves under its builds
// (enrichmentDeferredByMotion).
func (c *CheckoutCoordinator) defersEnrichment() bool {
	return c != nil && c.builder != nil && c.builder.Semantic != nil && (enrichmentFollowupEnabled() || c.enrichmentDeferredByMotion() || c.enrichmentDeferredForContract() || c.recoveredEnrichmentDebt())
}

func (c *CheckoutCoordinator) noteContractDemandDeferral() {
	c.followup.mu.Lock()
	c.followup.contractDemandAt = time.Now()
	c.followup.mu.Unlock()
}

func (c *CheckoutCoordinator) enrichmentDeferredForContract() bool {
	c.followup.mu.Lock()
	defer c.followup.mu.Unlock()
	return !c.followup.contractDemandAt.IsZero()
}

func (c *CheckoutCoordinator) recoveredEnrichmentDebt() bool {
	c.followup.mu.Lock()
	defer c.followup.mu.Unlock()
	return c.followup.recoveredDebt
}

func (c *CheckoutCoordinator) recoverEnrichmentDebt(ctx context.Context) {
	if c.defersEnrichment() || c.builder == nil || c.builder.Semantic == nil {
		return
	}
	if debt, _, err := c.PendingDerived(ctx); err == nil && len(debt) > 0 {
		c.noteOwedEnrichment()
	}
}

// noteOwedEnrichment records that the checkout owes a follow-up although no
// setting or movement defers its enrichment.
func (c *CheckoutCoordinator) noteOwedEnrichment() {
	c.followup.mu.Lock()
	c.followup.recoveredDebt = true
	c.followup.mu.Unlock()
}

func (c *CheckoutCoordinator) resumeEnrichmentAfterCycle(ctx context.Context, out CheckoutCycle) {
	if out.Err != nil || out.Rescheduled || out.Deferred || out.DirtyGenerationID <= 0 {
		return
	}
	if !out.DirtyBuilt {
		// A preflight can inherit an exact route without entering reconcile
		// or flipping a reuse slot. Persisted known deferred debt is still owed.
		c.recoverEnrichmentDebt(ctx)
	}
	c.scheduleEnrichmentFollowup()
}

// A queued OR running fill owns the promised projection. Wait without the
// build lane; context cancellation and the scheduler's live interest bound
// the wait. Another checkout's interest never delays this debt.
func (c *CheckoutCoordinator) awaitContractWork(ctx context.Context) error {
	ticker := time.NewTicker(dirtyChainCompactionYieldPoll)
	defer ticker.Stop()
	for c.pendingContractWork() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return ctx.Err()
}

// Enrichment deferred by motion.
//
// The enrichment stage loads the changed files' packages and their imports
// from the working copy, after the parse and beyond what the build's content
// proof records, so the prepublish fence confirms an enriched build by change
// stamps alone (buildContentProof.noteUnscopedReader): a save to any file it
// may have read, while it runs or before the fence, tears the build. Under a
// sustained edit stream that is nearly every build, and the route stops
// advancing. So once a working-tree build of this checkout finds the tree
// moving under it (torn by the fence or the pass, published as a sample the
// tree had already left, or abandoned by the watcher), its edits publish
// without enrichment, marked as owed (graphview.ReasonDeferredToFollowup),
// exactly as with the follow-up switched on. The follow-up enriches the owed
// paths once the checkout and its working tree have both been quiet for the
// follow-up's window; landing with no motion since it began ends the
// deferral, and the next edit enriches in its own build again.

// noteBuildMotion records that a working-tree build found the tree moving
// under it. Without a semantic manager there is nothing to defer.
func (c *CheckoutCoordinator) noteBuildMotion() {
	if c == nil || c.builder == nil || c.builder.Semantic == nil {
		return
	}
	c.followup.mu.Lock()
	c.followup.motionAt = time.Now()
	c.followup.mu.Unlock()
}

// enrichmentDeferredByMotion reports whether the tree has moved under a build
// since the last follow-up caught up.
func (c *CheckoutCoordinator) enrichmentDeferredByMotion() bool {
	c.followup.mu.Lock()
	defer c.followup.mu.Unlock()
	return !c.followup.motionAt.IsZero()
}

// settleBuildMotion ends the deferral when no build has found the tree moving
// since began, the start of a follow-up that left nothing owed.
func (c *CheckoutCoordinator) settleBuildMotion(began time.Time) {
	c.followup.mu.Lock()
	if !c.followup.motionAt.After(began) {
		c.followup.motionAt = time.Time{}
	}
	c.followup.mu.Unlock()
}

// awaitTreeQuiet waits until the checkout's watcher has reported no change
// for quiet, polling at dirtyChainCompactionYieldPoll. A checkout without a
// watcher has nothing to wait for.
func (c *CheckoutCoordinator) awaitTreeQuiet(ctx context.Context, quiet time.Duration) error {
	ticker := time.NewTicker(dirtyChainCompactionYieldPoll)
	defer ticker.Stop()
	for {
		c.motion.mu.Lock()
		last := c.motion.lastEvent
		c.motion.mu.Unlock()
		if last.IsZero() || time.Since(last) >= quiet {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// scheduleEnrichmentFollowup starts the follow-up worker for a cycle that
// published a deferred edit. One runs at a time; a request while it runs is
// remembered and served when it ends. A closed coordinator schedules nothing.
func (c *CheckoutCoordinator) scheduleEnrichmentFollowup() {
	if !c.defersEnrichment() || c.followup.manual.Load() {
		return
	}
	f := &c.followup
	lifetime := c.lifetimeContext()
	f.mu.Lock()
	if lifetime.Err() != nil {
		f.mu.Unlock()
		return
	}
	if f.running {
		f.again = true
		f.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(lifetime)
	f.running, f.cancel = true, cancel
	f.wg.Add(1)
	f.mu.Unlock()
	go func() {
		defer f.wg.Done()
		defer cancel()
		for {
			c.runEnrichmentFollowup(ctx)
			f.mu.Lock()
			again := f.again && ctx.Err() == nil
			f.again = false
			if !again {
				f.running, f.cancel = false, nil
				f.mu.Unlock()
				return
			}
			f.mu.Unlock()
		}
	}()
}

// waitEnrichmentFollowups waits for the running follow-up (a test seam and a
// shutdown step).
func (c *CheckoutCoordinator) waitEnrichmentFollowups() {
	if c != nil {
		c.followup.wg.Wait()
	}
}

// cancelEnrichmentFollowup stops a running follow-up (the coordinator is
// closing).
func (c *CheckoutCoordinator) cancelEnrichmentFollowup() {
	if c == nil {
		return
	}
	c.followup.mu.Lock()
	cancel := c.followup.cancel
	c.followup.again = false
	c.followup.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// EnrichmentFollowupOutcome is what one follow-up attempt did.
type EnrichmentFollowupOutcome string

const (
	followupLanded    EnrichmentFollowupOutcome = "landed"
	followupNotNeeded EnrichmentFollowupOutcome = "not_needed"
	followupCanceled  EnrichmentFollowupOutcome = "canceled"
	followupHeadMoved EnrichmentFollowupOutcome = "head_moved"
	// followupTreeMoved: the working tree changed under the build, which was
	// refused. The debt stands, and the worker comes back for it once, after
	// the quiet waits. A second refusal leaves it to the next cycle or poll,
	// which schedules a follow-up whether it builds or finds nothing to do
	// (resumeEnrichmentAfterCycle).
	followupTreeMoved  EnrichmentFollowupOutcome = "tree_moved"
	followupRefused    EnrichmentFollowupOutcome = "refused"
	followupFailed     EnrichmentFollowupOutcome = "failed"
	followupBackingOff EnrichmentFollowupOutcome = "backing_off"
)

// runEnrichmentFollowup waits for quiet, derives the routed chain's debt and,
// when anything is owed, builds, publishes and routes one follow-up over the
// routed top. It returns what it did.
func (c *CheckoutCoordinator) runEnrichmentFollowup(ctx context.Context) EnrichmentFollowupOutcome {
	if c.enrichmentDeferredForContract() || c.recoveredEnrichmentDebt() {
		if err := c.awaitContractWork(ctx); err != nil {
			return c.noteFollowup(followupCanceled, 0, 0, time.Time{}, err)
		}
	}
	if err := c.awaitCycleEnd(ctx); err != nil {
		return c.noteFollowup(followupCanceled, 0, 0, time.Time{}, err)
	}
	quiet := c.followup.quiet
	if quiet == 0 {
		quiet = enrichmentFollowupQuiet
		if debt, _, err := c.PendingDerived(ctx); err == nil {
			for _, d := range debt {
				if !d.Since.IsZero() && time.Since(d.Since) >= enrichmentFollowupStarveAfter {
					quiet = enrichmentFollowupStarvedQuiet
				}
			}
		}
	}
	if err := c.awaitForegroundQuiet(ctx, quiet); err != nil {
		return c.noteFollowup(followupCanceled, 0, 0, time.Time{}, err)
	}
	// Deferred because the tree was moving: the follow-up's own enrichment
	// reads the working copy too, so it waits for the tree to settle as well.
	if c.enrichmentDeferredByMotion() {
		if err := c.awaitTreeQuiet(ctx, quiet); err != nil {
			return c.noteFollowup(followupCanceled, 0, 0, time.Time{}, err)
		}
	}
	started := time.Now()
	outcome := c.runEnrichmentFollowupBuild(ctx, started)
	if (c.enrichmentDeferredForContract() || c.recoveredEnrichmentDebt()) && (outcome == followupLanded || outcome == followupNotNeeded) {
		if debt, _, err := c.PendingDerived(ctx); err == nil && len(debt) == 0 {
			c.followup.mu.Lock()
			if !c.followup.contractDemandAt.After(started) {
				c.followup.contractDemandAt = time.Time{}
				c.followup.recoveredDebt = false
			}
			c.followup.mu.Unlock()
		}
	}
	if c.enrichmentDeferredByMotion() && (outcome == followupLanded || outcome == followupNotNeeded) {
		// The deferral ends only when nothing is owed any more: a debt the
		// follow-up could not take (a chain at its bound) is still the
		// next follow-up's, which only a deferring edit schedules.
		if debt, _, err := c.PendingDerived(ctx); err == nil && len(debt) == 0 {
			c.settleBuildMotion(started)
		}
	}
	return outcome
}

// runEnrichmentFollowupBuild is runEnrichmentFollowup once the checkout is
// quiet: it takes the lane, derives the debt and builds the follow-up.
func (c *CheckoutCoordinator) runEnrichmentFollowupBuild(ctx context.Context, started time.Time) (outcome EnrichmentFollowupOutcome) {
	ctx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(nil) }
	defer cancel()
	c.followup.mu.Lock()
	if c.followup.cycle != nil {
		// A cycle began during the quiet wait. The worker waits for its end.
		c.followup.again = true
		c.followup.mu.Unlock()
		return c.noteFollowup(followupCanceled, 0, 0, time.Time{}, nil)
	}
	c.followup.yieldBuild = func() { cancelCause(errFollowupYieldedToCycle) }
	// This follow-up reads what is owed from here on, so it serves every
	// request made until now, the one of the cycle it waited for included.
	// Only a cancellation gives the request back. One that ends failed,
	// head_moved, backing_off or tree_moved a second time has used it up:
	// nothing is lost, because the debt stands and the next cycle or poll
	// asks again.
	woken := c.followup.again
	c.followup.again = false
	c.followup.mu.Unlock()
	defer func() {
		c.followup.mu.Lock()
		defer c.followup.mu.Unlock()
		c.followup.yieldBuild = nil
		switch {
		case outcome == followupCanceled:
			// A canceled follow-up served no request. And the cycle it gave
			// way to need not publish anything, so the worker itself comes
			// back for the debt once the cycle has ended.
			if woken || errors.Is(context.Cause(ctx), errFollowupYieldedToCycle) {
				c.followup.again = true
			}
		case outcome == followupTreeMoved && !c.followup.movedOnce:
			// No cycle need follow: git sees a change to a file that indexing
			// excludes, and the watcher does not report it. For the same
			// reason the tree can look quiet while it keeps changing, so the
			// worker comes back only once.
			c.followup.movedOnce, c.followup.again = true, true
		default:
			c.followup.movedOnce = false
		}
	}()
	// A canceled context cuts the reads below short as well as the build: a
	// chain read in part owes nothing, and a lookup fails. Only a follow-up
	// that landed did so whatever happened to its context since.
	note := func(outcome EnrichmentFollowupOutcome, top int64, paths int, err error) EnrichmentFollowupOutcome {
		if outcome != followupLanded && ctx.Err() != nil {
			outcome, err = followupCanceled, nil
		}
		return c.noteFollowup(outcome, top, paths, started, err)
	}
	release, err := c.gate.AcquirePromotable(ctx, ViewBuildBackground, nil)
	if err != nil {
		return note(followupFailed, 0, 0, err)
	}
	defer release()
	stop, _ := c.yieldToForeground(ctx, cancel)
	defer stop()
	defer c.gate.NoteHolder(ViewBuildLaneHolder{
		Kind: "enrichment_followup", CheckoutID: c.checkoutID,
		Priority: viewBuildPriorityLabel(ViewBuildBackground),
	})()
	if c.followup.admitted != nil {
		c.followup.admitted(ctx)
	}

	route, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil || !found || route.State != store_sqlite.RouteActive || route.DirtyGenerationID <= 0 {
		return note(followupNotNeeded, 0, 0, err)
	}
	top := route.DirtyGenerationID
	c.followup.mu.Lock()
	backingOff := c.followup.cloneFailureTop == top && time.Now().Before(c.followup.cloneRetryAfter)
	c.followup.mu.Unlock()
	if backingOff {
		return followupBackingOff
	}
	layers, err := c.derivedDebtLayers(ctx, top)
	if err != nil {
		return note(followupFailed, top, 0, err)
	}
	// Every owed path needs a mask. Only a deferred similarity row calls
	// for a composed-corpus pass, not a sparse layer's corpus limitation.
	owed := map[string]bool{}
	for producer, d := range derivedDebt(layers) {
		for _, p := range d.Paths {
			owed[p] = owed[p] || producer == graphview.CapSimilarity
		}
	}
	if len(owed) == 0 {
		return note(followupNotNeeded, top, 0, nil)
	}
	// Room for the follow-up and for the next edit: a follow-up never takes
	// the last slot, which would force the next edit to build direct. At the
	// bound the fold lands first and the next quiet period runs over it.
	if len(layers)+1 >= maxChainWalkDepth {
		return note(followupNotNeeded, top, len(owed), nil)
	}
	manifest, why := loadDirtyChainManifest(ctx, c.store, generationsOf(layers))
	if why != "" {
		return note(followupNotNeeded, top, len(owed), nil)
	}
	paths := make([]string, 0, len(owed))
	var clonePaths []string
	prefix := c.repoPrefix + "/"
	for p, similarity := range owed {
		if c.repoPrefix != "" {
			if !strings.HasPrefix(p, prefix) {
				continue
			}
			p = strings.TrimPrefix(p, prefix)
		}
		paths = append(paths, p)
		if similarity {
			clonePaths = append(clonePaths, p)
		}
	}
	sort.Strings(paths)
	sort.Strings(clonePaths)
	built, err := c.buildEnrichmentFollowup(ctx, route, dirtyParentSelection{Parent: top, Depth: len(layers), Manifest: manifest}, paths, clonePaths)
	if err != nil || built.GenerationID <= 0 {
		if built.contractDemandDeferred {
			// A new interest arrived after the wait. The canceled private
			// follow-up published nothing; its worker retries after the fill.
			c.followup.mu.Lock()
			c.followup.again = true
			c.followup.mu.Unlock()
			return note(followupCanceled, top, len(paths), nil)
		}
		if built.treeMoved {
			return note(followupTreeMoved, top, len(paths), nil)
		}
		if errors.Is(err, errFollowupRefused) {
			return note(followupRefused, top, len(paths), nil)
		}
		return note(followupFailed, top, len(paths), err)
	}
	if !c.installEnrichmentFollowup(ctx, top, built) {
		c.deferRetire(built.GenerationID, "enrichment follow-up over a moved head")
		return note(followupHeadMoved, top, len(paths), nil)
	}
	c.logger.Info("checkout coordinator: enrichment follow-up landed",
		zap.String("checkout", c.checkoutID), zap.Int64("generation", built.GenerationID),
		zap.Int64("parent", top), zap.Int("paths", len(paths)),
		zap.Float64("ms", float64(time.Since(started).Microseconds())/1000))
	return note(followupLanded, top, len(paths), nil)
}

// holdFollowups cancels the build of a running follow-up for a cycle of the
// same checkout that is about to queue for the lane, and keeps the next one out
// until the cycle calls resume. The caller holds cycleMu throughout, and
// installEnrichmentFollowup does not wait for that lock, so whatever a follow-up
// finished meanwhile could not be installed. It would only keep the cycle
// waiting: for the lane now, or for the lane a detached import has given up
// (importBuildLane) and needs again to publish. No install is under way: one
// that had begun held the lock, has finished and stands.
func (c *CheckoutCoordinator) holdFollowups() (resume func()) {
	f, ended := &c.followup, make(chan struct{})
	f.mu.Lock()
	f.cycle = ended
	f.movedOnce = false
	yield := f.yieldBuild
	f.mu.Unlock()
	if yield != nil {
		yield()
	}
	return func() {
		f.mu.Lock()
		f.cycle = nil
		f.mu.Unlock()
		close(ended)
	}
}

// awaitCycleEnd waits until no cycle of the checkout keeps follow-ups out.
func (c *CheckoutCoordinator) awaitCycleEnd(ctx context.Context) error {
	for {
		c.followup.mu.Lock()
		ended := c.followup.cycle
		c.followup.mu.Unlock()
		if ended == nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ended:
		}
	}
}

func generationsOf(layers []derivedDebtLayer) []int64 {
	out := make([]int64, len(layers))
	for i, l := range layers {
		out[i] = l.generation
	}
	return out
}

// noteFollowup counts and, unless landed (logged by the caller), logs one
// follow-up outcome.
func (c *CheckoutCoordinator) noteFollowup(outcome EnrichmentFollowupOutcome, top int64, paths int, started time.Time, err error) EnrichmentFollowupOutcome {
	c.followup.mu.Lock()
	s := &c.followup.stats
	if outcome != followupCanceled || !started.IsZero() {
		s.Started++
	}
	switch outcome {
	case followupLanded:
		s.Landed++
		s.LastPaths = paths
	case followupCanceled:
		s.Canceled++
	case followupHeadMoved:
		s.HeadMoved++
	case followupTreeMoved:
		s.TreeMoved++
	case followupNotNeeded:
		s.NotNeeded++
	case followupRefused:
		s.Refused++
	case followupFailed:
		s.Failed++
		if errors.Is(err, errCloneProjectionIntegrity) {
			c.followup.cloneFailureTop = top
			c.followup.cloneRetryAfter = time.Now().Add(cloneProjectionRetryDelay)
		}
	}
	c.followup.mu.Unlock()
	if outcome != followupLanded && outcome != followupNotNeeded && c.logger != nil {
		fields := []zap.Field{zap.String("checkout", c.checkoutID), zap.String("outcome", string(outcome)),
			zap.Int64("parent", top), zap.Int("paths", paths)}
		if !started.IsZero() {
			fields = append(fields, zap.Float64("ms", float64(time.Since(started).Microseconds())/1000))
		}
		if err != nil {
			fields = append(fields, zap.Error(err))
		}
		c.logger.Info("checkout coordinator: enrichment follow-up not published", fields...)
	}
	return outcome
}

// installEnrichmentFollowup routes built when the route still names the top
// it was built over (the flip half of installCompactedDirty). It takes the
// cycle lock without waiting: a cycle holding it is publishing an edit, whose
// own follow-up owes the same paths.
func (c *CheckoutCoordinator) installEnrichmentFollowup(ctx context.Context, top int64, built dirtyLayerBuild) bool {
	if ctx.Err() != nil || !c.cycleMu.TryLock() {
		return false
	}
	defer c.cycleMu.Unlock()
	route, found, err := c.catalog.GetCheckoutRoute(ctx, c.checkoutID)
	if err != nil || !found || route.State != store_sqlite.RouteActive || route.DirtyGenerationID != top {
		return false
	}
	if err := c.flip(ctx, &route, store_sqlite.RouteSlotDirty, built.GenerationID); err != nil {
		return false
	}
	c.retainDirty(ctx, built.Key, built.GenerationID)
	return true
}

// buildEnrichmentFollowup builds the follow-up over parent (the routed top):
// the working tree's state again, with paths forced into the change set,
// enrichment on and any deferred clone rows recomputed.
func (c *CheckoutCoordinator) buildEnrichmentFollowup(ctx context.Context, route store_sqlite.CheckoutRoute, parent dirtyParentSelection, paths, clonePaths []string) (dirtyLayerBuild, error) {
	commit, found, err := c.catalog.GetViewGeneration(ctx, route.CommitGenerationID)
	if err != nil || !found {
		return dirtyLayerBuild{}, err
	}
	return c.buildDirtyLayerAttempts(ctx, commit.GraphID, route.CommitGenerationID, parent, nil, "", func(req *DirtyLayerRequest) {
		req.deferEnrichment = false
		req.followupPaths = paths
		req.RecomputeDerivedPaths = clonePaths
		// A follow-up is one link over the top, never an import batch.
		req.importLarge = false
	})
}
