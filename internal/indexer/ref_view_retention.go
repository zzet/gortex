package indexer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Ref-view retention.
//
// A recently selected view keeps its generation for the full retention
// window, even above the count or recorded-byte limit. An unpointed ready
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
	// RetainInactive is how long a generation survives after the last
	// selection of the view serving it.
	RetainInactive time.Duration
	// MaxCachedGenerations caps how many ref-view generations one graph keeps.
	MaxCachedGenerations int
	// MaxBytesPerGraph caps the total recorded payload size of one graph's
	// ref-view generations.
	MaxBytesPerGraph int64
}

// DefaultRefViewRetention returns the shipped bounds.
func DefaultRefViewRetention() RefViewRetention {
	return RefViewRetention{
		RetainInactive:       7 * 24 * time.Hour,
		MaxCachedGenerations: 32,
		MaxBytesPerGraph:     5 << 30,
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
	generationID int64
	state        store_sqlite.ViewGenerationState
	storageBytes int64
	createdAt    int64
	publishedAt  int64
	refViewID    string
	routeEpoch   int64
	lastSelected int64
	held         bool
}

// refViewGraphInventory holds one graph's complete non-in-flight ref-view
// generation inventory across all catalog pages, including unpointed entries.
type refViewGraphInventory struct {
	graphID string
	entries []refViewInventoryEntry
}

// refViewCandidate is one ref-view generation the sweep is deciding about.
type refViewCandidate struct {
	generationID int64
	state        store_sqlite.ViewGenerationState
	// selected is the clock the eviction order runs on: the last selection of
	// the view this generation serves, or — for a generation no view points at
	// any more — when it was published.
	selected int64
	bytes    int64
	// refViewID is the view still pointing at this generation, empty when
	// nothing does. The pointer is a reference the guarded retire refuses on,
	// so evicting the payload means forgetting the view first — which is
	// exactly what eviction means: the next selection of that selector
	// resolves it again and rebuilds.
	refViewID    string
	routeEpoch   int64
	lastSelected int64
	recovery     bool
	// reason names the retention bound, or is empty for displacement recovery.
	reason string
}

// collectRefViewInventory walks every ref-view generation page on the
// background read pool and attaches active selector snapshots per page.
// Each generation query bounds rows returned (<= 512) and each pointer query
// bounds IDs looked up (<= 512); owner_kind is unindexed, so a page may scan
// non-ref-view rows as the full table is walked.
func (l *CheckoutLifecycle) collectRefViewInventory(ctx context.Context) ([]refViewGraphInventory, error) {
	if l == nil || l.catalog == nil {
		return nil, nil
	}
	inventory := l.catalog
	if l.store != nil && ctx != nil {
		inventory = l.store.WithReadContext(graph.WithBackgroundReadPool(ctx)).Catalog()
	}
	inventories, err := l.collectRefViewInventoryWith(
		ctx,
		l.refViewRetentionPageSize,
		inventory.ListViewGenerations,
		inventory.ListRefViewPointersByGenerations,
	)
	if err != nil {
		return nil, err
	}
	// Use the final pointer snapshots: a selector can move across pages.
	// Finish all reads before either janitor starts releasing candidates.
	if err := l.markHeldRefViews(ctx, inventory, inventories); err != nil {
		return nil, err
	}
	return inventories, nil
}

func (e refViewInventoryEntry) needsRecovery() bool {
	return e.refViewID == "" && (e.state == store_sqlite.ViewGenerationReady || e.state == store_sqlite.ViewGenerationSuperseded)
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

func (l *CheckoutLifecycle) collectRefViewInventoryWith(
	ctx context.Context,
	pageSize int,
	listGenerations func(context.Context, store_sqlite.ViewGenerationFilter) ([]store_sqlite.ViewGeneration, error),
	listPointers func(context.Context, []int64) (map[int64]store_sqlite.RefViewPointer, error),
) ([]refViewGraphInventory, error) {
	if pageSize <= 0 || pageSize > defaultRefViewRetentionPageSize {
		pageSize = defaultRefViewRetentionPageSize
	}
	inFlightSince := l.clock().Add(-refViewBuildLiveness).Unix()
	byGraph := map[string][]refViewInventoryEntry{}
	var (
		before       int64
		pointerPages int
	)
	type pageRecord struct {
		graphID string
		entry   refViewInventoryEntry
	}
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		rows, err := listGenerations(ctx, store_sqlite.ViewGenerationFilter{
			OwnerKind:          refViewOwnerKind,
			BeforeGenerationID: before,
			Limit:              pageSize,
		})
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		pageRecords := make([]pageRecord, 0, len(rows))
		pageGenIDs := make([]int64, 0, len(rows))
		for _, row := range rows {
			if row.GraphID == "" || row.GenerationID <= 0 {
				continue
			}
			if row.State == store_sqlite.ViewGenerationBuilding &&
				(row.CreatedAt >= inFlightSince || (l.store != nil && l.store.PayloadBuildFlightActive(row.GenerationID))) {
				// A build is writing this payload right now. Nothing references
				// it and nothing leases it, so the guarded retire would accept
				// it and seal it under its own builder — the janitor failing a
				// build rather than bounding anything. It is not cached payload
				// until it publishes, so it is not counted either. A building
				// row past the liveness window with no active flight has no
				// builder left behind it and stays a candidate.
				continue
			}
			pageGenIDs = append(pageGenIDs, row.GenerationID)
			pageRecords = append(pageRecords, pageRecord{
				graphID: row.GraphID,
				entry: refViewInventoryEntry{
					generationID: row.GenerationID,
					state:        row.State,
					storageBytes: row.StorageBytes,
					createdAt:    row.CreatedAt,
					publishedAt:  row.PublishedAt,
				},
			})
		}
		if len(pageGenIDs) > 0 {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			pointers, err := listPointers(ctx, pageGenIDs)
			if err != nil {
				return nil, err
			}
			pointerPages++
			for _, rec := range pageRecords {
				if ptr, ok := pointers[rec.entry.generationID]; ok {
					rec.entry.refViewID = ptr.RefViewID
					rec.entry.routeEpoch = ptr.RouteEpoch
					rec.entry.lastSelected = ptr.LastSelected
				}
				byGraph[rec.graphID] = append(byGraph[rec.graphID], rec.entry)
			}
		}
		if len(rows) < pageSize {
			break
		}
		nextBefore := rows[len(rows)-1].GenerationID
		if nextBefore <= 0 || (before > 0 && nextBefore >= before) {
			return nil, fmt.Errorf("indexer: non-decreasing ref-view cursor %d -> %d", before, nextBefore)
		}
		before = nextBefore
	}
	if len(byGraph) == 0 {
		return nil, nil
	}
	graphIDs := make([]string, 0, len(byGraph))
	for graphID := range byGraph {
		graphIDs = append(graphIDs, graphID)
	}
	slices.Sort(graphIDs)
	out := make([]refViewGraphInventory, 0, len(graphIDs))
	for _, graphID := range graphIDs {
		entries := byGraph[graphID]
		if pointerPages > 1 {
			dedupRefViewPointers(entries)
		}
		out = append(out, refViewGraphInventory{
			graphID: graphID,
			entries: entries,
		})
	}
	return out, nil
}

// dedupRefViewPointers ensures each ref_view_id appears on at most one
// generation across multi-page pointer lookups. Because ref_view_id is the
// primary key of ref_views (unique within one page query) and pages run
// sequentially on SQLite WAL, a duplicate can only occur when a view moved to
// an older generation between pages (including delete-and-recreate where
// route_epoch resets to 0). The later page entry is unconditionally the newer
// observation, so the displaced earlier entry becomes unpointed and the view
// is not counted as kept twice.
func dedupRefViewPointers(entries []refViewInventoryEntry) {
	var seen map[string]int
	for i := range entries {
		id := entries[i].refViewID
		if id == "" {
			continue
		}
		if seen == nil {
			seen = make(map[string]int)
		}
		if prevIdx, dup := seen[id]; dup {
			entries[prevIdx].refViewID = ""
			entries[prevIdx].routeEpoch = 0
			entries[prevIdx].lastSelected = 0
		}
		seen[id] = i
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
		if outcome.Released && candidate.reason != "" {
			viewmetrics.Count(viewmetrics.RefViewEvictedTotal, candidate.reason)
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

// sweepRefViewRetention reports only generations physically removed here.
func (l *CheckoutLifecycle) sweepRefViewRetention(ctx context.Context) int {
	return l.applyRefViewRetention(ctx, true)
}

// queueRefViewRetirements leaves physical deletion to the bounded worker.
func (l *CheckoutLifecycle) queueRefViewRetirements(ctx context.Context) {
	l.applyRefViewRetention(ctx, false)
}

func (l *CheckoutLifecycle) applyRefViewRetention(ctx context.Context, retirePayload bool) int {
	if l == nil || l.store == nil || l.catalog == nil {
		return 0
	}
	inventories, err := l.collectRefViewInventory(ctx)
	if err != nil {
		l.logger.Debug("checkout lifecycle: could not scan ref view generations", zap.Error(err))
		return 0
	}
	retired := 0
	for _, inv := range inventories {
		if ctx.Err() != nil {
			break
		}
		l.refViewEvictions(ctx, inv, func(candidate refViewCandidate) bool {
			if !l.releaseRefViewCandidate(ctx, inv.graphID, candidate) {
				return false
			}
			if retirePayload {
				err := l.store.RetirePayloadGeneration(ctx, candidate.generationID, l.leases.InUse)
				if errors.Is(err, store_sqlite.ErrCatalogNotFound) {
					return true // Already gone; this pass did not collect it.
				}
				if err != nil {
					l.logger.Debug("checkout lifecycle: ref view generation kept",
						zap.String("graph", inv.graphID), zap.Int64("generation", candidate.generationID), zap.Error(err))
					return false
				}
				retired++
				viewmetrics.Count(viewmetrics.GenerationSweepCollectedTotal, viewmetrics.SweepRefView)
			} else {
				// Rebuild the queue even after restart, but don't credit a retry
				// or durable retirement debt still present in this inventory.
				added := l.oweRetirement(candidate.generationID)
				if added == 0 || candidate.state == store_sqlite.ViewGenerationSuperseded ||
					candidate.state == store_sqlite.ViewGenerationRetiring {
					return false
				}
			}
			if candidate.refViewID == "" && candidate.reason != "" {
				viewmetrics.Count(viewmetrics.RefViewEvictedTotal, candidate.reason)
			}
			return true
		})
	}
	return retired
}

// Charge each inventory row once. Only a fresh handoff or collection
// relieves pressure; skipping a held payload or losing a guard does not.
func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refViewGraphInventory, evict func(refViewCandidate) bool) {
	cutoff := l.clock().Add(-l.refViewRetention.RetainInactive).Unix()
	overCount := len(inventory.entries) - l.refViewRetention.MaxCachedGenerations
	overBytes := -l.refViewRetention.MaxBytesPerGraph
	var candidates []refViewCandidate
	for _, entry := range inventory.entries {
		overBytes += entry.storageBytes
		if entry.held || (entry.refViewID != "" && entry.lastSelected >= cutoff) {
			continue
		}
		candidate := refViewCandidate{
			generationID: entry.generationID,
			state:        entry.state,
			selected:     entry.lastSelected,
			bytes:        entry.storageBytes,
			refViewID:    entry.refViewID,
			routeEpoch:   entry.routeEpoch,
			lastSelected: entry.lastSelected,
			recovery:     entry.needsRecovery(),
		}
		if entry.refViewID == "" {
			candidate.selected = entry.publishedAt
			if candidate.selected == 0 {
				candidate.selected = entry.createdAt
			}
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) > 1 {
		sort.Slice(candidates, func(i, j int) bool {
			a, b := &candidates[i], &candidates[j]
			if a.recovery != b.recovery {
				return a.recovery
			}
			if a.selected != b.selected {
				return a.selected < b.selected
			}
			return a.generationID < b.generationID
		})
	}
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return
		}
		if !candidate.recovery {
			switch {
			case candidate.selected < cutoff:
				candidate.reason = viewmetrics.EvictedStale
			case overCount > 0:
				candidate.reason = viewmetrics.EvictedOverCount
			case overBytes > 0:
				candidate.reason = viewmetrics.EvictedOverBytes
			default:
				return
			}
		}
		if evict(candidate) {
			overCount--
			overBytes -= candidate.bytes
		}
	}
}
