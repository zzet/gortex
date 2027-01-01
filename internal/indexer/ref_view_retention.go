package indexer

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Ref-view retention.
//
// A recently selected view keeps its generation for the full retention
// window, even above the count or indexed-byte limit. An unpointed ready
// payload cannot serve a cache hit: offer it for recovery regardless of age,
// before applying those limits oldest first. A remaining consumer keeps its
// payload charged even if the corresponding selector was evicted.
//
// Inventory reads can rule work out, not authorize it. Recheck selector and
// generation guards on the writer and leave reader leases to retirement.

// defaultRefViewRetentionPageSize matches store_sqlite.maxViewGenerationListing.
const defaultRefViewRetentionPageSize = 512

// RefViewRetention bounds the ref-view payload one graph keeps.
type RefViewRetention struct {
	// RetainInactive protects each selector after its last selection.
	// Any protected selector keeps the shared generation.
	RetainInactive time.Duration
	// MaxCachedGenerations caps how many ref-view generations one graph keeps.
	MaxCachedGenerations int
	// MaxBytesPerGraph caps the relative SQLite indexed-payload estimate
	// (store_sqlite.EstimateIndexedPayloadBytes: 3328 B/node + 256 B/edge).
	// Each physical ref-view generation, including ref-view ancestors, counts
	// once per graph; shared dedicated bases are excluded. Limits tuned for
	// raw source bytes may now evict inactive views sooner.
	MaxBytesPerGraph int64
}

// DefaultRefViewRetention returns the shipped bounds.
func DefaultRefViewRetention() RefViewRetention {
	return RefViewRetention{
		RetainInactive:       7 * 24 * time.Hour,
		MaxCachedGenerations: 32,
		MaxBytesPerGraph:     24 << 30,
	}
}

// withDefaults fills every unset bound from the shipped defaults. A zero bound
// is "not configured" rather than "collect everything": a cap of zero would
// evict a generation the moment it was published.
func (r RefViewRetention) withDefaults() RefViewRetention {
	out := DefaultRefViewRetention()
	if r.RetainInactive > 0 {
		out.RetainInactive = r.RetainInactive
	}
	if r.MaxCachedGenerations > 0 {
		out.MaxCachedGenerations = r.MaxCachedGenerations
	}
	if r.MaxBytesPerGraph > 0 {
		out.MaxBytesPerGraph = r.MaxBytesPerGraph
	}
	return out
}

// refViewInventoryEntry is the compact per-generation snapshot retained across
// discovery pages before retention policy evaluation.
type refViewInventoryEntry struct {
	held             bool
	generationID     int64
	baseGenerationID int64
	state            store_sqlite.ViewGenerationState
	sourceBytes      int64
	indexedBytes     int64
	priced           bool
	createdAt        int64
	publishedAt      int64
	selectors        []store_sqlite.RefViewPointer // oldest first; the newest protects the payload
}

// refViewGraphInventory holds one graph's complete non-in-flight ref-view
// generation inventory across all catalog pages, including unpointed entries.
type refViewGraphInventory struct {
	graphID       string
	entries       []refViewInventoryEntry
	pricingFailed bool
}

// refViewCandidate offers a guarded selector release or an unpointed payload.
type refViewCandidate struct {
	generationID int64
	state        store_sqlite.ViewGenerationState
	detachOnly   bool // a child or another fresh selector protects this payload
	refViewID    string
	routeEpoch   int64
	lastSelected int64
	// reason is empty for recovery, which is not a budget eviction.
	reason string
}

// Resolve cross-page selector moves before probing unpointed payloads.
// The generation pages already include indexed prices.
func (l *CheckoutLifecycle) collectRefViewInventory(ctx context.Context) ([]refViewGraphInventory, error) {
	if l == nil || l.catalog == nil {
		return nil, nil
	}
	inventory := retainedCostCatalog(l.store, l.catalog, ctx)
	inventories, err := l.collectRefViewInventoryWith(ctx, l.refViewRetentionPageSize, inventory.ListRefViewRetentionPage, inventory.ListRefViewPointersByGenerations)
	if err != nil {
		return nil, err
	}
	if err := l.markHeldRefViews(ctx, inventory, inventories); err != nil {
		return nil, err
	}
	return inventories, nil
}

