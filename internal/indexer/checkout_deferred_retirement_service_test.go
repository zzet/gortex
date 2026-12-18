package indexer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func agedRetirementFixture(t *testing.T) (*CheckoutLifecycle, *ViewBuildGate, int64) {
	t.Helper()
	store, id, started := failedRetirementFixture(t)
	l := newGenerationRetirementLifecycle(store, started)
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "refresh_ticket", time.Now() }
	l.interactiveDemand = func() bool { return true }
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	return l, gate, id
}

func TestDeferredRetirementDiscoversAndAgesDebtDuringPendingRequests(t *testing.T) {
	l, _, id := agedRetirementFixture(t)
	l.deferredRetirementEligibleSince.Store(0)
	retired, pending, err := l.SweepDeferredRetirements(t.Context())
	require.NoError(t, err)
	require.Zero(t, retired)
	require.True(t, pending)
	require.Positive(t, l.deferredRetirementEligibleSince.Load())
	require.Zero(t, l.deferredRetirementProgress.Load(), "discovery is not committed retirement progress")
	requireGenerationStateWithPayload(t, l.store, id, store_sqlite.ViewGenerationFailed)
	// This is the same continuing debt, rather than a new idle window for
	// each tiny commit. Pending tickets remain present throughout service.
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	core, logs := observer.New(zap.InfoLevel)
	l.logger = zap.New(core)
	// Each sweep may spend its 50ms budget proving empty nested tables.
	// Twenty calls is not an API convergence guarantee. Keep an explicit
	// bounded driver, matching the concurrent Store retirement control.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for attempt := 0; attempt < 512 && ctx.Err() == nil; attempt++ {
		_, pending, err = l.SweepDeferredRetirements(ctx)
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue // only a shorter internal budget may be resumed
		}
		require.NoError(t, err)
		if !pending {
			break
		}
	}
	require.NoError(t, ctx.Err(), "retirement exceeded its bounded convergence control")
	require.False(t, pending)
	requireGenerationRetired(t, l.store, id)
	require.Zero(t, l.deferredRetirementEligibleSince.Load())
	entries := logs.FilterMessage("indexer: deferred retirement committed a bounded burst").All()
	require.NotEmpty(t, entries)
	var chunks int64
	for _, entry := range entries {
		fields := entry.ContextMap()
		chunks += fields["chunks_committed"].(int64)
		t.Logf("bounded_service=%v", fields)
	}
	require.Greater(t, chunks, int64(1), "service must advance more than one quantum per quiet permit")
}

func TestAgedRetirementYieldsCanceledQuantumBeforeQueuedEditGetsTheLane(t *testing.T) {
	l, gate, id := agedRetirementFixture(t)
	// Keep a permanent interactive waiter while an aged background request
	// qualifies through the existing fairness rule; no new scheduler path.
	gate.backgroundStarvation = 0
	hold, err := gate.Acquire(t.Context(), ViewBuildInteractive)
	require.NoError(t, err)
	gate.mu.Lock()
	gate.interactiveBurst = maxInteractiveBuildBurst
	gate.mu.Unlock()
	var release sync.Once
	unpark := func() { release.Do(hold) }
	ctx, cancel := context.WithCancel(t.Context())
	sweepDone := make(chan error, 1)
	editDone := make(chan error, 1)
	quantumReturned := make(chan struct{})
	sweepJoined, editJoined := false, false
	defer func() {
		cancel()
		unpark()
		if !sweepJoined {
			select {
			case <-sweepDone:
			case <-time.After(5 * time.Second):
				t.Error("retirement did not join")
			}
		}
		if !editJoined {
			select {
			case <-editDone:
			case <-time.After(5 * time.Second):
				t.Error("edit admission did not join")
			}
		}
	}()
	// Keep the production bounded budget (twice that under the race detector)
	// and the existing queued-edit bound. A quantum may legitimately exhaust
	// this budget before committing: cancellation must yield the lane without
	// inventing progress or forgetting the debt. Actual SQLite convergence under
	// continuing demand is covered by TestDeferredRetirementDiscoversAndAgesDebtDuringPendingRequests.
	budget := deferredRetirementBurstDuration
	if indexerRaceDetectorOn {
		budget *= 2
	}
	l.retirementBurst = budget
	var (
		committed  store_sqlite.PayloadRetirementProgress
		firstErr   error
		quantumMu  sync.Mutex
		quantaSeen int
	)
	l.retireQuantum = func(ctx context.Context, generationID int64, inUse func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
		if generationID != id {
			return store_sqlite.PayloadRetirementProgress{}, fmt.Errorf("wrong retirement generation: %d", generationID)
		}
		// Model the observed valid outcome deterministically, rather than asking
		// this runner to complete its first SQLite transaction inside 100ms.
		<-ctx.Done()
		progress, err := store_sqlite.PayloadRetirementProgress{}, ctx.Err()
		quantumMu.Lock()
		if quantaSeen++; quantaSeen == 1 {
			firstErr = err
			close(quantumReturned)
		}
		committed.ChunksCommitted += progress.ChunksCommitted
		committed.RowsDeleted += progress.RowsDeleted
		quantumMu.Unlock()
		return progress, err
	}
	beforeProgress := l.deferredRetirementProgress.Load()
	beforeAge := l.deferredRetirementEligibleSince.Load()
	var pending bool
	go func() {
		_, stillPending, sweepErr := l.SweepDeferredRetirements(ctx)
		pending = stillPending
		sweepDone <- sweepErr
	}()
	require.Eventually(t, func() bool { return gate.Stats().BackgroundQueued == 1 }, 5*time.Second, time.Millisecond)
	go func() {
		permit, err := gate.Acquire(ctx, ViewBuildInteractive)
		if err == nil {
			select {
			case <-quantumReturned:
			default:
				err = errors.New("edit acquired before the canceled quantum returned")
			}
			permit()
			editDone <- err
		} else {
			editDone <- err
		}
	}()
	require.Eventually(t, func() bool { return gate.Stats().InteractiveQueued == 1 }, 5*time.Second, time.Millisecond)
	unpark()
	select {
	case err := <-editDone:
		editJoined = true
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("queued edit did not acquire after bounded service")
	}
	select {
	case err := <-sweepDone:
		sweepJoined = true
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("bounded service did not finish")
	}
	quantumMu.Lock()
	defer quantumMu.Unlock()
	require.Equal(t, 1, quantaSeen, "the expired burst must not start another quantum")
	require.ErrorIs(t, firstErr, context.DeadlineExceeded)
	require.Zero(t, committed.ChunksCommitted)
	require.Zero(t, committed.RowsDeleted)
	require.True(t, pending)
	require.True(t, l.hasDeferredRetirementWork())
	require.Equal(t, beforeProgress, l.deferredRetirementProgress.Load(), "cancellation is not committed progress")
	require.Equal(t, beforeAge, l.deferredRetirementEligibleSince.Load(), "cancellation must not reset the debt age")
	require.True(t, l.retirementDebtAged(time.Now()))
	require.False(t, gate.Stats().Active)
}

