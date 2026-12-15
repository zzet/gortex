package indexer

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// The deferred retirement backlog, as a level.
//
// The retired counter says how much the sweep removed and the owed counter how
// much became debt; neither says how much is waiting now, how old the oldest
// eligible debt is, or when the sweep last finished anything. A sweep that
// cannot keep pace looked, from daemon status, exactly like one with nothing
// to do. RetirementBacklog is that level: small, id-free, and cheap enough to
// ride on every status poll.

// RetirementDebtSummary aggregates source size, maintained graph row counts,
// and relative indexed-payload cost for one slice of the retirement backlog
// (eligible or parked).
type RetirementDebtSummary struct {
	Generations int `json:"generations"`
	// GraphEmptyGenerations counts generations with known zero maintained nodes
	// and edges in generation_row_counts; sidecars (such as files or
	// generation_file_masks) may still exist.
	GraphEmptyGenerations int `json:"graph_empty_generations"`
	// UnknownGenerations counts generations whose maintained row-counter
	// accounting was unavailable.
	UnknownGenerations int `json:"unknown_generations"`
	// SourceBytes is the summed view_generations.storage_bytes recorded at
	// publication from files.size (0 for never-published builds).
	SourceBytes int64 `json:"source_bytes"`
	// Nodes is the summed maintained node count across known generations.
	// Consumers must check Accounting != "unknown" before reading this field.
	Nodes int64 `json:"nodes"`
	// Edges is the summed maintained edge count across known generations.
	// Consumers must check Accounting != "unknown" before reading this field.
	Edges int64 `json:"edges"`
	// IndexedBytesEstimate is the relative SQLite indexed-payload estimate
	// derived from Nodes and Edges. It is not exact per-generation allocation
	// or space immediately reclaimable today. Consumers must check
	// Accounting != "unknown" before reading this field.
	IndexedBytesEstimate int64 `json:"indexed_bytes_estimate"`
	// Accounting is "known", "partial", or "unknown".
	Accounting string `json:"accounting"`
}

// RetirementBacklog is the deferred retirement sweep's outstanding work.
type RetirementBacklog struct {
	// Generations is how many surviving catalog generations are currently in
	// the debt set (in-memory owed generations plus durable retiring, failed,
	// and abandoned building rows), parked ones included.
	Generations int `json:"generations"`
	// Retiring is how many debt generations are fenced and part-swept.
	Retiring int `json:"retiring"`
	// Parked is how many debt generations wait parked on a catalog reference.
	Parked int `json:"parked"`
	// Eligible is how many debt generations are not currently parked when
	// SplitAccounting == "known".
	Eligible int `json:"eligible"`
	// BytesEstimate is the preserved publication-time source byte total
	// (identical to SourceBytes; a generation that never published counts 0).
	BytesEstimate int64 `json:"bytes_estimate"`
	// SourceBytes is the summed publication-time source bytes
	// (view_generations.storage_bytes) across debt generations.
	SourceBytes int64 `json:"source_bytes"`
	// Nodes is the summed maintained node count across debt generations with
	// known row-counter accounting (valid only when Accounting != "unknown").
	Nodes int64 `json:"nodes"`
	// Edges is the summed maintained edge count across debt generations with
	// known row-counter accounting (valid only when Accounting != "unknown").
	Edges int64 `json:"edges"`
	// IndexedBytesEstimate is the relative SQLite indexed-payload estimate
	// across debt generations with known accounting (distinct from SourceBytes,
	// not bytes immediately reclaimable today, and valid only when
	// Accounting != "unknown").
	IndexedBytesEstimate int64 `json:"indexed_bytes_estimate"`
	// Accounting is "known", "partial", or "unknown".
	Accounting string `json:"accounting"`
	// AccountingError is a bounded, path-free reason when Accounting degraded
	// to "unknown" because the batched cost lookup failed (e.g. deadline
	// exceeded). Omitted when no lookup error occurred.
	AccountingError string `json:"accounting_error,omitempty"`
	// SplitAccounting is "known" when the eligible/parked split reflects live
	// in-memory tracking or a completed sweep discovery pass, or "unknown"
	// right after restart before the first sweep has evaluated durable debt.
	SplitAccounting string `json:"split_accounting,omitempty"`
	// GraphEmptyGenerations counts debt generations with known zero maintained
	// nodes and edges in generation_row_counts; sidecars such as files or
	// generation_file_masks may still exist.
	GraphEmptyGenerations int `json:"graph_empty_generations"`
	// UnknownGenerations counts debt generations whose maintained row-counter
	// accounting was unavailable.
	UnknownGenerations int `json:"unknown_generations"`
	// EligibleDebt summarizes the non-parked portion of the backlog when
	// SplitAccounting == "known"; nil when the pre-sweep split is unknown.
	EligibleDebt *RetirementDebtSummary `json:"eligible_debt,omitempty"`
	// ParkedDebt summarizes the parked portion of the backlog when
	// SplitAccounting == "known"; nil when the pre-sweep split is unknown.
	ParkedDebt *RetirementDebtSummary `json:"parked_debt,omitempty"`
	// DebtAgeSeconds is how long eligible debt has been waiting without the
	// backlog emptying (0 when none is).
	DebtAgeSeconds float64 `json:"debt_age_s"`
	// LastRemovedAt is when the sweep last removed a generation (Unix
	// seconds, 0 when it has not since the daemon started).
	LastRemovedAt int64 `json:"last_removed_at"`
	// RetainedScratch counts building reservations held for retry. The
	// payload summary uses the same accounting as debt without adding to it.
	RetainedScratch        int                    `json:"retained_scratch,omitempty"`
	RetainedScratchPayload *RetirementDebtSummary `json:"retained_scratch_payload,omitempty"`
}

