package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// RetirementCompanionLimit bounds how many generations one quantum fences
// beside its own. The quantum's time budget usually ends it first.
const RetirementCompanionLimit = 19

// RetiredCompanion names a generation a quantum removed beside its own.
type RetiredCompanion struct {
	GenerationID int64
	// ReleasedSupersededBase is PayloadRetirementProgress's, for this one.
	ReleasedSupersededBase int64
}

type retirementCompanionsKey struct{}

type retirementCompanionRequest struct {
	ids   []int64
	inUse func(int64) bool
}

// WithRetirementCompanions offers a wide quantum further generations to retire
// in the same transaction once its own is empty and its budget is not spent.
// A save leaves a small generation, and neighbouring ones clear the same pages:
// a transaction logs such a page once, where one transaction each logs it again
// every time. The budget, and what happens when a writer queues, are the
// quantum's own, so a companion never makes a writer wait longer.
//
// A companion is optional work: one that is referenced, in use or being
// retired elsewhere is left alone, for its own quantum to report.
func WithRetirementCompanions(ctx context.Context, ids []int64, inUse func(int64) bool) context.Context {
	return context.WithValue(ctx, retirementCompanionsKey{}, retirementCompanionRequest{ids: ids, inUse: inUse})
}

// retiredCatalogRow is a catalog row deleted inside a quantum transaction.
type retiredCatalogRow struct {
	base           int64
	baseSuperseded bool
}

type retirementCompanion struct {
	row     ViewGeneration
	seal    *payloadSeal
	hints   payloadQuantumHints
	walked  bool
	removed int64
	retired *retiredCatalogRow
}

type retirementCompanions []*retirementCompanion

func (c retirementCompanions) release() {
	for _, companion := range c {
		companion.seal.sweep.retirementGate.Unlock()
	}
}

// fenceRetirementCompanions fences the offered generations exactly as their
// own quantum would and returns the ones this quantum may delete, with their
// retirement gates held. Each fence is its own short transaction, committed
// before the payload transaction starts.
func (s *Store) fenceRetirementCompanions(ctx context.Context, generationID int64) (fenced retirementCompanions) {
	request, ok := ctx.Value(retirementCompanionsKey{}).(retirementCompanionRequest)
	if !ok || !WideRetirementQuantumRequested(ctx) {
		return nil
	}
	seen := []int64{generationID}
	for _, id := range request.ids {
		if len(fenced) >= RetirementCompanionLimit || ctx.Err() != nil || s.writeMu.waiting() > 0 {
			break
		}
		if id <= baseViewGeneration || slices.Contains(seen, id) {
			continue
		}
		seen = append(seen, id)
		// One an earlier quantum fenced and had no time for keeps its fence.
		if !s.retirementFenced(id) {
			if err := s.retirePayloadGeneration(ctx, id, request.inUse, payloadSweepBudget{fenceOnly: true}); err != nil {
				continue
			}
		}
		seal := s.payloadSealIfPresent(id)
		if seal == nil || !seal.sweep.retirementGate.TryLock() {
			continue
		}
		row, isFenced := seal.sweep.fencedRow()
		if !isFenced || s.payloadSealIfPresent(id) != seal || seal.state.Load() != payloadSealRetired ||
			s.PayloadBuildFlightActive(id) || s.chainFoldHolds(id) || (request.inUse != nil && request.inUse(id)) {
			seal.sweep.retirementGate.Unlock()
			continue
		}
		fenced = append(fenced, &retirementCompanion{row: row, seal: seal})
	}
	return fenced
}

// retirementFenced reports that this process holds the generation's fence.
func (s *Store) retirementFenced(generationID int64) bool {
	seal := s.payloadSealIfPresent(generationID)
	if seal == nil || seal.state.Load() != payloadSealRetired {
		return false
	}
	_, fenced := seal.sweep.fencedRow()
	return fenced
}

// retireWithCompanions removes the quantum's own swept generation and then as
// many companions as the budget allows, all inside tx.
func (w *payloadQuantumWalk) retireWithCompanions(
	ctx context.Context, tx *sql.Tx, generationID int64, pass *payloadSweepPass, companions retirementCompanions,
) (err error) {
	if pass.retired, err = w.deleteCatalogRow(ctx, tx, generationID); err != nil {
		return err
	}
	for _, companion := range companions {
		if w.spent(ctx) {
			return nil
		}
		id := companion.row.GenerationID
		retiring, err := payloadGenerationRetiringTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if !retiring {
			continue
		}
		companion.hints, companion.walked = companion.seal.sweep.quantumHints(), true
		before := w.removed
		if _, err := w.run(ctx, tx, id, &companion.hints); err != nil {
			return err
		}
		companion.removed = w.removed - before
		if !w.finished(companion.hints) {
			return nil
		}
		if companion.retired, err = w.deleteCatalogRow(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// deleteCatalogRow removes one swept generation's catalog row. A generation
// that gained a reference since its fence keeps its row: nil, not an error.
func (w *payloadQuantumWalk) deleteCatalogRow(ctx context.Context, tx *sql.Tx, generationID int64) (*retiredCatalogRow, error) {
	base, superseded, err := w.store.Catalog().deleteViewGenerationTx(ctx, tx, generationID)
	if errors.Is(err, ErrCatalogGenerationReferenced) || errors.Is(err, ErrCatalogNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &retiredCatalogRow{base: base, baseSuperseded: superseded}, nil
}

// finishRetiredCompanions publishes what the committed transaction did and
// returns the companions it removed.
func (s *Store) finishRetiredCompanions(companions retirementCompanions, progress *PayloadRetirementProgress) (finished retirementCompanions) {
	for _, companion := range companions {
		if !companion.walked {
			continue
		}
		id := companion.row.GenerationID
		companion.seal.sweep.noteQuantumHints(companion.hints)
		companion.seal.sweep.notePass(companion.removed, 0)
		s.constantInputCounter(id).Add(1)
		if companion.retired == nil {
			continue
		}
		recordRefViewSuperseded(companion.retired.baseSuperseded)
		s.finishPayloadRetirement(companion.row, companion.seal, companion.retired.base)
		done := RetiredCompanion{GenerationID: id}
		if companion.retired.baseSuperseded {
			done.ReleasedSupersededBase = companion.retired.base
		}
		progress.Companions = append(progress.Companions, done)
		finished = append(finished, companion)
	}
	return finished
}

// finishPayloadRetirement drops a removed generation's process-local state. The
// caller tells the observer, once it holds no lock.
func (s *Store) finishPayloadRetirement(row ViewGeneration, seal *payloadSeal, base int64) {
	// The removed row's "based" reference on its base went with it.
	noteGenerationReferencesReleased(GenerationReferenceRelease{Removed: row.GenerationID, Released: positiveIDs(base)})
	s.payloadSeals.CompareAndDelete(row.GenerationID, seal)
	// Generation ids are never reused, so a handle still holding the lane
	// keeps a mutex nothing new can join rather than sharing one with a later
	// generation.
	s.resolveLanes.Delete(row.GenerationID)
	viewmetrics.Count(viewmetrics.GenerationRetiredTotal, generationOwner(row.OwnerKind))
}