func TestAgedRetirementCannotEnterAnActualHeldEditCycle(t *testing.T) {
	l, gate, id := agedRetirementFixture(t)
	permit, err := gate.Acquire(t.Context(), ViewBuildInteractive)
	require.NoError(t, err)
	clear := gate.NoteHolder(ViewBuildLaneHolder{Kind: "checkout_mutation", Priority: "interactive"})
	var release sync.Once
	unpark := func() { release.Do(func() { clear(); permit() }) }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	joined := false
	defer func() {
		cancel()
		unpark()
		if !joined {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("held-cycle cleanup did not join")
			}
		}
	}()
	go func() { _, _, err := l.SweepDeferredRetirements(ctx); done <- err }()
	require.Eventually(t, func() bool { return gate.Stats().BackgroundQueued == 1 }, 5*time.Second, time.Millisecond)
	requireGenerationStateWithPayload(t, l.store, id, store_sqlite.ViewGenerationFailed)
	select {
	case err := <-done:
		joined = true
		t.Fatalf("cleanup entered held edit: %v", err)
	default:
	}
	// Queued service does not retain the sweep mutex needed by explicit work.
	require.True(t, l.retirementSweepMu.TryLock())
	l.retirementSweepMu.Unlock()
	unpark()
	select {
	case err := <-done:
		joined = true
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not resume")
	}
}

// agedRetirementLifecycle is agedRetirementFixture's lifecycle over a failed
// generation the caller already built, so cases that leave the generation as
// they found it can share one.
func agedRetirementLifecycle(store *store_sqlite.Store, started time.Time) (*CheckoutLifecycle, *ViewBuildGate) {
	l := newGenerationRetirementLifecycle(store, started)
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "refresh_ticket", time.Now() }
	l.interactiveDemand = func() bool { return true }
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	return l, gate
}

func TestAgedRetirementRefusalsDoNotInventProgressOrRefreshDebtAge(t *testing.T) {
	// Every case is a refusal, which must leave the failed generation exactly
	// as it found it — each case asserts that before the next one runs — so
	// the cases share one built generation and each gets a fresh lifecycle.
	// build_flight runs last: it is the one case that moves the generation's
	// catalog state (and back) to admit a physical owner.
	store, id, started := failedRetirementFixture(t)
	for _, kind := range []string{"lease", "wal", "sweep_mutex", "build_flight"} {
		t.Run(kind, func(t *testing.T) {
			l, gate := agedRetirementLifecycle(store, started)
			requireGenerationStateWithPayload(t, l.store, id, store_sqlite.ViewGenerationFailed)
			l.owed[id] = struct{}{}
			since := l.deferredRetirementEligibleSince.Load()
			before := l.deferredRetirementProgress.Load()
			switch kind {
			case "lease":
				lease := l.leases.Acquire(id)
				defer lease.Release()
			case "wal":
				l.walBytes = func() int64 { return deferredRetirementWALPause + 1 }
			case "build_flight":
				// Admit the physical owner before failing its output, as in
				// the abandonment handoff that retirement must not interrupt.
				require.NoError(t, l.store.Catalog().SetViewGenerationState(t.Context(), id, store_sqlite.ViewGenerationBuilding, store_sqlite.ViewGenerationFailed))
				flight, leader, _, err := l.store.JoinPayloadBuildFlight(t.Context(), id, false)
				require.NoError(t, err)
				require.True(t, leader)
				defer flight.Complete(nil)
				require.NoError(t, l.store.Catalog().SetViewGenerationState(t.Context(), id, store_sqlite.ViewGenerationFailed, store_sqlite.ViewGenerationBuilding))
			case "sweep_mutex":
				l.retirementSweepMu.Lock()
				defer l.retirementSweepMu.Unlock()
			}
			// Direct service permits the explicit-mutex refusal to be observed
			// without blocking on the inventory phase's existing mutex.
			_, pending, err := l.serveDeferredRetirementBurst(t.Context(), gate, []int64{id}, nil, nil)
			require.NoError(t, err)
			require.True(t, pending)
			require.Equal(t, before, l.deferredRetirementProgress.Load())
			require.Equal(t, since, l.deferredRetirementEligibleSince.Load())
			requireGenerationStateWithPayload(t, l.store, id, store_sqlite.ViewGenerationFailed)
			require.False(t, gate.Stats().Active)
		})
	}
}