// Empty reports a backlog with nothing in it, which status omits.
func (b RetirementBacklog) Empty() bool {
	return b.Generations == 0 && b.Retiring == 0 && b.Parked == 0 && b.RetainedScratch == 0
}

// viewGenerationStatusPageSize matches store_sqlite.maxViewGenerationListing so
// common status polls (< 512 generations) remain a single catalog query while
// larger catalogs paginate strictly with BeforeGenerationID.
const viewGenerationStatusPageSize = 512

func (l *CheckoutLifecycle) listAllViewGenerations(ctx context.Context) ([]store_sqlite.ViewGeneration, error) {
	if l == nil || l.catalog == nil {
		return nil, errNoCatalog
	}
	return listAllViewGenerationsPaged(ctx, l.catalog, viewGenerationStatusPageSize)
}

func listAllViewGenerationsPaged(
	ctx context.Context,
	catalog *store_sqlite.Catalog,
	pageSize int,
) ([]store_sqlite.ViewGeneration, error) {
	if catalog == nil {
		return nil, errNoCatalog
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if pageSize <= 0 || pageSize > viewGenerationStatusPageSize {
		pageSize = viewGenerationStatusPageSize
	}
	var (
		all    []store_sqlite.ViewGeneration
		before int64
	)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{
			BeforeGenerationID: before,
			Limit:              pageSize,
		})
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		if before == 0 && len(page) < pageSize {
			return page, nil
		}
		all = append(all, page...)
		lastID := page[len(page)-1].GenerationID
		if len(page) < pageSize || lastID <= 1 || (before > 0 && lastID >= before) {
			break
		}
		before = lastID
	}
	return all, nil
}

// RetirementBacklog reads the deferred retirement backlog: paginated catalog
// generations plus bounded batched payload-cost accounting for the debt set.
func (l *CheckoutLifecycle) RetirementBacklog(ctx context.Context) (RetirementBacklog, error) {
	if l == nil || l.catalog == nil {
		return RetirementBacklog{}, errNoCatalog
	}
	rows, err := l.listAllViewGenerations(ctx)
	if err != nil {
		return RetirementBacklog{}, err
	}
	return l.retirementBacklogFrom(ctx, rows, l.clock()), nil
}

