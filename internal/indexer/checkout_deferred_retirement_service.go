package indexer

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

const (
	deferredRetirementBurstDuration = 50 * time.Millisecond
	deferredRetirementBurstChunks   = 128
	// A burst nobody waits on runs toward the idle slice.
	deferredRetirementIdleBurstDuration = deferredRetirementSliceBudget
	deferredRetirementIdleBurstChunks   = 4096
)

// noteEligibleRetirementDebt starts the debt clock on eligible work and
// clears it when a complete discovery finds none (retirementDebtDrained).
// Debt that drains while work stays parked keeps, per parked generation, the
// age it had reached when that generation was parked, and a generation a
// release brings back runs on its own clock started that age ago: a parent
// released later is the same debt, not a new idle window. Only that
// generation carries the age — debt beside it, and debt that arrives after an
// idle drain, keeps the shared clock and its stand-down. Only time spent
// eligible counts, so a generation parked for an hour does not come back aged
// by that hour.
func (l *CheckoutLifecycle) noteEligibleRetirementDebt(now time.Time, eligible, complete bool) {
	if eligible {
		l.deferredRetirementEligibleSince.CompareAndSwap(0, now.UnixNano())
	} else if complete {
		l.retirementDebtDrained(now)
	}
}

// retirementDebtDrained clears the debt clock: no eligible debt is left, so
// no released generation is waiting on its own clock either. Work still
// parked keeps the age the debt had reached aside (keepParkedDebtAge).
func (l *CheckoutLifecycle) retirementDebtDrained(time.Time) {
	since := l.deferredRetirementEligibleSince.Swap(0)
	l.coordMu.Lock()
	l.retirementReleasedAged = nil
	l.coordMu.Unlock()
	if l.retirementParkedCount() == 0 || since == 0 {
		return
	}
	l.keepParkedDebtAge(time.Unix(0, since))
}

func (l *CheckoutLifecycle) retirementDebtAged(now time.Time) bool {
	return l.retirementClockAged(l.deferredRetirementEligibleSince.Load(), now)
}

// retirementClockAged reports a debt clock (unix nanos, 0 unset) past the
// starvation limit.
func (l *CheckoutLifecycle) retirementClockAged(since int64, now time.Time) bool {
	limit := l.retirementStarvationLimit
	if limit == 0 {
		limit = deferredRetirementStarvationLimit
	}
	return since != 0 && (limit < 0 || now.Sub(time.Unix(0, since)) >= limit)
}

// Refuse before queueing as well as between quanta: never reserve the lane
// waiting for a reset. A pass with no progress gets the worker's base pause.
func (l *CheckoutLifecycle) retirementWALBlocked() bool {
	wal := l.walSinceReset()
	if wal <= deferredRetirementWALPause {
		return false
	}
	l.noteRetirementWALPause(wal)
	l.store.RequestWALReclaim()
	return true
}