func TestRetirementEmptyCommitBeforeCatalogRefusalDoesNotBuyARetry(t *testing.T) {
	l, gate, id := agedRetirementFixture(t)
	l.owed[id] = struct{}{}
	l.retireQuantum = func(context.Context, int64, func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
		return store_sqlite.PayloadRetirementProgress{ChunksCommitted: 1},
			&store_sqlite.GenerationReferencedError{GenerationID: id, Refs: store_sqlite.ViewGenerationReferences{Based: true}}
	}
	before := DeferredRetirementProgress()
	_, pending, err := l.serveDeferredRetirementBurst(t.Context(), gate, []int64{id}, nil, nil)
	require.NoError(t, err)
	require.False(t, pending)
	require.Equal(t, before, DeferredRetirementProgress())
	require.Zero(t, l.deferredRetirementProgress.Load())
	require.True(t, l.retirementParkedNow(id, time.Now()))
}

func TestEligibleRetirementAgeSurvivesPartialDiscoveryAndSmallProgress(t *testing.T) {
	l := &CheckoutLifecycle{}
	now := time.Now()
	l.noteEligibleRetirementDebt(now, true, true)
	l.noteRetirementProgress(now.Add(time.Minute))
	l.noteEligibleRetirementDebt(now.Add(time.Minute), false, false)
	require.Equal(t, now.UnixNano(), l.deferredRetirementEligibleSince.Load())
	require.True(t, l.retirementDebtAged(now.Add(3*time.Minute)))
	l.noteEligibleRetirementDebt(now.Add(3*time.Minute), false, true)
	require.Zero(t, l.deferredRetirementEligibleSince.Load())
}

func TestAgedRetirementDrainsLeavesBeforeReferencedParents(t *testing.T) {
	f := newDedicatedChainFixture(t)
	parent := f.base(store_sqlite.ViewGenerationSuperseded, 0)
	child := f.base(store_sqlite.ViewGenerationSuperseded, parent)
	live := f.base(store_sqlite.ViewGenerationReady, 0)
	f.activate(live)
	l := f.lifecycle(-1)
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "refresh_ticket", time.Now() }
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	// A fixed number of 50 ms bursts is not a convergence guarantee on a slow
	// runner: drive the sweeps with the bounded control the debt test uses. The
	// control is a test bound, so it gets the usual allowance under the race
	// detector, and its expiry is reported by the labelled assertion below, not
	// as a sweep error.
	var retired int
	control := 10 * time.Second
	if indexerRaceDetectorOn {
		control *= 2
	}
	ctx, cancel := context.WithTimeout(t.Context(), control)
	defer cancel()
	for attempt := 0; attempt < 512 && ctx.Err() == nil; attempt++ {
		n, pending, err := l.SweepDeferredRetirements(ctx)
		retired += n
		if errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() != nil {
				break // the control itself expired
			}
			continue // only a shorter internal budget may be resumed
		}
		require.NoError(t, err)
		if !pending {
			break
		}
	}
	require.NoError(t, ctx.Err(), "retirement exceeded its bounded convergence control")
	require.Equal(t, 2, retired)
	requireGenerationRetired(t, f.store, child)
	requireGenerationRetired(t, f.store, parent)
	requireCatalogGenerationPresent(t, f.store, live)
}

func TestAgedRetirementServesFailedLeavesBesideQueuedBuilds(t *testing.T) {
	f := newDedicatedChainFixture(t)
	parent := f.base(store_sqlite.ViewGenerationSuperseded, 0)
	live := f.base(store_sqlite.ViewGenerationReady, parent)
	f.activate(live)
	req := f.request
	req.BaseGenerationID = parent
	first := seedRetirementPayload(t, f.store, req, "failed-first", 512, 0)
	second := seedRetirementPayload(t, f.store, req, "failed-second", 512, 0)
	l := f.lifecycle(-1)
	l.owed[parent] = struct{}{}
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
	l.retirementBurst = time.Second // test grant order, not SQLite speed
	gate := NewViewBuildGate()
	l.SetBuildGate(gate)
	release := holdPromotionTestGate(t, gate)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	var wg sync.WaitGroup
	defer func() { cancel(); release(); wg.Wait() }()

	// Each producer queues first and holds its grant until the next round.
	// The sweep has to commit before the producer can observe the handoff.
	core, logs := observer.New(zap.InfoLevel)
	l.logger = zap.New(core)
	for turn := 0; turn < 2; turn++ {
		// Observe the first real quantum, then leave fenced continuations to
		// the normal runner. Adaptive row counts are not a width signal.
		var requestedWide bool
		l.retireQuantum = func(ctx context.Context, id int64, inUse func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
			l.retireQuantum = nil
			requestedWide = store_sqlite.WideRetirementQuantumRequested(ctx)
			return f.store.RetirePayloadGenerationQuantum(ctx, id, inUse)
		}
		producer := queuePromotionTestAcquisition(t, gate, ViewBuildBackground, nil)
		waitPromotionTestQueued(t, gate, 1)
		logs.TakeAll()
		done := make(chan error, 1)
		wg.Go(func() {
			_, _, err := l.SweepDeferredRetirements(ctx)
			done <- err
		})
		waitPromotionTestQueued(t, gate, 2)
		release()
		release = producer.admitted(t)
		entries := logs.FilterMessage("indexer: deferred retirement committed a bounded burst").All()
		require.Len(t, entries, 1, "queued producer passed aged eligible work")
		fields := entries[0].ContextMap()
		require.Positive(t, fields["rows_deleted"].(int64)+fields["steps_advanced"].(int64)+fields["retired_generations"].(int64))
		require.NoError(t, <-done)
		require.True(t, requestedWide, "a background poll alone forced narrow quanta")
		requireCatalogGenerationPresent(t, f.store, parent)
	}
	release()
	DeferredRetirementLoop{Sweep: l.SweepDeferredRetirements, Progress: DeferredRetirementProgress}.Run(ctx)
	require.NoError(t, ctx.Err())
	requireGenerationRetired(t, f.store, first)
	requireGenerationRetired(t, f.store, second)
	require.True(t, l.retirementParkedNow(parent, time.Now()))
	requireCatalogGenerationPresent(t, f.store, parent)

	// Parked-only debt must not reserve a turn. Removing the last child
	// wakes the same lifecycle and makes the parent eligible again.
	before := gate.Stats().AdmittedBackground
	_, pending, err := l.SweepDeferredRetirements(ctx)
	require.NoError(t, err)
	require.False(t, pending)
	require.Equal(t, before, gate.Stats().AdmittedBackground)
	f.activate(f.base(store_sqlite.ViewGenerationReady, 0))
	wake := DeferredRetirementWake()
	require.NoError(t, f.store.RetirePayloadGeneration(ctx, live, nil))
	select {
	case <-wake:
	default:
		t.Fatal("last child removal did not wake retirement")
	}
	DeferredRetirementLoop{Sweep: l.SweepDeferredRetirements, Progress: DeferredRetirementProgress}.Run(ctx)
	require.NoError(t, ctx.Err())
	requireGenerationRetired(t, f.store, parent)
}