func (e refViewInventoryEntry) needsRecovery() bool {
	return len(e.selectors) == 0 && (e.state == store_sqlite.ViewGenerationReady || e.state == store_sqlite.ViewGenerationSuperseded)
}

// Probe only unpointed payloads. An observed hold defers recovery until the
// next inventory; a miss never authorizes a write or physical deletion.
func (l *CheckoutLifecycle) markHeldRefViews(ctx context.Context, catalog *store_sqlite.Catalog, inventories []refViewGraphInventory) error {
	var ids []int64
	var pending []*refViewInventoryEntry
	flush := func() error {
		activeSince := max(int64(1), l.clock().Add(-refViewBuildLiveness).Unix())
		unheld, err := catalog.UnheldRefViewGenerations(ctx, ids, activeSince)
		if err != nil {
			return err
		}
		for _, entry := range pending {
			entry.held = !unheld[entry.generationID]
		}
		ids, pending = ids[:0], pending[:0]
		return nil
	}
	for _, inv := range inventories {
		for i := range inv.entries {
			entry := &inv.entries[i]
			if !entry.needsRecovery() {
				continue
			}
			ids = append(ids, entry.generationID)
			pending = append(pending, entry)
			if len(ids) == defaultRefViewRetentionPageSize {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	if len(ids) != 0 {
		return flush()
	}
	return nil
}

func refViewRetentionLimit(pageSize int) int {
	if pageSize <= 0 || pageSize > defaultRefViewRetentionPageSize {
		return defaultRefViewRetentionPageSize
	}
	return pageSize
}

func (l *CheckoutLifecycle) collectRefViewInventoryWith(
	ctx context.Context,
	pageSize int,
	listGenerations func(context.Context, int64, int) (store_sqlite.RefViewRetentionPage, error),
	listPointers func(context.Context, []int64) ([]store_sqlite.RefViewPointer, error),
) ([]refViewGraphInventory, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pageSize = refViewRetentionLimit(pageSize)
	inFlightSince := l.clock().Add(-refViewBuildLiveness).Unix()
	byGraph := map[string][]refViewInventoryEntry{}
	var before int64
	var pointerPages int
	var ids []int64
	var pricingErr error
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := listGenerations(ctx, before, pageSize)
		if err != nil {
			return nil, err
		}
		if len(page.Rows) == 0 {
			break
		}
		if page.PricingError != nil {
			pricingErr = page.PricingError
		}
		nextBefore := page.Rows[len(page.Rows)-1].GenerationID
		if nextBefore <= 0 || (before > 0 && nextBefore >= before) {
			return nil, fmt.Errorf("indexer: non-decreasing ref-view cursor %d -> %d", before, nextBefore)
		}
		before = nextBefore
		ids = slices.Grow(ids[:0], len(page.Rows))
		for i := range page.Rows {
			r := &page.Rows[i]
			if r.State == store_sqlite.ViewGenerationBuilding && (r.CreatedAt >= inFlightSince || (l.store != nil && l.store.PayloadBuildFlightActive(r.GenerationID))) {
				// A live build has neither a pointer nor a lease to fence retirement.
				r.GenerationID = 0
				continue
			}
			ids = append(ids, r.GenerationID)
		}
		if len(ids) > 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pointers, err := listPointers(ctx, ids)
			if err != nil {
				return nil, err
			}
			pointerPages++
			for i := range page.Rows {
				r := &page.Rows[i]
				if r.GenerationID == 0 {
					continue
				}
				// Both streams descend by generation ID. Keep each selector
				// snapshot on exactly one physical inventory entry.
				n := 0
				for n < len(pointers) && pointers[n].GenerationID == r.GenerationID {
					n++
				}
				selectors := pointers[:n:n]
				pointers = pointers[n:]
				if n > 1 {
					slices.SortFunc(selectors, func(a, b store_sqlite.RefViewPointer) int {
						return cmp.Or(cmp.Compare(a.LastSelected, b.LastSelected), cmp.Compare(a.RefViewID, b.RefViewID))
					})
				}
				byGraph[r.GraphID] = append(byGraph[r.GraphID], refViewInventoryEntry{
					generationID: r.GenerationID, baseGenerationID: r.BaseGenerationID, state: r.State,
					sourceBytes: r.SourceBytes, indexedBytes: r.IndexedBytesEstimate, priced: r.Accounting == store_sqlite.PayloadCostKnown,
					createdAt: r.CreatedAt, publishedAt: r.PublishedAt, selectors: selectors,
				})
			}
		}
		if len(page.Rows) < pageSize {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pricingErr != nil {
		l.logger.Debug("checkout lifecycle: could not price ref view generations", zap.Error(pricingErr))
	}
	var out []refViewGraphInventory
	for graphID, entries := range byGraph {
		if pointerPages > 1 {
			dedupRefViewPointers(entries)
		}
		// A failed price on any page disables byte-only eviction for the
		// whole sweep, as it did with the single batched catalog read.
		if pricingErr != nil {
			for i := range entries {
				entries[i].priced = false
				entries[i].indexedBytes = 0
			}
		}
		out = append(out, refViewGraphInventory{graphID: graphID, entries: entries, pricingFailed: pricingErr != nil})
	}
	if len(out) > 1 {
		sort.Slice(out, func(i, j int) bool { return out[i].graphID < out[j].graphID })
	}
	return out, nil
}

// A selector may move to an older generation between page reads. Keep the
// last observation even if a delete/recreate reset its epoch. Only the moved
// selector leaves its earlier generation; its siblings keep their own recency.
func dedupRefViewPointers(entries []refViewInventoryEntry) {
	seen := map[string]bool{}
	for i := len(entries) - 1; i >= 0; i-- {
		selectors := entries[i].selectors
		n := 0
		for j := range selectors {
			id := selectors[j].RefViewID
			if seen[id] {
				continue
			}
			seen[id] = true
			if n != j {
				selectors[n] = selectors[j]
			}
			n++
		}
		entries[i].selectors = selectors[:n]
	}
}

// releaseRefViewCandidate releases one retention candidate's selector pointer
// (checking exact generation, epoch, recency, live-build, and state guards) or
// durably marks an unpointed ready generation superseded before physical
// retirement or deferred queueing.
func (l *CheckoutLifecycle) releaseRefViewCandidate(
	ctx context.Context,
	graphID string,
	candidate refViewCandidate,
) bool {
	if candidate.refViewID == "" {
		if l.store != nil && l.store.PayloadBuildFlightActive(candidate.generationID) {
			return false
		}
		if candidate.state != store_sqlite.ViewGenerationReady {
			return true
		}
	}
	activeBuildSince := max(int64(1), l.clock().Add(-refViewBuildLiveness).Unix())
	if candidate.refViewID != "" {
		if candidate.state != store_sqlite.ViewGenerationReady &&
			candidate.state != store_sqlite.ViewGenerationSuperseded {
			l.logger.Warn("checkout lifecycle: refusing to release ref view pointing at non-servable generation",
				zap.String("graph", graphID),
				zap.String("ref_view", candidate.refViewID),
				zap.Int64("generation", candidate.generationID),
				zap.String("state", string(candidate.state)))
			return false
		}
		outcome, err := l.catalog.ReleaseRefViewGeneration(ctx, store_sqlite.ReleaseRefViewGenerationRequest{
			RefViewID:               candidate.refViewID,
			GenerationID:            candidate.generationID,
			ExpectedRouteEpoch:      candidate.routeEpoch,
			ExpectedLastSelected:    candidate.lastSelected,
			ActiveBuildSince:        activeBuildSince,
			ExpectedGenerationState: candidate.state,
		})
		if err != nil {
			l.logger.Debug("checkout lifecycle: could not release an evicted ref view",
				zap.String("ref_view", candidate.refViewID), zap.Error(err))
			return false
		}
		if outcome.Released {
			// The selector left even if another layer still holds its payload.
			l.requestDedicatedReleaseScan()
			if candidate.reason != "" {
				viewmetrics.Count(viewmetrics.RefViewEvictedTotal, candidate.reason)
			}
		}
		return outcome.Released && outcome.Disposition == store_sqlite.RefViewGenerationDispositionSuperseded
	}
	disposition, err := l.catalog.MarkUnreferencedRefViewGenerationSuperseded(ctx, candidate.generationID, activeBuildSince)
	if err != nil {
		l.logger.Debug("checkout lifecycle: could not recover an unpointed ref view",
			zap.String("graph", graphID),
			zap.Int64("generation", candidate.generationID), zap.Error(err))
		return false
	}
	return disposition == store_sqlite.RefViewGenerationDispositionSuperseded
}

// Selectors without a generation still hold demand for the dedicated base.
// They expire by age alone and never enter payload accounting or retirement.
func (l *CheckoutLifecycle) expireUnbuiltRefViews(ctx context.Context) {
	now := l.clock()
	cutoff := now.Add(-l.refViewRetention.RetainInactive).Unix()
	activeSince := max(int64(1), now.Add(-refViewBuildLiveness).Unix())
	limit := refViewRetentionLimit(l.refViewRetentionPageSize)
	catalog := retainedCostCatalog(l.store, l.catalog, ctx)
	var after string
	for ctx.Err() == nil {
		page, err := catalog.ListInactiveUnbuiltRefViews(ctx, after, cutoff, activeSince, limit)
		if err != nil {
			l.logger.Debug("checkout lifecycle: could not scan unbuilt ref views", zap.Error(err))
			return
		}
		for _, view := range page {
			removed, err := l.catalog.ExpireUnbuiltRefView(ctx, view, now.Unix(), activeSince)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				l.logger.Debug("checkout lifecycle: could not expire unbuilt ref view", zap.String("ref_view", view.RefViewID), zap.Error(err))
			} else if removed {
				l.requestDedicatedReleaseScan()
				viewmetrics.Count(viewmetrics.RefViewEvictedTotal, viewmetrics.EvictedStale)
			}
		}
		if len(page) < limit {
			return
		}
		after = page[len(page)-1].RefViewID
	}
}

type refViewRetirementMode uint8

const (
	retireRefViewsNow refViewRetirementMode = iota
	queueRefViews
)

// sweepRefViewRetention collects the ref-view generations the bounds no longer
// keep, and reports how many went.
func (l *CheckoutLifecycle) sweepRefViewRetention(ctx context.Context) int {
	return l.runRefViewRetention(ctx, retireRefViewsNow)
}

// queueRefViewRetirements applies the same retention decision as the
// synchronous sweep, but only releases the ref-view pointer, persists the
// generation as superseded, and hands physical deletion to the bounded
// retirement worker. The catalog transition is durable before the in-memory
// queue is updated, so a restart can rediscover every accepted generation.
func (l *CheckoutLifecycle) queueRefViewRetirements(ctx context.Context) {
	l.runRefViewRetention(ctx, queueRefViews)
}

func (l *CheckoutLifecycle) runRefViewRetention(ctx context.Context, mode refViewRetirementMode) int {
	if l == nil || l.store == nil || l.catalog == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	l.expireUnbuiltRefViews(ctx)
	inventories, err := l.collectRefViewInventory(ctx)
	if err != nil {
		l.logger.Debug("checkout lifecycle: could not scan ref view generations", zap.Error(err))
		return 0
	}
	var failed bool
	var excess int64
	retired := 0
	for _, inv := range inventories {
		if ctx.Err() != nil {
			return retired
		}
		failed = failed || inv.pricingFailed
		collected, result := l.applyRefViewEvictions(ctx, inv, mode)
		retired += collected
		if result.protectedOverBudgetBytes > 0 {
			excess = addSaturatingInt64(excess, result.protectedOverBudgetBytes)
			l.logger.Debug("checkout lifecycle: ref-view cache over budget due to protected views",
				zap.String("graph", inv.graphID),
				zap.Int64("protected_indexed_bytes", result.protected.IndexedBytesEstimate),
				zap.Int64("max_bytes", l.refViewRetention.MaxBytesPerGraph),
				zap.Int64("over_budget_protected_bytes", result.protectedOverBudgetBytes),
				zap.String("accounting", string(result.protected.Accounting)), zap.Bool("recoverable_now", false))
		}
	}
	if !failed && ctx.Err() == nil {
		viewmetrics.SetGauge(viewmetrics.RefViewProtectedOverBudgetBytes, excess)
	}
	return retired
}

// applyRefViewEvictions returns credit to the heap only after collection or
// a fresh guarded handoff. A selector detach is not a payload release.
func (l *CheckoutLifecycle) applyRefViewEvictions(ctx context.Context, inventory refViewGraphInventory, mode refViewRetirementMode) (int, refViewRetentionResult) {
	retired := 0
	result := l.refViewEvictions(ctx, inventory, func(candidate refViewCandidate) bool {
		if !l.releaseRefViewCandidate(ctx, inventory.graphID, candidate) || candidate.detachOnly {
			return false
		}
		id := candidate.generationID
		if mode == queueRefViews {
			// Rebuild the queue even after restart, but don't credit a retry
			// or durable retirement debt still present in this inventory.
			added := l.oweRetirement(id)
			if added == 0 || candidate.state == store_sqlite.ViewGenerationSuperseded ||
				candidate.state == store_sqlite.ViewGenerationRetiring {
				return false
			}
		} else {
			err := l.store.RetirePayloadGeneration(ctx, id, l.leases.InUse)
			if errors.Is(err, store_sqlite.ErrCatalogNotFound) {
				return true // Already absent; this sweep did not collect it.
			}
			if err != nil {
				l.logger.Debug("checkout lifecycle: ref view generation kept", zap.String("graph", inventory.graphID), zap.Int64("generation", id), zap.Error(err))
				return false
			}
			retired++
			viewmetrics.Count(viewmetrics.GenerationSweepCollectedTotal, viewmetrics.SweepRefView)
		}
		if candidate.refViewID == "" && candidate.reason != "" {
			viewmetrics.Count(viewmetrics.RefViewEvictedTotal, candidate.reason)
		}
		return true
	})
	return retired, result
}

type refViewRetentionResult struct {
	protected, remaining     RetainedCostSummary
	protectedOverBudgetBytes int64
}

// Validate before building any edges: a broken chain must not leave a
// partially linked parent or inflate the protected budget. An absent parent
// is outside this graph's inventory (in particular, a dedicated base).
func blockedRefViewChains(byID map[int64]*refViewInventoryEntry) map[int64]bool {
	var blocked map[int64]bool
	var path [graphview.MaxGenerationAncestryDepth]int64
	for _, entry := range byID {
		if entry.baseGenerationID == 0 {
			continue
		}
		chain := path[:0]
		for e := entry; e != nil; e = byID[e.baseGenerationID] {
			if len(chain) == len(path) || slices.Contains(chain, e.generationID) {
				if blocked == nil {
					blocked = make(map[int64]bool)
				}
				blocked[e.generationID] = true
				for _, id := range chain {
					blocked[id] = true
				}
				break
			}
			chain = append(chain, e.generationID)
		}
	}
	return blocked
}

// refViewEvictions offers leaves in retention order. A refusal consumes only
// that leaf's turn: its payload stays charged and its parent stays pinned.
func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refViewGraphInventory, evict func(refViewCandidate) bool) refViewRetentionResult {
	bounds := l.refViewRetention
	cutoff := l.clock().Add(-bounds.RetainInactive).Unix()
	byID := make(map[int64]*refViewInventoryEntry, len(inventory.entries))
	for i := range inventory.entries {
		e := &inventory.entries[i]
		byID[e.generationID] = e
	}
	blocked := blockedRefViewChains(byID)
	if len(blocked) > 0 {
		l.logger.Warn("checkout lifecycle: cyclic or too deep ref-view ancestry", zap.String("graph", inventory.graphID), zap.Int("blocked", len(blocked)))
	}
	var result refViewRetentionResult
	var inScopeParent map[int64]int64
	children := map[int64]int{}
	for id, e := range byID {
		if p := e.baseGenerationID; p > 0 && byID[p] != nil && !blocked[id] && !blocked[p] {
			if inScopeParent == nil {
				inScopeParent = make(map[int64]int64)
			}
			inScopeParent[id] = p
			children[p]++
		}
	}
	// A fresh selector protects its generation and all in-scope ancestors.
	pinned := map[int64]bool{}
	for id, p := range inScopeParent {
		if byID[id].hasFreshSelector(cutoff) {
			for ; p > 0 && !pinned[p]; p = inScopeParent[p] {
				pinned[p] = true
			}
		}
	}
	protected := func(e *refViewInventoryEntry) bool {
		return e.hasFreshSelector(cutoff) || pinned[e.generationID]
	}
	var leaves refViewLeafHeap
	result.protected.Accounting = store_sqlite.PayloadCostKnown
	var known int64
	for id, e := range byID {
		known = addSaturatingInt64(known, e.indexedBytes)
		if blocked[id] {
			continue
		}
		// A parent is necessarily held by its children at discovery. Recheck
		// the durable guard if the last child leaves during this sweep.
		if protected(e) || e.held && children[id] == 0 {
			result.protected.add(e.sourceBytes, e.indexedBytes, e.priced)
		} else if children[id] == 0 {
			leaves = append(leaves, e)
		}
	}
	if limit := bounds.MaxBytesPerGraph; limit > 0 && result.protected.IndexedBytesEstimate > limit {
		result.protectedOverBudgetBytes = result.protected.IndexedBytesEstimate - limit
	}
	heap.Init(&leaves)
evict:
	for len(leaves) > 0 && ctx.Err() == nil {
		e := leaves[0]
		id := e.generationID
		var reason string
		switch {
		case e.needsRecovery(): // unpointed recovery precedes budget eviction
		case e.selected() < cutoff:
			reason = viewmetrics.EvictedStale
		case len(byID) > bounds.MaxCachedGenerations:
			reason = viewmetrics.EvictedOverCount
		case bounds.MaxBytesPerGraph > 0 && known > bounds.MaxBytesPerGraph:
			if !e.priced {
				heap.Pop(&leaves)
				continue
			}
			reason = viewmetrics.EvictedOverBytes
		default:
			break evict
		}
		heap.Pop(&leaves)
		if !e.offer(ctx, cutoff, reason, false, evict) {
			// Keep the stale-selector pass from retrying this leaf or
			// detaching one of its ancestors after a failed release.
			if blocked == nil {
				blocked = make(map[int64]bool)
			}
			for cur := id; cur > 0 && !blocked[cur]; cur = inScopeParent[cur] {
				blocked[cur] = true
			}
			continue
		}
		delete(byID, id)
		known -= min(known, e.indexedBytes)
		// Unlock a parent only after its final child actually leaves.
		if p := inScopeParent[id]; p > 0 {
			children[p]--
			if children[p] == 0 && !protected(byID[p]) {
				heap.Push(&leaves, byID[p])
			}
		}
	}
	// A surviving child or a fresh sibling may still pin a stale selector's payload.
	detach := leaves[:0]
	result.remaining.Accounting = store_sqlite.PayloadCostKnown
	for id, e := range byID {
		result.remaining.add(e.sourceBytes, e.indexedBytes, e.priced)
		if !blocked[id] && len(e.selectors) > 0 && e.selectors[0].LastSelected < cutoff {
			detach = append(detach, e)
		}
	}
	if len(detach) > 1 {
		sort.Sort(detach)
	}
	for _, e := range detach {
		if ctx.Err() != nil {
			break
		}
		e.offer(ctx, cutoff, viewmetrics.EvictedStale, true, evict)
	}
	return result
}

// Release stale selectors independently. A refused release (including a
// concurrent touch) must not prevent another stale alias from detaching.
// Only the catalog's last-consumer guard can authorize a payload handoff.
func (e *refViewInventoryEntry) offer(ctx context.Context, cutoff int64, reason string, detachOnly bool, evict func(refViewCandidate) bool) bool {
	c := refViewCandidate{generationID: e.generationID, state: e.state, reason: reason, detachOnly: detachOnly}
	if len(e.selectors) == 0 {
		return evict(c)
	}
	for _, p := range e.selectors {
		if p.LastSelected >= cutoff || ctx.Err() != nil {
			break
		}
		c.refViewID, c.routeEpoch, c.lastSelected = p.RefViewID, p.RouteEpoch, p.LastSelected
		if evict(c) && !detachOnly {
			return true
		}
	}
	return false
}

func (e *refViewInventoryEntry) hasFreshSelector(cutoff int64) bool {
	return len(e.selectors) > 0 && e.selected() >= cutoff
}

func (e *refViewInventoryEntry) selected() int64 {
	if n := len(e.selectors); n > 0 {
		return e.selectors[n-1].LastSelected
	}
	if e.publishedAt != 0 {
		return e.publishedAt
	}
	return e.createdAt
}

type refViewLeafHeap []*refViewInventoryEntry

func (h refViewLeafHeap) Len() int { return len(h) }
func (h refViewLeafHeap) Less(i, j int) bool {
	if a, b := h[i].needsRecovery(), h[j].needsRecovery(); a != b {
		return a
	}
	a, b := h[i].selected(), h[j].selected()
	return a < b || a == b && h[i].generationID < h[j].generationID
}
func (h refViewLeafHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *refViewLeafHeap) Push(x any)   { *h = append(*h, x.(*refViewInventoryEntry)) }
func (h *refViewLeafHeap) Pop() any {
	n := len(*h) - 1
	e := (*h)[n]
	*h = (*h)[:n]
	return e
}
