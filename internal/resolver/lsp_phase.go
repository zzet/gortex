package resolver

import (
	"context"
	"maps"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

type deferredLSPPhase struct {
	deferredLSPBatchResult
	deferred, pagesHydrated, pagesDrained, recordsDrained int
	phaseCutoff                                           bool
	spoolReadDur, hydrateDur, elapsed                     time.Duration
}

// runDeferredLSP processes the spool under one shared attempt budget.
func (r *Resolver) runDeferredLSP(ctx context.Context, total *ResolveStats, resumeOnly bool) (deferredLSPPhase, error) {
	continuation := r.lspContinuation
	var lspResult deferredLSPPhase
	defer func() {
		total.LSPDeferred = lspResult.deferred
		total.LSPAttempted = lspResult.attempted
		total.LSPResolved = lspResult.resolved
		total.LSPBudgetSkipped = lspResult.skipped
		total.LSPBudgetExhausted = lspResult.budgetExhausted
		if lspResult.newlyResolved > 0 {
			total.Resolved += lspResult.newlyResolved
			total.Unresolved = max(0, total.Unresolved-lspResult.newlyResolved)
		}
	}()
	lspStart := time.Now()
	lspPassBudget := &deferredLSPPassBudget{duration: r.lspResolvePassBudget}
	// The attempt budget bounds helper calls only. Every other per-page cost —
	// spool reads, edge hydration, liveness projection, bookkeeping — runs
	// outside its clock, and on a cold-cache host those pages were measured at
	// ~11s each with zero attempts. The expensive-path cutoff below is the
	// bound on that work: once it trips (or the attempt budget exhausts), the
	// remaining spool pages take a record-only drain — exclusions and carried
	// marks straight from spool keys, no hydration, no liveness. The drain
	// itself remains unbounded (it is a cheap key scan), so this is a cutoff
	// of the expensive path, NOT a whole-phase wall bound. Budget zero keeps
	// today's unlimited mode: no attempt budget, no cutoff.
	lspClock := r.lspNow
	if lspClock == nil {
		lspClock = time.Now
	}
	var lspCutoffAt time.Time
	if r.lspResolvePassBudget > 0 {
		wall := r.lspResolvePassBudget * 4
		if wall < r.lspResolvePassBudget {
			// Saturate the multiply for absurd configured budgets.
			wall = time.Duration(1<<63 - 1)
		}
		if wall < lspPhaseCutoffFloor {
			wall = lspPhaseCutoffFloor
		}
		if anchor := lspClock(); anchor.Add(wall).After(anchor) {
			lspCutoffAt = anchor.Add(wall)
		}
	}
	lspCutoffTripped := func() bool {
		return !lspCutoffAt.IsZero() && !lspClock().Before(lspCutoffAt)
	}
	lspPageRows := r.lspSpoolPageRows
	if lspPageRows <= 0 {
		lspPageRows = resolvePendingPageRows
	}
	if r.lspDeferredSpool != nil {
		var start *deferredLSPWorkKey
		if r.lspDeferredCursorSet {
			cursor := r.lspDeferredCursor
			start = &cursor
		}
		iterator := r.lspDeferredSpool.iterator(start)
		attemptCursorSet := false
		drainCursorPinned := false
		excludeDrained := func(keys []deferredLSPWorkKey) {
			if len(keys) == 0 {
				return
			}
			if lspResult.terminalityExcluded == nil {
				lspResult.terminalityExcluded = make(map[deferredLSPWorkKey]struct{}, len(keys))
			}
			for _, key := range keys {
				lspResult.terminalityExcluded[key] = struct{}{}
			}
			lspResult.recordsDrained += len(keys)
			if !drainCursorPinned && !attemptCursorSet {
				// Cutoff before any attempt was skipped: pin the resume
				// cursor to the first unprocessed (drained) key so the next
				// pass starts exactly where this one stopped.
				r.lspDeferredCursor = keys[0]
				r.lspDeferredCursorSet = true
				drainCursorPinned = true
			}
		}
		// drainRecordsPage retires one already-read page without the
		// expensive path. Hydration knowledge is respected: only when the
		// page WAS hydrated may its proven-stale rows be deleted; an
		// unhydrated row can never be classified from its snapshot alone and
		// is always retained as carried.
		drainRecordsPage := func(records []lspSpoolRecord, staleKeys []deferredLSPWorkKey, hydrated bool) bool {
			keys := make([]deferredLSPWorkKey, 0, len(records))
			if hydrated && len(staleKeys) > 0 {
				staleSet := make(map[deferredLSPWorkKey]struct{}, len(staleKeys))
				for _, key := range staleKeys {
					staleSet[key] = struct{}{}
				}
				for _, record := range records {
					if _, dead := staleSet[record.key]; dead {
						continue
					}
					keys = append(keys, record.key)
				}
				if err := r.lspDeferredSpool.deleteKeys(staleKeys); err != nil {
					r.logger.Error("resolver: delete stale deferred LSP work", zap.Error(err))
					return false
				}
			} else {
				for _, record := range records {
					keys = append(keys, record.key)
				}
			}
			excludeDrained(keys)
			if err := r.lspDeferredSpool.markCarried(keys); err != nil {
				r.logger.Error("resolver: mark drained deferred LSP work", zap.Error(err))
				return false
			}
			lspResult.pagesDrained++
			return true
		}
		drainKeySegment := func(from, to *deferredLSPWorkKey) bool {
			after := from
			for {
				readStart := time.Now()
				keys, segDone, err := r.lspDeferredSpool.keysPage(after, to, lspPageRows)
				lspResult.spoolReadDur += time.Since(readStart)
				if err != nil {
					r.logger.Error("resolver: drain deferred LSP spool keys", zap.Error(err))
					return false
				}
				if len(keys) == 0 {
					return true
				}
				excludeDrained(keys)
				lspResult.pagesDrained++
				last := keys[len(keys)-1]
				after = &last
				if segDone {
					return true
				}
			}
		}
		// drainRemaining retires every not-yet-read spool row: exclusions via
		// key-only pages (no payload decode), then ONE carried range-update
		// per traversal segment. Rows stay durable in the spool for the next
		// pass — work may be retried unnecessarily, but is never lost.
		drainRemaining := func() {
			from := iterator.after
			if iterator.wrapped || iterator.start == nil {
				var to *deferredLSPWorkKey
				if iterator.wrapped {
					to = iterator.start
				}
				if drainKeySegment(from, to) {
					if err := r.lspDeferredSpool.markCarriedRange(from, to); err != nil {
						r.logger.Error("resolver: mark drained deferred LSP range", zap.Error(err))
					}
				}
				return
			}
			// Un-wrapped traversal with a resume cursor: the remaining rows
			// are the tail (after, end] plus the wrapped head [begin, start).
			if !drainKeySegment(from, nil) {
				return
			}
			if err := r.lspDeferredSpool.markCarriedRange(from, nil); err != nil {
				r.logger.Error("resolver: mark drained deferred LSP range", zap.Error(err))
				return
			}
			if drainKeySegment(nil, iterator.start) {
				if err := r.lspDeferredSpool.markCarriedRange(nil, iterator.start); err != nil {
					r.logger.Error("resolver: mark drained deferred LSP range", zap.Error(err))
				}
			}
		}
		for {
			// A restart-only pass has no terminal stamping phase to exclude
			// keys from. Leave the untouched suffix in place instead of scanning it.
			if resumeOnly && (lspResult.budgetExhausted || ctx.Err() != nil) {
				break
			}
			spoolReadStart := time.Now()
			records, done, err := iterator.next(lspPageRows)
			lspResult.spoolReadDur += time.Since(spoolReadStart)
			if err != nil {
				r.logger.Error("resolver: read deferred LSP spool", zap.Error(err))
				break
			}
			if len(records) == 0 && done {
				break
			}
			// Cutoff site 1 — after the spool read, before hydration.
			if lspResult.budgetExhausted || lspCutoffTripped() {
				if !lspResult.budgetExhausted {
					lspResult.phaseCutoff = true
				}
				if resumeOnly {
					r.lspDeferredCursor, r.lspDeferredCursorSet = records[0].key, true
					break
				}
				if drainRecordsPage(records, nil, false) && !done {
					drainRemaining()
				}
				break
			}
			hydrateStart := time.Now()
			edges, stale := lspEdgesFromRecords(r.graph, records, r.scope)
			if continuation != nil {
				// A helper may be unavailable on this pass. A skipped check is
				// not a miss: leave it for a master that can ask that provider.
				edges = slices.DeleteFunc(edges, func(de deferredLSPEdge) bool {
					return de.carried && !r.activeLSPHelper().SupportsPath(de.edge.FilePath)
				})
			}
			lspResult.hydrateDur += time.Since(hydrateStart)
			lspResult.deferred += len(edges)
			lspResult.pagesHydrated++
			// Cutoff site 2 — after hydration, before the liveness projection
			// inside the batch resolver.
			if lspCutoffTripped() {
				lspResult.phaseCutoff = true
				if resumeOnly {
					r.lspDeferredCursor, r.lspDeferredCursorSet = records[0].key, true
					break
				}
				if drainRecordsPage(records, stale, true) && !done {
					drainRemaining()
				}
				break
			}
			origKeys := make([]deferredLSPWorkKey, len(edges))
			for i, edge := range edges {
				origKeys[i] = deferredLSPWorkKeyFor(edge)
			}
			pageResult := r.resolveDeferredLSPWithPassBudget(ctx, edges, lspPassBudget)
			lspResult.newlyResolved += pageResult.newlyResolved
			lspResult.resolved += pageResult.resolved
			lspResult.attempted += pageResult.attempted
			lspResult.skipped += pageResult.skipped
			lspResult.budgetExhausted = lspResult.budgetExhausted || pageResult.budgetExhausted
			lspResult.livenessDur += pageResult.livenessDur
			lspResult.attemptsDur += pageResult.attemptsDur
			if len(pageResult.dropped) != 0 || pageResult.writeRefused {
				total.WriteRefused = true
				total.DroppedFiles = append(total.DroppedFiles, pageResult.dropped...)
				lspResult.writeRefused = true
				break // leave this spool page pending
			}
			if pageResult.budgetExhausted && pageResult.skipped > 0 {
				// resolveDeferredLSPWithPassBudget pinned the resume cursor
				// to its first skipped key.
				attemptCursorSet = true
			}
			// Merge the skip exclusions: terminal stamping runs even on a
			// budget-exhausted pass and must see every edge whose LSP verdict
			// is still pending, across all spool pages.
			if len(pageResult.terminalityExcluded) > 0 {
				if lspResult.terminalityExcluded == nil {
					lspResult.terminalityExcluded = make(map[deferredLSPWorkKey]struct{}, len(pageResult.terminalityExcluded))
				}
				for key := range pageResult.terminalityExcluded {
					lspResult.terminalityExcluded[key] = struct{}{}
				}
			}
			// A skipped edge must not remain durably terminal: it still has
			// higher-quality LSP work queued. Clear any prior full-pass stamp in
			// one batch; successful heuristic resolutions already cleared it.
			terminalClears := make([]graph.EdgeReindex, 0, len(pageResult.retry))
			termClones := make([]graph.Edge, 0, len(edges))
			origTerm := make([]deferredLSPEdge, 0, len(pageResult.retry))
			for i, edge := range edges {
				key := origKeys[i]
				if _, retry := pageResult.retry[key]; !retry || edge.edge == nil || !edgeTerminalFlag(edge.edge) {
					continue
				}
				c := *edge.edge
				c.Meta = maps.Clone(edge.edge.Meta)
				clearEdgeTerminal(&c)
				termClones = append(termClones, c)
				origTerm = append(origTerm, pageResult.retry[key])
				terminalClears = append(terminalClears, graph.EdgeReindex{Edge: &termClones[len(termClones)-1], OldTo: edge.edge.To})
			}
			if len(terminalClears) > 0 {
				if !total.applyReindexesWithWindow(r.graph, terminalClears, r.passReindexMaxWait) {
					total.WriteRefused = true
					return lspResult, total.bindingWriteError()
				}
				for i, orig := range origTerm {
					orig.edge.Meta = termClones[i].Meta
				}
				r.noteImportEdgeReindexes(terminalClears)
				// The next startup compares the exact snapshot, including Meta.
				if continuation != nil {
					if err := r.lspDeferredSpool.append(origTerm); err != nil {
						return lspResult, err
					}
				}
			}

			completed := append([]deferredLSPWorkKey(nil), stale...)
			var missed []deferredLSPWorkKey
			carried := make([]deferredLSPWorkKey, 0, len(pageResult.retry))
			for i, edge := range edges {
				key := origKeys[i]
				if _, retry := pageResult.retry[key]; retry {
					if continuation == nil && edge.edge != nil && graph.IsUnresolvedTarget(edge.edge.To) {
						// A reusable resolver will see it in the graph's pending set.
						// A master keeps the whole unasked suffix together until drained.
						completed = append(completed, key)
					} else {
						carried = append(carried, key)
					}
				} else if continuation != nil && graph.IsUnresolvedTarget(edge.edge.To) {
					missed = append(missed, key)
				} else {
					completed = append(completed, key)
				}
			}
			if err := r.lspDeferredSpool.markMissed(missed); err != nil {
				r.logger.Error("resolver: mark deferred LSP misses", zap.Error(err))
				break
			}
			if err := r.lspDeferredSpool.markCarried(carried); err != nil {
				r.logger.Error("resolver: mark deferred LSP retries", zap.Error(err))
				break
			}
			if err := r.lspDeferredSpool.deleteKeys(completed); err != nil {
				r.logger.Error("resolver: delete completed deferred LSP work", zap.Error(err))
				break
			}
			if done {
				break
			}
		}
		pending, err := r.lspDeferredSpool.pendingCount()
		if err != nil {
			return lspResult, err
		}
		if pending == 0 {
			r.closeLSPSpoolLocked()
		}
	}
	lspResult.elapsed = time.Since(lspStart)
	if lspResult.budgetExhausted || lspResult.phaseCutoff {
		r.logger.Warn("resolver: deferred LSP expensive path stopped early",
			zap.Bool("attempt_budget_exhausted", lspResult.budgetExhausted),
			zap.Bool("phase_cutoff_triggered", lspResult.phaseCutoff),
			zap.Duration("budget", r.lspResolvePassBudget),
			zap.Duration("elapsed", lspResult.elapsed),
			zap.Int("attempted", lspResult.attempted),
			zap.Int("resolved", lspResult.resolved),
			zap.Int("skipped", lspResult.skipped),
			zap.Int("pages_drained", lspResult.pagesDrained),
			zap.Int("records_drained", lspResult.recordsDrained),
			zap.String("bound", "attempt budget bounds helper calls; the cutoff stops per-page hydration and liveness — the record-only drain that follows is an unbounded cheap key scan"))
	}
	return lspResult, nil
}