func TestAgedRetirementUsesOneDeadlineAcrossAllQuanta(t *testing.T) {
	l, gate, _ := agedRetirementFixture(t)
	var deadline time.Time
	var calls int
	l.retireQuantum = func(ctx context.Context, id int64, inUse func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
		got, ok := ctx.Deadline()
		require.True(t, ok)
		if deadline.IsZero() {
			deadline = got
		} else {
			require.Equal(t, deadline, got)
		}
		calls++
		progress, err := l.store.RetirePayloadGenerationQuantum(ctx, id, inUse)
		if calls == 2 {
			<-ctx.Done()
			return progress, errors.Join(err, ctx.Err())
		}
		return progress, err
	}
	_, pending, err := l.SweepDeferredRetirements(t.Context())
	require.NoError(t, err)
	require.True(t, pending)
	require.Equal(t, 2, calls)
	require.False(t, gate.Stats().Active)
	require.True(t, l.retirementDebtAged(time.Now()))
}

func TestRetirementBurstDistinguishesAutomaticRollbackFromLiveSQLFailure(t *testing.T) {
	for _, kind := range []string{"expired", "live", "unrelated", "parent_canceled"} {
		t.Run(kind, func(t *testing.T) {
			l, gate, id := agedRetirementFixture(t)
			// The subtests pin how a burst classifies its second quantum's
			// outcome at and after its deadline, not the budget's length: the
			// first real quantum and the second's BeginTx must fit inside it on
			// any runner, and the stubs that need the deadline wait for it.
			l.retirementBurst = time.Second
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "rollback.sqlite"))
			require.NoError(t, err)
			db.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, err = db.Exec(`CREATE TABLE retained(id INTEGER PRIMARY KEY); INSERT INTO retained VALUES(1)`)
			require.NoError(t, err)
			core, logs := observer.New(zap.InfoLevel)
			l.logger = zap.New(core)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var first store_sqlite.PayloadRetirementProgress
			calls := 0
			sentinel := errors.New("unrelated SQL failure after expiration")
			l.retireQuantum = func(burstCtx context.Context, generationID int64, inUse func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
				calls++
				if calls == 1 {
					var err error
					first, err = l.store.RetirePayloadGenerationQuantum(burstCtx, generationID, inUse)
					return first, err
				}
				tx, err := db.BeginTx(burstCtx, nil)
				require.NoError(t, err)
				_, err = tx.ExecContext(burstCtx, `DELETE FROM retained`)
				require.NoError(t, err)
				if kind == "live" {
					require.NoError(t, tx.Rollback())
					require.NoError(t, burstCtx.Err())
				} else {
					if kind == "parent_canceled" {
						cancel()
					}
					<-burstCtx.Done()
					// Witness database/sql's own context rollback before Commit;
					// no manual Rollback generates the expired-path outcome.
					require.Eventually(t, func() bool {
						_, err := tx.ExecContext(context.Background(), `SELECT 1`)
						return errors.Is(err, sql.ErrTxDone)
					}, time.Second, time.Millisecond)
				}
				err = tx.Commit()
				require.ErrorIs(t, err, sql.ErrTxDone)
				if kind == "unrelated" {
					err = sentinel
				}
				return store_sqlite.PayloadRetirementProgress{}, fmt.Errorf("quantum commit: %w", err)
			}
			_, pending, err := l.SweepDeferredRetirements(ctx)
			switch kind {
			case "expired":
				require.NoError(t, err)
			case "live":
				require.ErrorIs(t, err, sql.ErrTxDone)
			case "unrelated":
				require.ErrorIs(t, err, sentinel)
			case "parent_canceled":
				require.ErrorIs(t, err, context.Canceled)
			}
			require.True(t, pending)
			require.Equal(t, 2, calls)
			require.EqualValues(t, 1, first.ChunksCommitted)
			var remaining int
			require.NoError(t, db.QueryRow(`SELECT count(*) FROM retained`).Scan(&remaining))
			require.Equal(t, 1, remaining, "automatic rollback cannot count or retain deleted rows")
			entries := logs.FilterMessage("indexer: deferred retirement committed a bounded burst").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			require.Equal(t, first.ChunksCommitted, fields["chunks_committed"])
			require.Equal(t, first.RowsDeleted, fields["rows_deleted"])
			require.EqualValues(t, first.StepsAdvanced, fields["steps_advanced"])
			require.Zero(t, fields["retired_generations"])
			requireGenerationStateWithPayload(t, l.store, id, store_sqlite.ViewGenerationRetiring)
			require.False(t, gate.Stats().Active)
		})
	}
}