// serveDeferredRetirementBurst is the permit-backed daemon path. Waiting for
// the fair background lane consumes no cycle lock or writer; the one shared
// active deadline bounds every quantum, catalog fence and cursor advance.
// Queued edits get the lane back within the existing bounded burst. Queue
// presence alone does not discard its budget; an actual writer can still
// interrupt a transaction through the Store.
func (l *CheckoutLifecycle) serveDeferredRetirementBurst(
	ctx context.Context, gate *ViewBuildGate, ordered []int64,
	owners map[int64]*CheckoutCoordinator, discoveryErr error, detach *store_sqlite.DedicatedBaseRelease,
) (retired int, pending bool, err error) {
	if l.retirementWALBlocked() {
		return 0, true, discoveryErr
	}
	// Read the candidates' shapes before taking the lane: the burst's time
	// is for deleting.
	shapes := l.retirementShapes(ctx, ordered)
	queuedAt := time.Now()
	debtAge := time.Duration(0)
	if since := l.retirementDebtSince(ordered); since != 0 {
		debtAge = queuedAt.Sub(time.Unix(0, since))
	}
	release, err := gate.acquireRetirement(ctx, debtAge)
	if err != nil {
		return 0, true, errors.Join(discoveryErr, err)
	}
	defer release()
	admittedAt := time.Now()
	debtSince := l.retirementDebtSince(ordered)
	clearHolder := gate.NoteHolder(ViewBuildLaneHolder{Kind: "payload_retirement", Priority: "background"})
	defer clearHolder()
	// A queued background build rules out the long idle slice, not wide
	// transactions. Foreground demand (including recent edits), a fold or a
	// synchronous sweep still gets the short budget and narrow transactions.
	coordinators := l.registeredCoordinators()
	pace := func() (wide, background bool) {
		interactive, background := gate.retirementDemand()
		if interactive || l.retirementSweepWaiting.Load() > 0 ||
			!l.retirementPaceNow(time.Now(), false).idleFor(deferredRetirementStarvedIdle) ||
			l.chainFoldInFlight() || l.interactiveWriteWanted(coordinators) {
			return false, background
		}
		return true, background
	}
	wide, background := pace()
	bounded := deferredRetirementBurstDuration
	if l.retirementBurst > 0 {
		bounded = l.retirementBurst
	}
	budget, maxAttempts := bounded, deferredRetirementBurstChunks
	if wide && !background {
		budget, maxAttempts = deferredRetirementIdleBurstDuration, deferredRetirementIdleBurstChunks
		if l.retirementIdleBurst > 0 {
			budget = l.retirementIdleBurst
		}
	}
	burstCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	// A synchronous cleanup may still own the sweep mutex. Waiting for it
	// under the build lane would invert ownership, so retry without blocking.
	if !l.retirementSweepMu.TryLock() {
		return 0, true, discoveryErr
	}
	defer l.retirementSweepMu.Unlock()
	// The permit excludes active checkout work. Off-lane folds retain exact
	// sources and continuously own their destination through landing; the
	// per-generation Store fences below protect those without blocking siblings.
	if l.editCycleHoldsBuildLane() {
		deferredRetirementPreemptions.Add(1)
		noteRetirementStandDown("edit_cycle")
		return 0, true, discoveryErr
	}
	if detach != nil {
		changed := l.tryDedicatedRelease(burstCtx, *detach)
		if len(ordered) == 0 || burstCtx.Err() != nil {
			pending = changed || len(ordered) > 0 || l.hasDeferredRetirementWork()
			if !pending {
				l.retirementDebtDrained(time.Now())
			}
			return 0, pending, ctx.Err()
		}
	}
	mark := l.store.WALWriteMark()
	var committed store_sqlite.PayloadRetirementProgress
	var touched []int64
	defer func() {
		// A no-op commit before a refused catalog delete is not progress:
		// it must not buy an immediate retry from the worker.
		if committed.RowsDeleted == 0 && committed.StepsAdvanced == 0 && !committed.CatalogRemoved {
			return
		}
		deferredRetirementCommitted.Add(committed.ChunksCommitted + int64(retired))
		l.noteRetirementProgress(time.Now())
		if l.logger != nil {
			wal := store_sqlite.WALWrittenBetween(mark, l.store.WALWriteMark())
			l.logger.Info("indexer: deferred retirement committed a bounded burst",
				zap.Int64s("generations", touched),
				zap.Int("generations_touched", len(touched)),
				zap.Int64("rows_deleted", committed.RowsDeleted),
				zap.Int64("chunks_committed", committed.ChunksCommitted),
				zap.Int("steps_advanced", committed.StepsAdvanced),
				zap.Int("retired_generations", retired),
				zap.Duration("lane_wait", admittedAt.Sub(queuedAt)),
				zap.Duration("lane_hold", time.Since(admittedAt)),
				zap.Duration("debt_age", admittedAt.Sub(time.Unix(0, debtSince))),
				zap.Int("interactive_queued", gate.Stats().InteractiveQueued),
				zap.Bool("wal_delta_valid", wal.Valid), zap.Int64("wal_bytes", wal.Bytes))
		}
	}()
	pending = true
	// Finish what was started (checkout_deferred_retirement_order.go): the
	// burst stays on its generation while quanta commit, and the next burst
	// resumes it.
	generationID := l.pickDeferredRetirement(ordered, shapes, admittedAt)
	var servedChunks int64
	fenced := map[int64]bool{}
	defer func() { l.noteDeferredRetirementServed(generationID, servedChunks > 0, false, time.Now()) }()
	for attempts := 0; attempts < maxAttempts && len(ordered) > 0; attempts++ {
		if burstCtx.Err() != nil {
			break
		}
		// Return a contested turn after a productive transaction, even if
		// an edit arrived during it. Do not spend the remaining budget on
		// narrow deletes. Empty-table proofs may continue up to the cap.
		if attempts > 0 {
			wasWide := wide
			if wide {
				wide, background = pace()
			}
			if (background || wasWide && !wide) && (committed.RowsDeleted > 0 || committed.CatalogRemoved) {
				break
			}
			if (!wide || background) && time.Since(admittedAt) >= bounded {
				break
			}
		}
		if l.editCycleHoldsBuildLane() {
			noteRetirementStandDown("edit_cycle")
			break
		}
		if l.retirementWALBlocked() {
			break
		}
		quantumCtx := burstCtx
		if wide {
			quantumCtx = store_sqlite.WithWideRetirementQuantum(burstCtx)
		}
		// Preserve both lifecycle leases/flight checks and the exact
		// coordinator's retained ancestry, even if it was unregistered.
		useCtx := quantumCtx
		inUse := func(id int64) bool {
			owner := owners[id]
			return l.deferredRetirementInUseContext(useCtx, id) || owner != nil && owner.retirementInUseContext(useCtx, id)
		}
		if wide {
			quantumCtx = store_sqlite.WithRetirementCompanions(quantumCtx, retirementCompanions(ordered, shapes, generationID), inUse)
		}
		runQuantum := l.retireQuantum
		if runQuantum == nil {
			// Fence once per burst: the first quantum on a generation runs
			// the full preamble, the rest continue the fence it took.
			runQuantum = l.store.RetirePayloadGenerationQuantum
			if fenced[generationID] {
				runQuantum = l.store.RetirePayloadGenerationQuantumFenced
			}
		}
		if len(touched) == 0 || touched[len(touched)-1] != generationID {
			touched = append(touched, generationID)
		}
		releaseSeq := retirementReleaseSeq()
		progress, retireErr := runQuantum(quantumCtx, generationID, inUse)
		parked := false
		dropped := false
		// database/sql may finish an automatic context rollback before the
		// caller reaches Commit. Only the cancelled burst makes ErrTxDone a
		// budget/cancellation outcome; a live transaction error stays fatal.
		if errors.Is(retireErr, sql.ErrTxDone) && burstCtx.Err() != nil {
			retireErr = burstCtx.Err()
		}
		if l.retirementWALPaused.Load() && (progress.RowsDeleted > 0 || progress.StepsAdvanced > 0 || progress.CatalogRemoved) {
			l.retirementWALPaused.Store(false)
		}
		committed.RowsDeleted += progress.RowsDeleted
		committed.ChunksCommitted += progress.ChunksCommitted
		committed.StepsAdvanced += progress.StepsAdvanced
		servedChunks += progress.ChunksCommitted
		for _, companion := range progress.Companions {
			id := companion.GenerationID
			touched = append(touched, id)
			committed.CatalogRemoved = true
			retired++
			l.deferredRetirementLastRemoved.Store(time.Now().Unix())
			l.forgetDeferredRetirement(id, owners[id], true)
			l.unparkRetirement(id)
			if companion.ReleasedSupersededBase > 0 {
				l.oweRetirement(companion.ReleasedSupersededBase)
			}
			ordered = withoutGeneration(ordered, id)
		}
		if progress.ChunksCommitted > 0 {
			fenced[generationID] = true
		}
		if progress.CatalogRemoved {
			committed.CatalogRemoved = true
			retired++
			l.deferredRetirementLastRemoved.Store(time.Now().Unix())
			l.forgetDeferredRetirement(generationID, owners[generationID], true)
			l.unparkRetirement(generationID)
			if progress.ReleasedSupersededBase > 0 {
				l.oweRetirement(progress.ReleasedSupersededBase)
			}
		} else if errors.Is(retireErr, store_sqlite.ErrCatalogNotFound) {
			l.forgetDeferredRetirement(generationID, owners[generationID], false)
		} else if retirementStillReferenced(retireErr) {
			// A cache-hit/flip race or cross-checkout sharedCommit adoption can
			// leave a live routed/retained generation in l.owed. Because
			// Store.retirePayloadGeneration checks catalog references before
			// inUseNow(), drop live coordinator-owned servable entries before
			// falling back to parking.
			var referenced *store_sqlite.GenerationReferencedError
			hasRefs := errors.As(retireErr, &referenced)
			allowRouted := hasRefs && referenced.Refs.Routed
			allowGraphActive := hasRefs && referenced.Refs.GraphActive
			allowContractAttached := hasRefs && referenced.Refs.ContractAttached
			if l.dropCoordinatorOwnedRetainedDebt(burstCtx, generationID, owners[generationID], allowRouted) ||
				(allowGraphActive && l.dropLiveDedicatedActiveDebt(burstCtx, generationID, owners[generationID])) ||
				(allowContractAttached && l.dropLiveContractAttachedDebt(burstCtx, generationID, owners[generationID])) {
				dropped = true
			} else if burstCtx.Err() != nil {
				// Burst deadline/preemption expired while checking servability; stop
				// the burst instead of falsely parking a live coordinator-owned layer.
				break
			} else {
				l.parkReferencedRetirement(generationID, time.Now(), releaseSeq, retireErr)
				parked = true
			}
		} else if errors.Is(retireErr, store_sqlite.ErrPayloadGenerationInUse) {
			// A live coordinator may have retained this servable generation after
			// discovery (publish-then-retain race) or via cross-checkout commit
			// sharing. That coordinator now owns its eviction/teardown handover,
			// so drop the false-positive debt instead of spinning at 1 Hz. Real
			// reader leases, active build flights, chain folds, and non-servable
			// rows stay owed and rotate to siblings.
			dropped = l.dropCoordinatorOwnedRetainedDebt(burstCtx, generationID, owners[generationID], false)
		} else if errors.Is(retireErr, store_sqlite.ErrPayloadRetirementWriteWanted) {
			deferredRetirementPreemptions.Add(1)
			break
		} else if errors.Is(retireErr, context.DeadlineExceeded) && ctx.Err() == nil {
			break
		} else if retireErr != nil && !errors.Is(retireErr, store_sqlite.ErrPayloadSweepBudgetExhausted) {
			return retired, true, errors.Join(discoveryErr, retireErr)
		}
		if errors.Is(retireErr, store_sqlite.ErrPayloadSweepBudgetExhausted) && progress.ChunksCommitted == 0 {
			// The Store's own WAL observation refused admission. This is
			// neither an empty-source proof nor a reason to churn siblings.
			l.noteRetirementWALPause(l.walSinceReset())
			break
		}
		// A parked generation rotates whatever it committed: a fenced
		// continuation on a swept generation commits an empty quantum before
		// the catalog refuses it, and staying on it would repeat that refusal
		// for the rest of the burst.
		if progress.CatalogRemoved || progress.ChunksCommitted == 0 || parked || dropped {
			l.noteDeferredRetirementServed(generationID, false, progress.CatalogRemoved, time.Now())
			ordered = withoutGeneration(ordered, generationID)
			servedChunks = 0
			if len(ordered) > 0 {
				generationID = l.pickDeferredRetirement(ordered, shapes, time.Now())
			}
		}
	}
	pending = l.hasDeferredRetirementWork() || discoveryErr != nil
	if !pending {
		l.retirementDebtDrained(time.Now())
	}
	if ctx.Err() != nil {
		return retired, pending, errors.Join(discoveryErr, ctx.Err())
	}
	return retired, pending, discoveryErr
}

