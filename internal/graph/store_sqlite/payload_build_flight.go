package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// payloadBuildFlightState is one process-local writer rendezvous for a payload
// generation. The state belongs to storeCore, so every Store handle derived
// from the same open database observes the same writer. It is deliberately not
// persisted: a process restart has no live writer to wait for and a later
// caller must recover a catalog generation still left building.
type payloadBuildFlightState struct {
	done    chan struct{}
	once    sync.Once
	err     error
	waiters atomic.Int64
}

// PayloadBuildFlight is a process-local lease on one generation's physical
// build. Exactly one joined caller is the leader; followers wait for its result
// without sharing or canceling its context.
type PayloadBuildFlight struct {
	core         *storeCore
	generationID int64
	state        *payloadBuildFlightState
	leader       bool
}

// validatePayloadBuildFlight refuses borrowing stale, foreign, or follower
// ownership. The caller must keep the leader live until the borrower releases
// its operation and the caller has installed the resulting generation.
func (s *Store) validatePayloadBuildFlight(f *PayloadBuildFlight, generationID int64) error {
	if f == nil || f.core != s.storeCore || f.generationID != generationID || !f.leader || f.state == nil {
		return fmt.Errorf("%w: invalid borrowed payload build flight", ErrCatalogInvalidValue)
	}
	current, ok := s.payloadBuildFlights.Load(generationID)
	if !ok || current != f.state {
		return fmt.Errorf("%w: borrowed payload build flight is no longer active", ErrCatalogInvalidValue)
	}
	select {
	case <-f.state.done:
		return fmt.Errorf("%w: borrowed payload build flight has completed", ErrCatalogInvalidValue)
	default:
	}
	return nil
}

// ErrInterruptedWithdrawal means the previous writer committed at least one
// private withdrawal slice but lost its in-memory frontier. The reservation
// was fenced failed; a new request can start with an empty generation.
var ErrInterruptedWithdrawal = errors.New("interrupted private generation withdrawal")

// JoinPayloadBuildFlight coalesces physical payload construction by catalog
// generation ID. The returned booleans are mutually exclusive:
//
//   - leader means the caller owns the physical build and must call Complete;
//   - ready means a generation became ready before this caller could join its
//     former flight and can be reused immediately;
//   - otherwise the caller is a follower and must call Wait.
//
// If an adopted generation is still building but its former process-local
// flight is gone, this caller becomes the recovery leader. No lock is persisted,
// so a process restart naturally takes the same recovery path. The adopted
// hint describes allocation history, never current catalog write authority.
func (s *Store) JoinPayloadBuildFlight(
	ctx context.Context,
	generationID int64,
	adopted bool,
) (flight *PayloadBuildFlight, leader, ready bool, err error) {
	if ctx == nil {
		return nil, false, false, fmt.Errorf("%w: nil context", ErrCatalogInvalidValue)
	}
	if s == nil || s.storeCore == nil {
		return nil, false, false, fmt.Errorf("%w: payload build flight needs an open store", ErrCatalogInvalidValue)
	}
	if generationID <= 0 {
		return nil, false, false, fmt.Errorf("%w: payload build flight generation %d", ErrCatalogInvalidValue, generationID)
	}

	candidate := &payloadBuildFlightState{done: make(chan struct{})}
	actual, loaded := s.payloadBuildFlights.LoadOrStore(generationID, candidate)
	state := actual.(*payloadBuildFlightState)
	flight = &PayloadBuildFlight{
		core:         s.storeCore,
		generationID: generationID,
		state:        state,
		leader:       !loaded,
	}
	if loaded {
		return flight, false, false, nil
	}
	// Pin before observing catalog state so the collector's post-fence ownership
	// check cannot miss an already admitted physical leader. A losing leader
	// completes/removes its flight before returning; loaded followers share that
	// terminal result through the existing rendezvous.
	// Test the durable withdrawal fence only after winning the flight.
	// Allocation history is not authority: the original allocator may have
	// arrived here after an adopter already wrote and left. Keep this in the
	// same catalog read as the lifecycle check.
	var lifecycle ViewGenerationState
	var interrupted bool
	readErr := s.db.QueryRowContext(ctx, `SELECT state, EXISTS(
 SELECT 1 FROM generation_producer_completeness WHERE view_gen=generation_id AND state=? AND reason=?)
 FROM view_generations WHERE generation_id=?`, string(ProducerStateBuilding), withdrawalReason, generationID).Scan(&lifecycle, &interrupted)
	if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
		flight.Complete(readErr)
		return nil, false, false, readErr
	}
	label := "payload generation"
	if adopted {
		label = "adopted payload generation"
	}
	if errors.Is(readErr, sql.ErrNoRows) {
		readErr = fmt.Errorf("%w: %s %d disappeared", ErrCatalogInvalidValue, label, generationID)
		flight.Complete(readErr)
		return nil, false, false, readErr
	}
	switch lifecycle {
	case ViewGenerationReady:
		flight.Complete(nil)
		return nil, false, true, nil
	case ViewGenerationBuilding:
		if interrupted {
			// Leave the reservation alone while a fresh attempt would still
			// be refused. Never rebuild a frontier from the surviving subset.
			err := s.awaitWarmupWAL(ctx, withdrawalWaitBudget)
			if err == nil {
				err = s.Catalog().FailViewGeneration(ctx, generationID, ErrInterruptedWithdrawal.Error(), ViewGenerationBuilding)
			}
			if err == nil {
				err = ErrInterruptedWithdrawal
			}
			flight.Complete(err)
			return nil, false, false, err
		}
		return flight, true, false, nil
	default:
		readErr = fmt.Errorf("%w: %s %d is %q", ErrCatalogInvalidValue, label, generationID, lifecycle)
		flight.Complete(readErr)
		return nil, false, false, readErr
	}
}