func TestQueuedRetirementContinuesToActualWriterRefusal(t *testing.T) {
	l, gate, id := agedRetirementFixture(t)
	// Keep a permanent interactive waiter while an aged background request
	// qualifies through the existing fairness rule; no new scheduler path.
	gate.backgroundStarvation = 0
	hold, err := gate.Acquire(t.Context(), ViewBuildInteractive)
	require.NoError(t, err)
	gate.mu.Lock()
	gate.interactiveBurst = maxInteractiveBuildBurst
	gate.mu.Unlock()
	var release sync.Once
	unpark := func() { release.Do(hold) }
	ctx, cancel := context.WithCancel(t.Context())
	sweepDone := make(chan error, 1)
	editDone := make(chan time.Time, 1)
	sweepJoined, editJoined := false, false
	defer func() {
		cancel()
		unpark()
		if !sweepJoined {
			select {
			case <-sweepDone:
			case <-time.After(5 * time.Second):
				t.Error("retirement did not join")
			}
		}
		if !editJoined {
			select {
			case <-editDone:
			case <-time.After(5 * time.Second):
				t.Error("edit admission did not join")
			}
		}
	}()
	calls := 0
	l.owed[id] = struct{}{}
	l.retireQuantum = func(ctx context.Context, generationID int64, inUse func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
		calls++
		if calls == 1 {
			return store_sqlite.PayloadRetirementProgress{ChunksCommitted: 1, RowsDeleted: 16}, nil
		}
		return store_sqlite.PayloadRetirementProgress{}, store_sqlite.ErrPayloadRetirementWriteWanted
	}
	go func() { _, _, err := l.SweepDeferredRetirements(ctx); sweepDone <- err }()
	require.Eventually(t, func() bool { return gate.Stats().BackgroundQueued == 1 }, 5*time.Second, time.Millisecond)
	go func() {
		permit, err := gate.Acquire(ctx, ViewBuildInteractive)
		if err == nil {
			editDone <- time.Now()
			permit()
		} else {
			editDone <- time.Time{}
		}
	}()
	require.Eventually(t, func() bool { return gate.Stats().InteractiveQueued == 1 }, 5*time.Second, time.Millisecond)
	from := time.Now()
	unpark()
	select {
	case at := <-editDone:
		editJoined = true
		require.False(t, at.IsZero())
		require.LessOrEqual(t, at.Sub(from), testTimingSlack(100*time.Millisecond))
	case <-time.After(5 * time.Second):
		t.Fatal("queued edit did not acquire after bounded service")
	}
	select {
	case err := <-sweepDone:
		sweepJoined = true
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("bounded service did not finish")
	}
	require.Equal(t, 2, calls, "queued demand permits the next quantum; actual writer refusal stops it")
	// Completion may clear debt; partial work must keep its original age.
	if l.hasDeferredRetirementWork() {
		require.True(t, l.retirementDebtAged(time.Now()))
	}
}

func TestDeferredRetirementSkipsAttachedContractAnalysisAndRetiresOnceDetached(t *testing.T) {
	f := newContractWorkerFixture(t)
	ctx := t.Context()
	req := f.request(t, "repo-a", "attached-contract")
	report, err := RunContractFollowup(ctx, req)
	require.NoError(t, err)
	require.True(t, report.Published)

	l := newGenerationRetirementLifecycle(f.store, time.Now())
	l.leases = f.leases
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)

	retired, pending, err := l.SweepDeferredRetirements(ctx)
	require.NoError(t, err)
	require.Zero(t, retired)
	require.False(t, pending)
	require.Zero(t, l.retirementParkedCount())
	requireCatalogGenerationPresent(t, f.store, report.PayloadGeneration)

	// Advance repo-a to v2, publish v2's attachment, then advance to v3 so v1's
	// historical attachment is no longer referenced by current or previous state.
	prev := f.inputs[0].State
	v2 := prev
	v2.Accepted = false
	v2.InputFingerprint = "repo-a-v2"
	require.NoError(t, f.store.BeginContractInputMutationContext(ctx, &prev, v2, nil))
	require.NoError(t, f.store.AcceptContractInputMutationContext(ctx, v2))
	v2State, found, err := f.store.ContractInputStateContext(ctx, "repo-a", "")
	require.NoError(t, err)
	require.True(t, found)
	f.inputs[0].State = v2State
	delete(f.work, "repo-a")
	req2 := f.request(t, "repo-a", "attached-contract-v2")
	req2.Snapshot.Work = nil
	report2, err := RunContractFollowup(ctx, req2)
	require.NoError(t, err)
	require.True(t, report2.Published)

	v3 := v2State
	v3.Accepted = false
	v3.InputFingerprint = "repo-a-v3"
	require.NoError(t, f.store.BeginContractInputMutationContext(ctx, &v2State, v3, nil))
	require.NoError(t, f.store.AcceptContractInputMutationContext(ctx, v3))

	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	for attempt := 0; attempt < 64; attempt++ {
		_, _, err := l.SweepDeferredRetirements(ctx)
		require.NoError(t, err)
		_, found, err := f.store.Catalog().GetViewGeneration(ctx, report.PayloadGeneration)
		require.NoError(t, err)
		if !found {
			requireCatalogGenerationPresent(t, f.store, report2.PayloadGeneration)
			require.Zero(t, l.retirementParkedCount())
			require.Empty(t, l.owedGenerations())
			return
		}
	}
	t.Fatalf("detached contract_analysis generation %d was not retired", report.PayloadGeneration)
}

