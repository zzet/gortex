package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Unpublished generations: the inline delete of an empty failed build.
//
// A build that stops before it publishes leaves its generation failed. Most
// such generations hold payload, and the background retirement sweep deletes
// them in bounded, yielding steps. Many hold nothing at all: a build cancelled
// between its reservation and its first write leaves one catalog row and no
// payload. Owing that row to the sweep costs a fence, a retirement pass and a
// place in the backlog for a delete that is a single short transaction, so the
// owner of the failed build deletes it there and then instead.
//
// Two rules keep that safe.
//
//   - The generation is sealed before the delete. A seal still open from the
//     failed build would let a stale handle on the id keep writing; sealed, the
//     payload write gate refuses it. Ids are never reused: once the row is gone
//     the id reads as tombstoned (payloadGenerationTombstoned), which refuses a
//     handle derived from it after the seal is dropped.
//   - The decision and the delete are one writer transaction. It re-reads the
//     state (failed), the references (the delete guard's own query) and the
//     payload (the sweep's own population list), so a retirement fence, a new
//     reference or a late write that lands first turns the delete into a
//     refusal, never into a lost row or a stranded payload.

// SealUnpublished closes a failed, never-published generation to payload
// writes and waits out any writer already past the write gate, as a publish
// does. A generation already sealed or retiring keeps its state.
func (s *Store) SealUnpublished(ctx context.Context, generationID int64) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrCatalogInvalidValue)
	}
	if s.coreless() || generationID <= baseViewGeneration {
		return fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	seal := s.payloadSealFor(generationID)
	for {
		state := seal.state.Load()
		if state == payloadSealSealed || state == payloadSealRetired {
			break
		}
		if seal.state.CompareAndSwap(state, payloadSealSealed) {
			break
		}
	}
	return s.drainPayloadWriters(ctx)
}

// DeleteUnpublishedIfEmpty deletes a failed generation's catalog row when the
// generation holds no payload and nothing references or uses it. The caller
// must have sealed the generation (SealUnpublished) first.
//
// inUse is the external reader lease hook, as for RetirePayloadGeneration; a
// live build flight and a chain fold hold the generation as well.
//
// It reports whether the row was deleted. false with a nil error is an
// ordinary refusal — the generation is not failed, holds payload, is
// referenced, is in use, or is already gone — and the caller owes the
// generation to the retirement sweep as before.
func (s *Store) DeleteUnpublishedIfEmpty(ctx context.Context, generationID int64, inUse func(int64) bool) (bool, error) {
	if ctx == nil {
		return false, fmt.Errorf("%w: nil context", ErrCatalogInvalidValue)
	}
	if s.coreless() || generationID <= baseViewGeneration {
		return false, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	inUseNow := func() bool {
		return s.PayloadBuildFlightActive(generationID) || s.chainFoldHolds(generationID) ||
			(inUse != nil && inUse(generationID))
	}
	if inUseNow() {
		return false, nil
	}
	seal := s.payloadSealFor(generationID)
	sealed := false
	switch seal.state.Load() {
	case payloadSealSealed, payloadSealRetired:
		sealed = true
	}
	// One retiree at a time per generation: a sweep that fenced this id first
	// holds the gate, and the state check below then refuses.
	if err := seal.sweep.retirementGate.LockContext(ctx); err != nil {
		return false, err
	}
	defer seal.sweep.retirementGate.Unlock()

	var base int64
	deleted, gone := false, false
	err := s.Catalog().withTx(ctx, func(tx *sql.Tx) error {
		var state ViewGenerationState
		err := tx.QueryRowContext(ctx,
			`SELECT state FROM view_generations WHERE generation_id = ?`, generationID).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			gone = true
			return nil
		}
		if err != nil {
			return err
		}
		if !sealed {
			// A gone row is a quiet refusal above; a present one must have
			// been sealed by its caller first.
			return fmt.Errorf("%w: generation %d is not sealed", ErrCatalogInvalidValue, generationID)
		}
		if state != ViewGenerationFailed {
			return nil
		}
		referenced, err := viewGenerationRetirementReferencedTx(ctx, tx, generationID)
		if err != nil || referenced {
			return err
		}
		query, args := payloadGenerationRowsProbe(generationID)
		var present bool
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&present); err != nil {
			return err
		}
		if present || inUseNow() {
			return nil
		}
		// Retired, not merely sealed: the analysis plane's admission (which
		// runs under the writer this transaction holds) admits a sealed
		// generation as published. A stale handle on this shared seal must be
		// refused there too once the row is gone.
		seal.state.Store(payloadSealRetired)
		base, err = deleteViewGenerationTx(ctx, tx, generationID)
		if err != nil {
			return err
		}
		deleted = true
		return nil
	})
	if err != nil {
		// Nothing committed: the row is still failed, and the seal still
		// refuses every payload write.
		return false, err
	}
	if gone {
		// Another retiree removed the row; the seal this call minted for it
		// would otherwise outlive the generation.
		s.payloadSeals.CompareAndDelete(generationID, seal)
		return false, nil
	}
	if !deleted {
		return false, nil
	}
	s.ClearStorageFailure(generationID)
	// The removed row's "based" reference on its base went with it.
	noteGenerationReferencesReleased(GenerationReferenceRelease{Removed: generationID, Released: positiveIDs(base)})
	s.payloadSeals.CompareAndDelete(generationID, seal)
	s.resolveLanes.Delete(generationID)
	emitGenerationInvalidation(GenerationInvalidation{
		StoreCore:    s.CoreIdentity(),
		GenerationID: generationID,
		Kind:         GenerationInvalidationRetired,
	})
	return true, nil
}

// generationRowCountsChunk bounds the ids one counter read binds.
const generationRowCountsChunk = 500

// GenerationRowCounts reads the writer-maintained node and edge counts of the
// given generations, summed per generation (row_counters.go). A generation
// with no counter row is absent from the map. ok is false, with no read made,
// while the counters are not installed and seeded.
func (s *Store) GenerationRowCounts(ctx context.Context, generationIDs []int64) (map[int64]int64, bool, error) {
	if ctx == nil {
		return nil, false, fmt.Errorf("%w: nil context", ErrCatalogInvalidValue)
	}
	if !s.RowCountersReady() {
		return nil, false, nil
	}
	out := make(map[int64]int64, len(generationIDs))
	for start := 0; start < len(generationIDs); start += generationRowCountsChunk {
		chunk := generationIDs[start:min(start+generationRowCountsChunk, len(generationIDs))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT view_gen, nodes + edges FROM `+rowCountsTable+
			` WHERE view_gen IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`)`, args...)
		if err != nil {
			return nil, true, err
		}
		for rows.Next() {
			var id, count int64
			if err := rows.Scan(&id, &count); err != nil {
				_ = rows.Close()
				return nil, true, err
			}
			out[id] = count
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, true, err
		}
	}
	return out, true, nil
}