func (l *CheckoutLifecycle) forgetDeferredRetirement(id int64, owner *CheckoutCoordinator, collected bool) {
	l.removeOwedRetirement(id)
	if owner != nil {
		owner.mu.Lock()
		delete(owner.backlog, id)
		owner.mu.Unlock()
		if collected {
			viewmetrics.Count(viewmetrics.GenerationSweepCollectedTotal, viewmetrics.SweepCheckout)
		}
	}
}

// dropCoordinatorOwnedRetainedDebt clears false-positive retirement debt when
// generationID is servable, neither leased nor in an active build flight, and
// owned by a live registered coordinator's reuse cache or active route.
// Returns true when handled (including if a concurrent eviction forced an
// immediate re-owe so the caller skips parking).
func (l *CheckoutLifecycle) dropCoordinatorOwnedRetainedDebt(
	ctx context.Context, generationID int64, owner *CheckoutCoordinator, allowRouted bool,
) bool {
	if l == nil || generationID <= 0 {
		return false
	}
	if l.leases != nil && l.leases.InUse(generationID) {
		return false
	}
	if l.store != nil && l.store.PayloadBuildFlightActive(generationID) {
		return false
	}
	inMem := l.anyRegisteredCoordinatorRetains(generationID) ||
		(allowRouted && l.anyRegisteredCoordinatorRoutedHint(generationID)) ||
		l.anyParkedCheckoutRetains(generationID, l.clock(), allowRouted)
	if !inMem && !allowRouted {
		return false
	}
	cat := l.catalogHandle()
	if cat == nil {
		return false
	}
	row, found, err := cat.GetViewGeneration(ctx, generationID)
	if err != nil || !found || !servableGeneration(row.State) {
		return false
	}
	if !inMem && allowRouted && !l.anyRegisteredCoordinatorRoutesInCatalog(ctx, generationID) {
		return false
	}

	l.forgetDeferredRetirement(generationID, owner, false)
	for _, coordinator := range l.registeredCoordinators() {
		coordinator.mu.Lock()
		delete(coordinator.backlog, generationID)
		coordinator.mu.Unlock()
	}
	l.unparkRetirement(generationID)

	if !l.anyRegisteredCoordinatorRetains(generationID) &&
		(!allowRouted || !l.anyRegisteredCoordinatorRoutedHint(generationID)) &&
		!l.anyParkedCheckoutRetains(generationID, l.clock(), allowRouted) {
		l.oweRetirement(generationID)
	}
	return true
}