func TestDeferredRetirementDropsFalsePositiveLiveContractAttachedDebt(t *testing.T) {
	f := newContractWorkerFixture(t)
	ctx := t.Context()
	req := f.request(t, "repo-a", "live-attached-owed")
	report, err := RunContractFollowup(ctx, req)
	require.NoError(t, err)
	require.True(t, report.Published)

	l := newGenerationRetirementLifecycle(f.store, time.Now())
	l.leases = f.leases
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	l.owed[report.PayloadGeneration] = struct{}{}

	retired, pending, err := l.serveDeferredRetirementBurst(ctx, gate, []int64{report.PayloadGeneration}, nil, nil)
	require.NoError(t, err)
	require.Zero(t, retired)
	require.False(t, pending)
	require.Zero(t, l.retirementParkedCount())
	require.NotContains(t, l.owedGenerations(), report.PayloadGeneration)
	requireCatalogGenerationPresent(t, f.store, report.PayloadGeneration)

	// Non-servable (retiring) contract_analysis generations must never be dropped.
	retReq := f.request(t, "repo-a", "retiring-contract")
	retID := retReq.Payload.ViewGeneration()
	require.NoError(t, retReq.Payload.Close())
	require.NoError(t, l.DeferContractReservationRetirement(ctx, f.store, retID, nil))
	require.False(t, l.dropLiveContractAttachedDebt(ctx, retID, nil))
	require.NoError(t, f.store.Catalog().SetViewGenerationState(ctx, report.PayloadGeneration, store_sqlite.ViewGenerationRetiring, store_sqlite.ViewGenerationReady))
	require.False(t, l.dropLiveContractAttachedDebt(ctx, report.PayloadGeneration, nil))
}

func TestDeferredRetirementDropsFalsePositiveLiveDedicatedActiveDebt(t *testing.T) {
	t.Run("ready active base dropped under lease and retired after advance", func(t *testing.T) {
		f := newDedicatedChainFixture(t)
		live := f.base(store_sqlite.ViewGenerationReady, 0)
		f.activate(live)

		l := f.lifecycle(-1)
		gate := NewViewBuildGate()
		gate.Open()
		l.SetBuildGate(gate)
		l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
		l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
		l.owed[live] = struct{}{}

		// Normal reader leases must not force false-positive parking of the active base.
		lease := l.leases.Acquire(live)
		retired, pending, err := l.serveDeferredRetirementBurst(t.Context(), gate, []int64{live}, nil, nil)
		lease.Release()
		require.NoError(t, err)
		require.Zero(t, retired)
		require.False(t, pending)
		require.Zero(t, l.retirementParkedCount())
		require.NotContains(t, l.owedGenerations(), live)
		requireCatalogGenerationPresent(t, f.store, live)

		// Advancing the active base beyond retention must allow rediscovery and retirement.
		mid := f.base(store_sqlite.ViewGenerationReady, 0)
		f.activate(mid)
		head := f.base(store_sqlite.ViewGenerationReady, 0)
		f.activate(head)
		l.supersededChainRetention = -1
		l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
		for attempt := 0; attempt < 64; attempt++ {
			_, _, err := l.SweepDeferredRetirements(t.Context())
			require.NoError(t, err)
			_, found, err := f.store.Catalog().GetViewGeneration(t.Context(), live)
			require.NoError(t, err)
			if !found {
				return
			}
		}
		t.Fatalf("former active dedicated base %d was not retired after advancing", live)
	})

	t.Run("re-adopted superseded active base is dropped while retiring base is refused", func(t *testing.T) {
		f := newDedicatedChainFixture(t)
		sup := f.base(store_sqlite.ViewGenerationSuperseded, 0)
		f.activate(sup)

		l := f.lifecycle(-1)
		gate := NewViewBuildGate()
		gate.Open()
		l.SetBuildGate(gate)
		l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
		l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
		l.owed[sup] = struct{}{}

		retired, pending, err := l.serveDeferredRetirementBurst(t.Context(), gate, []int64{sup}, nil, nil)
		require.NoError(t, err)
		require.Zero(t, retired)
		require.False(t, pending)
		require.Zero(t, l.retirementParkedCount())
		require.NotContains(t, l.owedGenerations(), sup)

		ret := f.base(store_sqlite.ViewGenerationReady, 0)
		require.NoError(t, f.catalog.BeginViewGenerationRetirement(t.Context(), ret))
		require.False(t, l.dropLiveDedicatedActiveDebt(t.Context(), ret, nil))
		require.NoError(t, f.catalog.SetViewGenerationState(t.Context(), sup, store_sqlite.ViewGenerationRetiring, store_sqlite.ViewGenerationSuperseded))
		require.False(t, l.dropLiveDedicatedActiveDebt(t.Context(), sup, nil))
	})
}