// retirementBacklogFrom computes the backlog against a catalog listing the
// caller already holds. A cost-lookup failure degrades to Accounting="unknown"
// with a bounded AccountingError rather than aborting the views census.
func (l *CheckoutLifecycle) retirementBacklogFrom(
	ctx context.Context,
	rows []store_sqlite.ViewGeneration,
	now time.Time,
) RetirementBacklog {
	out := RetirementBacklog{
		Accounting:      string(store_sqlite.PayloadCostKnown),
		SplitAccounting: string(store_sqlite.PayloadCostKnown),
		EligibleDebt:    &RetirementDebtSummary{Accounting: string(store_sqlite.PayloadCostKnown)},
		ParkedDebt:      &RetirementDebtSummary{Accounting: string(store_sqlite.PayloadCostKnown)},
	}
	if l == nil {
		return out
	}
	// Parks are pruned against the owed set, so a park whose generation another
	// path retired is not reported as parked work.
	owed := l.owedRetirementSet()
	parked := l.pruneAndSnapshotRetirementParked(owed)
	kept := l.keptReservationSet()
	abandonedBefore := now.Add(-abandonedBuildingGrace).Unix()

	var (
		debtRows               []store_sqlite.ViewGeneration
		debtIDs                []int64
		scratchIDs             []int64
		seenDebt               map[int64]struct{}
		hasUndiscoveredDurable bool
	)
	for _, row := range rows {
		if _, held := kept[row.GenerationID]; held && row.State == store_sqlite.ViewGenerationBuilding {
			scratchIDs = append(scratchIDs, row.GenerationID)
			continue
		}
		_, isOwed := owed[row.GenerationID]
		isDurableDebt := row.State == store_sqlite.ViewGenerationRetiring ||
			row.State == store_sqlite.ViewGenerationFailed ||
			l.isAbandonedBuildingGeneration(row, abandonedBefore)
		if !isOwed && !isDurableDebt {
			continue
		}
		if seenDebt == nil {
			seenDebt = make(map[int64]struct{})
		}
		if _, dup := seenDebt[row.GenerationID]; dup {
			continue
		}
		seenDebt[row.GenerationID] = struct{}{}
		if !isOwed {
			hasUndiscoveredDurable = true
		}
		debtRows = append(debtRows, row)
		debtIDs = append(debtIDs, row.GenerationID)
	}
	if since := l.deferredRetirementEligibleSince.Load(); since != 0 {
		out.DebtAgeSeconds = now.Sub(time.Unix(0, since)).Seconds()
	}
	out.LastRemovedAt = l.deferredRetirementLastRemoved.Load()
	if len(debtIDs) == 0 && len(scratchIDs) == 0 {
		return out
	}

	splitKnown := l.deferredRetirementSwept.Load() || !hasUndiscoveredDurable
	if !splitKnown {
		out.SplitAccounting = string(store_sqlite.PayloadCostUnknown)
		out.EligibleDebt = nil
		out.ParkedDebt = nil
	}

	var (
		batch store_sqlite.GenerationPayloadCostBatch
		err   error
	)
	if l.catalog == nil {
		err = errNoCatalog
	} else {
		batch, err = l.catalog.GenerationPayloadCosts(ctx, append(debtIDs, scratchIDs...))
	}
	if len(scratchIDs) > 0 {
		summary := RetirementDebtSummary{}
		for _, id := range scratchIDs {
			cost, ok := batch.Costs[id]
			if err == nil && (!ok || cost.State != store_sqlite.ViewGenerationBuilding) {
				continue
			}
			summary.Generations++
			if cost.Accounting != store_sqlite.PayloadCostKnown {
				summary.UnknownGenerations++
				continue
			}
			summary.Nodes += cost.Nodes
				summary.Edges += cost.Edges
				summary.IndexedBytesEstimate += cost.IndexedBytesEstimate
				if cost.Nodes == 0 && cost.Edges == 0 {
					summary.GraphEmptyGenerations++
				}
		}
		if summary.Generations > 0 {
			summary.Accounting = summarizeDebtAccounting(summary.Generations, summary.UnknownGenerations)
			out.RetainedScratch = summary.Generations
			out.RetainedScratchPayload = &summary
		}
	}
	if err != nil {
		out.AccountingError = classifyDebtAccountingError(err)
		for _, row := range debtRows {
			tallyRetirementDebtRow(&out, row.GenerationID, row.State, row.StorageBytes,
				0, 0, 0, store_sqlite.PayloadCostUnknown, splitKnown, parked)
		}
		finalizeRetirementBacklogAccounting(&out, splitKnown)
		return out
	}

	for _, id := range debtIDs {
		cost, ok := batch.Costs[id]
		if !ok {
			continue
		}
		tallyRetirementDebtRow(&out, cost.GenerationID, cost.State, cost.SourceBytes,
			cost.Nodes, cost.Edges, cost.IndexedBytesEstimate, cost.Accounting, splitKnown, parked)
	}
	finalizeRetirementBacklogAccounting(&out, splitKnown)
	return out
}