// dropLiveCatalogDebt clears false-positive retirement debt when generationID
// is servable, outside any build flight, and still satisfies stillLive. The
// second stillLive check is a plain read to re-owe an immediate concurrent
// pointer advance or detach; if one lands after it, rediscovery (each sweep
// pass, and orphanedGenerations at startup) is the safety net.
func (l *CheckoutLifecycle) dropLiveCatalogDebt(
	ctx context.Context,
	generationID int64,
	owner *CheckoutCoordinator,
	stillLive func(*store_sqlite.Catalog, store_sqlite.ViewGeneration) bool,
) bool {
	if l == nil || generationID <= 0 {
		return false
	}
	if l.store != nil && l.store.PayloadBuildFlightActive(generationID) {
		return false
	}
	cat := l.catalogHandle()
	if cat == nil {
		return false
	}
	row, found, err := cat.GetViewGeneration(ctx, generationID)
	if err != nil || !found || !servableGeneration(row.State) || !stillLive(cat, row) {
		return false
	}
	l.forgetDeferredRetirement(generationID, owner, false)
	for _, coordinator := range l.registeredCoordinators() {
		coordinator.mu.Lock()
		delete(coordinator.backlog, generationID)
		coordinator.mu.Unlock()
	}
	l.unparkRetirement(generationID)
	if !stillLive(cat, row) {
		l.oweRetirement(generationID)
	}
	return true
}