func TestDeferredRetirementDropsFalsePositiveParkedRoutedDebt(t *testing.T) {
	t.Setenv("GORTEX_RETAINED_LAYER_TTL", "10m")
	f := newCoordinatorFixture(t)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 2\n}\n")
	baseNow := time.Now()
	before := coordinatorReconcile(t, c)
	require.Positive(t, before.CommitGenerationID)
	require.Positive(t, before.DirtyGenerationID)

	l := parkedLifecycle(t, f, c)
	l.now = func() time.Time { return baseNow }
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())

	for _, genID := range []int64{before.CommitGenerationID, before.DirtyGenerationID} {
		l.owed[genID] = struct{}{}
		retired, pending, err := l.serveDeferredRetirementBurst(t.Context(), gate, []int64{genID}, nil, nil)
		require.NoError(t, err)
		require.Zero(t, retired)
		require.False(t, pending)
		require.Zero(t, l.retirementParkedCount())
		require.NotContains(t, l.owedGenerations(), genID)
	}
	row, found := f.generation(before.DirtyGenerationID)
	require.True(t, found)
	require.Equal(t, store_sqlite.ViewGenerationReady, row.State)

	// Once cached entries expire past TTL, allowRouted=false must NOT treat
	// parked routed hints as retained (preventing stale route hints from
	// dropping real ErrPayloadGenerationInUse or Based retirement debt).
	future := baseNow.Add(time.Hour)
	l.now = func() time.Time { return future }
	require.False(t, l.dropCoordinatorOwnedRetainedDebt(t.Context(), before.DirtyGenerationID, nil, false))
	require.True(t, l.dropCoordinatorOwnedRetainedDebt(t.Context(), before.DirtyGenerationID, nil, true))

	// Releasing the idle parked checkout re-owes its layers for normal retirement.
	releaseAt := future.Add(8 * 24 * time.Hour)
	l.now = func() time.Time { return releaseAt }
	l.idle.scanned = time.Time{}
	_, err := l.ReleaseIdleCheckouts(t.Context())
	require.NoError(t, err)
	require.Contains(t, l.owedGenerations(), before.CommitGenerationID)
	require.Contains(t, l.owedGenerations(), before.DirtyGenerationID)
}

func TestOrphanedGenerationsExcludesAttachedContractAnalysis(t *testing.T) {
	f := newContractWorkerFixture(t)
	ctx := t.Context()
	req := f.request(t, "repo-a", "orphan-attached-contract")
	report, err := RunContractFollowup(ctx, req)
	require.NoError(t, err)
	require.True(t, report.Published)

	unattachedID := seedLifecycleListingGeneration(t, f.store, store_sqlite.PayloadGenerationRequest{
		OwnerKind:      "dedicated_graph",
		GraphID:        "contract-analysis:orphan-unattached",
		LayerID:        "contract-analysis:orphan-unattached",
		GenerationKind: "contract_analysis",
		ConfigHash:     "worker-config",
		CreatedAt:      1,
	}, store_sqlite.ViewGenerationReady)

	l := newGenerationRetirementLifecycle(f.store, time.Now())
	l.leases = f.leases

	candidateIDs := l.orphanedGenerations(ctx, nil, nil)
	require.Contains(t, candidateIDs, unattachedID)
	require.NotContains(t, candidateIDs, report.PayloadGeneration)

	// Advance repo-a twice so report.PayloadGeneration is no longer referenced
	// by current or previous input state, while v2's attachment remains live.
	prev := f.inputs[0].State
	v2 := prev
	v2.Accepted = false
	v2.InputFingerprint = "repo-a-orphan-v2"
	require.NoError(t, f.store.BeginContractInputMutationContext(ctx, &prev, v2, nil))
	require.NoError(t, f.store.AcceptContractInputMutationContext(ctx, v2))
	v2State, found, err := f.store.ContractInputStateContext(ctx, "repo-a", "")
	require.NoError(t, err)
	require.True(t, found)
	f.inputs[0].State = v2State
	delete(f.work, "repo-a")
	req2 := f.request(t, "repo-a", "orphan-attached-contract-v2")
	req2.Snapshot.Work = nil
	report2, err := RunContractFollowup(ctx, req2)
	require.NoError(t, err)
	require.True(t, report2.Published)

	v3 := v2State
	v3.Accepted = false
	v3.InputFingerprint = "repo-a-orphan-v3"
	require.NoError(t, f.store.BeginContractInputMutationContext(ctx, &v2State, v3, nil))
	require.NoError(t, f.store.AcceptContractInputMutationContext(ctx, v3))

	afterIDs := l.orphanedGenerations(ctx, nil, nil)
	require.Contains(t, afterIDs, report.PayloadGeneration)
	require.NotContains(t, afterIDs, report2.PayloadGeneration)
}