func tallyRetirementDebtRow(
	out *RetirementBacklog,
	generationID int64,
	state store_sqlite.ViewGenerationState,
	sourceBytes, nodes, edges, indexedBytes int64,
	accounting store_sqlite.PayloadCostState,
	splitKnown bool,
	parked map[int64]struct{},
) {
	out.Generations++
	if state == store_sqlite.ViewGenerationRetiring {
		out.Retiring++
	}
	out.SourceBytes += sourceBytes
	out.BytesEstimate += sourceBytes

	var target *RetirementDebtSummary
	if splitKnown {
		target = out.EligibleDebt
		if _, isParked := parked[generationID]; isParked {
			out.Parked++
			target = out.ParkedDebt
		} else {
			out.Eligible++
		}
		target.Generations++
		target.SourceBytes += sourceBytes
	}

	if accounting == store_sqlite.PayloadCostKnown {
		out.Nodes += nodes
		out.Edges += edges
		out.IndexedBytesEstimate += indexedBytes
		if target != nil {
			target.Nodes += nodes
			target.Edges += edges
			target.IndexedBytesEstimate += indexedBytes
		}
		if nodes == 0 && edges == 0 {
			out.GraphEmptyGenerations++
			if target != nil {
				target.GraphEmptyGenerations++
			}
		}
		return
	}
	out.UnknownGenerations++
	if target != nil {
		target.UnknownGenerations++
	}
}

func finalizeRetirementBacklogAccounting(out *RetirementBacklog, splitKnown bool) {
	out.Accounting = summarizeDebtAccounting(out.Generations, out.UnknownGenerations)
	if splitKnown && out.EligibleDebt != nil && out.ParkedDebt != nil {
		out.EligibleDebt.Accounting = summarizeDebtAccounting(out.EligibleDebt.Generations, out.EligibleDebt.UnknownGenerations)
		out.ParkedDebt.Accounting = summarizeDebtAccounting(out.ParkedDebt.Generations, out.ParkedDebt.UnknownGenerations)
	}
}

func classifyDebtAccountingError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errNoCatalog):
		return "catalog_unavailable"
	default:
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "database is locked") || strings.Contains(msg, "busy") {
			return "database_busy"
		}
		return "cost_lookup_failed"
	}
}

func summarizeDebtAccounting(generations, unknown int) string {
	switch {
	case unknown == 0:
		return string(store_sqlite.PayloadCostKnown)
	case generations > 0 && unknown == generations:
		return string(store_sqlite.PayloadCostUnknown)
	default:
		return string(store_sqlite.PayloadCostPartial)
	}
}

// noteRetirementWALPause counts a pass or burst the WAL pause held back, and
// says so once per pause: before this the sweep stopped for the reclaim with
// no counter and no log line.
func (l *CheckoutLifecycle) noteRetirementWALPause(walBytes int64) {
	noteRetirementStandDown("wal_pause")
	if l.retirementWALPaused.CompareAndSwap(false, true) && l.logger != nil {
		l.logger.Info("indexer: deferred retirement paused until the WAL reclaim resets the log",
			zap.Int64("wal_bytes", walBytes), zap.Int64("pause_bytes", deferredRetirementWALPause))
	}
}

// retireOwedClass maps deferRetire's reason onto the owed counter's bounded
// vocabulary.
func retireOwedClass(why string) string {
	switch {
	case strings.HasPrefix(why, "torn"):
		return viewmetrics.OwedTorn
	case strings.HasPrefix(why, "failed"):
		return viewmetrics.OwedFailed
	default:
		return viewmetrics.OwedReleased
	}
}