// dropLiveDedicatedActiveDebt clears false-positive retirement debt for a
// dedicated graph's current active base generation (including re-adopted
// pre-floor superseded bases).
func (l *CheckoutLifecycle) dropLiveDedicatedActiveDebt(
	ctx context.Context, generationID int64, owner *CheckoutCoordinator,
) bool {
	return l.dropLiveCatalogDebt(ctx, generationID, owner, func(cat *store_sqlite.Catalog, row store_sqlite.ViewGeneration) bool {
		if !dedicatedBaseGenerationRow(row) {
			return false
		}
		dg, found, err := cat.GetDedicatedGraph(ctx, row.GraphID)
		return err == nil && found && dg.ActiveGenerationID == generationID
	})
}

// dropLiveContractAttachedDebt clears false-positive retirement debt for a
// live contract_analysis generation still referenced by contract attachments.
func (l *CheckoutLifecycle) dropLiveContractAttachedDebt(
	ctx context.Context, generationID int64, owner *CheckoutCoordinator,
) bool {
	return l.dropLiveCatalogDebt(ctx, generationID, owner, func(cat *store_sqlite.Catalog, row store_sqlite.ViewGeneration) bool {
		if row.GenerationKind != "contract_analysis" {
			return false
		}
		refs, err := cat.ViewGenerationReferences(ctx, generationID)
		return err == nil && refs.ContractAttached
	})
}