func TestDeferredRetirementBurstHandlesPayloadGenerationInUseWithParkedRetention(t *testing.T) {
	t.Setenv("GORTEX_RETAINED_LAYER_TTL", "10m")
	f := newCoordinatorFixture(t)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 2\n}\n")
	baseNow := time.Now()
	before := coordinatorReconcile(t, c)
	require.Positive(t, before.DirtyGenerationID)

	l := parkedLifecycle(t, f, c)
	l.now = func() time.Time { return baseNow }
	gate := NewViewBuildGate()
	gate.Open()
	l.SetBuildGate(gate)
	l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
	l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
	l.retireQuantum = func(context.Context, int64, func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
		return store_sqlite.PayloadRetirementProgress{}, store_sqlite.ErrPayloadGenerationInUse
	}

	// Active reader lease must block dropCoordinatorOwnedRetainedDebt on ErrPayloadGenerationInUse.
	lease := l.leases.Acquire(before.DirtyGenerationID)
	l.owed[before.DirtyGenerationID] = struct{}{}
	retired, pending, err := l.serveDeferredRetirementBurst(t.Context(), gate, []int64{before.DirtyGenerationID}, nil, nil)
	lease.Release()
	require.NoError(t, err)
	require.Zero(t, retired)
	require.True(t, pending)
	require.Contains(t, l.owedGenerations(), before.DirtyGenerationID)

	// Within TTL with no lease, ErrPayloadGenerationInUse drops false-positive parked cache debt.
	retired, pending, err = l.serveDeferredRetirementBurst(t.Context(), gate, []int64{before.DirtyGenerationID}, nil, nil)
	require.NoError(t, err)
	require.Zero(t, retired)
	require.False(t, pending)
	require.Zero(t, l.retirementParkedCount())
	require.NotContains(t, l.owedGenerations(), before.DirtyGenerationID)

	// Once cached TTL expires, ErrPayloadGenerationInUse passes allowRouted=false so a stale
	// parked routed slot hint cannot suppress real ErrPayloadGenerationInUse debt.
	future := baseNow.Add(time.Hour)
	l.now = func() time.Time { return future }
	l.owed[before.DirtyGenerationID] = struct{}{}
	retired, pending, err = l.serveDeferredRetirementBurst(t.Context(), gate, []int64{before.DirtyGenerationID}, nil, nil)
	require.NoError(t, err)
	require.Zero(t, retired)
	require.True(t, pending)
	require.Contains(t, l.owedGenerations(), before.DirtyGenerationID)
}

func TestDropLiveCatalogDebtGuardsAndBurstCancellation(t *testing.T) {
	ctx := t.Context()

	t.Run("active build flight blocks drop even after generation becomes active", func(t *testing.T) {
		f := newDedicatedChainFixture(t)
		req := f.request
		req.LayerID = "active-flight-base"
		id, handle, err := f.store.BeginPayloadGeneration(ctx, req)
		require.NoError(t, err)
		t.Cleanup(func() {
			if handle != nil {
				_ = handle.Close()
			}
		})
		flight, leader, _, err := f.store.JoinPayloadBuildFlight(ctx, id, false)
		require.NoError(t, err)
		require.True(t, leader)
		defer flight.Complete(nil)
		require.NoError(t, handle.Close())
		handle = nil
		require.NoError(t, f.catalog.SetViewGenerationState(ctx, id, store_sqlite.ViewGenerationReady, store_sqlite.ViewGenerationBuilding))
		f.activate(id)

		l := f.lifecycle(-1)
		require.True(t, f.store.PayloadBuildFlightActive(id))
		require.False(t, l.dropLiveDedicatedActiveDebt(ctx, id, nil))

		flight.Complete(nil)
		require.False(t, f.store.PayloadBuildFlightActive(id))
		require.True(t, l.dropLiveDedicatedActiveDebt(ctx, id, nil))
	})

	t.Run("concurrent stillLive transition re-owes debt instead of dropping it", func(t *testing.T) {
		f := newDedicatedChainFixture(t)
		live := f.base(store_sqlite.ViewGenerationReady, 0)
		f.activate(live)

		l := f.lifecycle(-1)
		l.owed[live] = struct{}{}
		checks := 0
		dropped := l.dropLiveCatalogDebt(ctx, live, nil, func(*store_sqlite.Catalog, store_sqlite.ViewGeneration) bool {
			checks++
			return checks == 1
		})
		require.True(t, dropped)
		require.Equal(t, 2, checks)
		require.Contains(t, l.owedGenerations(), live)
	})

	t.Run("wrong kind and non-active bases are refused", func(t *testing.T) {
		f := newDedicatedChainFixture(t)
		stale := f.base(store_sqlite.ViewGenerationReady, 0)
		active := f.base(store_sqlite.ViewGenerationReady, 0)
		f.activate(active)

		wrongKind := f.request
		wrongKind.LayerID = "dirty-not-dedicated"
		wrongKind.GenerationKind = DirtyLayerGenerationKind
		dirtyID := seedLifecycleListingGeneration(t, f.store, wrongKind, store_sqlite.ViewGenerationReady)

		l := f.lifecycle(-1)
		require.False(t, l.dropLiveDedicatedActiveDebt(ctx, stale, nil))
		require.False(t, l.dropLiveDedicatedActiveDebt(ctx, dirtyID, nil))
		require.False(t, l.dropLiveContractAttachedDebt(ctx, dirtyID, nil))
	})

	t.Run("burst context cancellation skips parkReferencedRetirement", func(t *testing.T) {
		f := newDedicatedChainFixture(t)
		live := f.base(store_sqlite.ViewGenerationReady, 0)
		// Not active in dedicated_graphs so dropLiveDedicatedActiveDebt returns false.
		l := f.lifecycle(-1)
		gate := NewViewBuildGate()
		gate.Open()
		l.SetBuildGate(gate)
		l.foregroundWork = func() (string, time.Time) { return "", time.Time{} }
		l.deferredRetirementEligibleSince.Store(time.Now().Add(-3 * time.Minute).UnixNano())
		l.owed[live] = struct{}{}

		burstCtx, cancel := context.WithCancel(ctx)
		l.retireQuantum = func(context.Context, int64, func(int64) bool) (store_sqlite.PayloadRetirementProgress, error) {
			cancel()
			return store_sqlite.PayloadRetirementProgress{}, &store_sqlite.GenerationReferencedError{
				GenerationID: live,
				Refs:         store_sqlite.ViewGenerationReferences{GraphActive: true},
			}
		}

		retired, pending, err := l.serveDeferredRetirementBurst(burstCtx, gate, []int64{live}, nil, nil)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, retired)
		require.True(t, pending)
		require.Zero(t, l.retirementParkedCount())
	})
}