// FailIdlePayloadBuild fails a released building reservation only if no
// physical writer has adopted it. Claim the same rendezvous as Join before
// changing the catalog. A later join either observes the failed row or waits
// on this claim and receives its refusal.
func (s *Store) FailIdlePayloadBuild(ctx context.Context, generationID int64, reason string) (bool, error) {
	if ctx == nil || s.coreless() || generationID <= baseViewGeneration {
		return false, fmt.Errorf("%w: invalid payload reservation %d", ErrCatalogInvalidValue, generationID)
	}
	state := &payloadBuildFlightState{done: make(chan struct{})}
	if _, loaded := s.payloadBuildFlights.LoadOrStore(generationID, state); loaded {
		return false, nil
	}
	flight := &PayloadBuildFlight{core: s.storeCore, generationID: generationID, state: state, leader: true}
	err := s.Catalog().FailViewGeneration(ctx, generationID, reason, ViewGenerationBuilding)
	if err != nil {
		flight.Complete(err)
		return false, err
	}
	flight.Complete(fmt.Errorf("%w: %s", ErrCatalogStaleGuard, reason))
	return true, nil
}

// Wait waits for the physical writer without transferring cancellation to it.
// A canceled follower leaves the flight intact for the leader and other
// followers.
func (f *PayloadBuildFlight) Wait(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrCatalogInvalidValue)
	}
	if f == nil || f.state == nil {
		return fmt.Errorf("%w: nil payload build flight", ErrCatalogInvalidValue)
	}
	f.state.waiters.Add(1)
	defer f.state.waiters.Add(-1)
	select {
	case <-f.state.done:
		return f.state.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Complete publishes the leader's process-local result to its followers and
// removes the rendezvous. It is idempotent; a follower calling it is a no-op.
func (f *PayloadBuildFlight) Complete(err error) {
	if f == nil || f.state == nil || f.core == nil || !f.leader {
		return
	}
	f.state.once.Do(func() {
		f.state.err = err
		close(f.state.done)
		f.core.payloadBuildFlights.CompareAndDelete(f.generationID, f.state)
	})
}

// PayloadBuildFlightWaiters reports how many followers currently wait on a
// generation's in-process writer. It is lock-free diagnostic state and returns
// zero after the flight completes or when the generation has no live writer.
func (s *Store) PayloadBuildFlightWaiters(generationID int64) int64 {
	if s == nil || s.storeCore == nil {
		return 0
	}
	value, ok := s.payloadBuildFlights.Load(generationID)
	if !ok {
		return 0
	}
	return value.(*payloadBuildFlightState).waiters.Load()
}

// PayloadBuildFlightActive reports whether this process currently owns the
// physical writer rendezvous for a generation. Retirement uses it as a
// process-local lease: a catalog row may be old because it was adopted after a
// restart, but it is not abandoned while a recovery leader is actively
// building it.
func (s *Store) PayloadBuildFlightActive(generationID int64) bool {
	if s == nil || s.storeCore == nil || generationID <= 0 {
		return false
	}
	_, ok := s.payloadBuildFlights.Load(generationID)
	return ok
}
