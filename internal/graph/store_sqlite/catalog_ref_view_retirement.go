package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// RefViewPointer is the compact active-selector snapshot needed by retention
// discovery and guarded selector release.
type RefViewPointer struct {
	RefViewID    string
	GenerationID int64
	RouteEpoch   int64
	LastSelected int64
}

// ListRefViewPointersByGenerations returns the active ref-view pointer for each
// positive generationID in one bounded readPool() query (at most
// maxViewGenerationListing IDs). If multiple views ever name one generation,
// the most recently selected view (tie-broken by smallest RefViewID) wins.
func (c *Catalog) ListRefViewPointersByGenerations(
	ctx context.Context,
	generationIDs []int64,
) (map[int64]RefViewPointer, error) {
	if len(generationIDs) == 0 {
		return nil, nil
	}
	if len(generationIDs) > maxViewGenerationListing {
		return nil, fmt.Errorf("%w: generation_ids count %d exceeds %d",
			ErrCatalogInvalidValue, len(generationIDs), maxViewGenerationListing)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(generationIDs)), ",")
	args := make([]any, len(generationIDs))
	for i, id := range generationIDs {
		if id <= 0 {
			return nil, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, id)
		}
		args[i] = id
	}
	rows, err := c.store.readPool().QueryContext(ctx, `
SELECT ref_view_id, active_generation_id, route_epoch, last_selected
  FROM ref_views
 WHERE active_generation_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]RefViewPointer, len(generationIDs))
	for rows.Next() {
		var ptr RefViewPointer
		if err := rows.Scan(&ptr.RefViewID, &ptr.GenerationID, &ptr.RouteEpoch, &ptr.LastSelected); err != nil {
			return nil, err
		}
		if prev, ok := out[ptr.GenerationID]; !ok ||
			ptr.LastSelected > prev.LastSelected ||
			(ptr.LastSelected == prev.LastSelected && ptr.RefViewID < prev.RefViewID) {
			out[ptr.GenerationID] = ptr
		}
	}
	return out, rows.Err()
}

// RefViewGenerationDisposition describes the payload independently of whether
// a selector moved or was released. Only Superseded is retirement work.
type RefViewGenerationDisposition string

const (
	RefViewGenerationDispositionNone            RefViewGenerationDisposition = ""
	RefViewGenerationDispositionSuperseded      RefViewGenerationDisposition = "superseded"
	RefViewGenerationDispositionHeldByReference RefViewGenerationDisposition = "held_by_reference"
)

type RefViewAdoptionOutcome struct {
	DisplacedGenerationID int64
	DisplacedDisposition  RefViewGenerationDisposition
}

type ReleaseRefViewGenerationOutcome struct {
	Released    bool
	Disposition RefViewGenerationDisposition
}

// The last consumer is checked after the selector or child is detached, in
// the same writer transaction. Only recovery needs to fence the gap between
// publishing a ready payload and adopting it under a live build claim.
// The literal state and CROSS JOIN drive the probe from the small partial
// ref_view_builds_single_inflight index before seeking selector rows.
const supersedeRefViewSQL = `
UPDATE view_generations SET state = ?
 WHERE generation_id = ? AND owner_kind = ? AND state = ?
   AND NOT (` + viewGenerationReferencedSQL + `)
   AND (? = 0 OR NOT EXISTS (
       SELECT 1 FROM ref_view_builds b
       CROSS JOIN ref_views rv ON rv.ref_view_id = b.ref_view_id
        WHERE b.state = 'building' AND b.last_progress >= ?
          AND (b.base_generation_id = view_generations.generation_id OR
               (rv.graph_id = view_generations.graph_id AND b.desired_tree = view_generations.tree_oid
                AND COALESCE(b.base_generation_id, 0) = COALESCE(view_generations.base_generation_id, 0)))
   ))`

// Child deletion needs only the transition bit, not the reason a base stayed.
func (c *Catalog) supersedeUnreferencedRefViewGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID, activeBuildSince int64,
) (bool, error) {
	result, err := tx.StmtContext(ctx, c.store.stmtSupersedeRefView).ExecContext(ctx,
		string(ViewGenerationSuperseded), generationID, refViewGenerationOwnerKind, string(ViewGenerationReady),
		generationID, generationID, generationID, generationID, generationID, generationID, generationID,
		activeBuildSince, activeBuildSince)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (c *Catalog) displaceRefViewGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID int64, allowAlreadySuperseded bool, activeBuildSince int64,
) (disposition RefViewGenerationDisposition, transitioned bool, err error) {
	transitioned, err = c.supersedeUnreferencedRefViewGenerationTx(ctx, tx, generationID, activeBuildSince)
	if err != nil {
		return RefViewGenerationDispositionNone, false, err
	}
	if transitioned {
		return RefViewGenerationDispositionSuperseded, true, nil
	}

	// Only a miss needs classification. In this transaction a ready ref
	// payload can have missed the update only because a consumer held it.
	var state ViewGenerationState
	err = tx.QueryRowContext(ctx, `SELECT state FROM view_generations WHERE generation_id = ? AND owner_kind = ?`,
		generationID, refViewGenerationOwnerKind).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return RefViewGenerationDispositionNone, false, nil
	}
	if err != nil {
		return RefViewGenerationDispositionNone, false, err
	}
	if state == ViewGenerationReady {
		return RefViewGenerationDispositionHeldByReference, false, nil
	}
	if allowAlreadySuperseded && state == ViewGenerationSuperseded {
		referenced, err := viewGenerationRetirementReferencedTx(ctx, tx, generationID)
		if err != nil {
			return RefViewGenerationDispositionNone, false, err
		}
		if referenced {
			return RefViewGenerationDispositionHeldByReference, false, nil
		}
		return RefViewGenerationDispositionSuperseded, false, nil
	}
	return RefViewGenerationDispositionNone, false, nil
}

// Record only committed outcomes. A retention-bound handoff counts as an
// eviction rather than a displacement, but either path can encounter a hold.
func recordRefViewDisplacementOutcome(disposition RefViewGenerationDisposition, transitioned, countDisplaced bool) {
	if transitioned {
		viewmetrics.Count(viewmetrics.GenerationSupersededTotal, viewmetrics.OwnerRefView)
	}
	switch disposition {
	case RefViewGenerationDispositionSuperseded:
		if countDisplaced {
			viewmetrics.Count(viewmetrics.RefViewDisplacementTotal, viewmetrics.RefViewDisplaced)
		}
	case RefViewGenerationDispositionHeldByReference:
		viewmetrics.Count(viewmetrics.RefViewDisplacementTotal, viewmetrics.RefViewHeldByReference)
	}
}

// ReleaseRefViewGenerationRequest describes the exact selector snapshot a
// janitor observed before attempting to release a ref-view pointer.
type ReleaseRefViewGenerationRequest struct {
	RefViewID               string
	GenerationID            int64
	ExpectedRouteEpoch      int64
	ExpectedLastSelected    int64
	ActiveBuildSince        int64
	ExpectedGenerationState ViewGenerationState
}

// ReleaseRefViewGeneration detaches the observed selector only if it is still
// current and has no live build. Another consumer can keep its payload ready.
func (c *Catalog) ReleaseRefViewGeneration(
	ctx context.Context,
	req ReleaseRefViewGenerationRequest,
) (ReleaseRefViewGenerationOutcome, error) {
	if err := requireCatalogID("ref_view_id", req.RefViewID); err != nil {
		return ReleaseRefViewGenerationOutcome{}, err
	}
	if req.GenerationID <= 0 {
		return ReleaseRefViewGenerationOutcome{}, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, req.GenerationID)
	}
	if req.ExpectedRouteEpoch < 0 || req.ExpectedLastSelected < 0 || req.ActiveBuildSince <= 0 {
		return ReleaseRefViewGenerationOutcome{}, fmt.Errorf("%w: invalid release guard (epoch=%d selected=%d build_since=%d)",
			ErrCatalogInvalidValue, req.ExpectedRouteEpoch, req.ExpectedLastSelected, req.ActiveBuildSince)
	}
	if req.ExpectedGenerationState != ViewGenerationReady && req.ExpectedGenerationState != ViewGenerationSuperseded {
		return ReleaseRefViewGenerationOutcome{}, fmt.Errorf("%w: expected_generation_state %q", ErrCatalogInvalidValue, req.ExpectedGenerationState)
	}
	var outcome ReleaseRefViewGenerationOutcome
	var transitioned bool
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
DELETE FROM ref_views
 WHERE ref_view_id = ?
   AND active_generation_id = ?
   AND route_epoch = ?
   AND last_selected = ?
   AND NOT EXISTS (
     SELECT 1 FROM ref_view_builds
      WHERE ref_view_id = ref_views.ref_view_id
        AND state = 'building'
        AND last_progress >= ?
   )`,
			req.RefViewID, req.GenerationID, req.ExpectedRouteEpoch, req.ExpectedLastSelected,
			req.ActiveBuildSince,
		)
		if err != nil {
			return err
		}
		if deleted, err := result.RowsAffected(); err != nil || deleted == 0 {
			return err
		}
		var current ViewGenerationState
		if err := tx.QueryRowContext(ctx,
			`SELECT state FROM view_generations WHERE generation_id = ?`, req.GenerationID,
		).Scan(&current); err != nil {
			return err
		}
		if current != req.ExpectedGenerationState {
			return fmt.Errorf("ref view %s generation %d is %s, want %s",
				req.RefViewID, req.GenerationID, current, req.ExpectedGenerationState)
		}
		outcome.Disposition, transitioned, err = c.displaceRefViewGenerationTx(
			ctx, tx, req.GenerationID, req.ExpectedGenerationState == ViewGenerationSuperseded, 0)
		if err != nil {
			return err
		}
		outcome.Released = true
		return nil
	})
	if err != nil {
		return ReleaseRefViewGenerationOutcome{}, err
	}
	if outcome.Released {
		noteGenerationReferenceReleased(req.GenerationID)
		recordRefViewDisplacementOutcome(outcome.Disposition, transitioned, false)
	}
	return outcome, nil
}

// MarkUnreferencedRefViewGenerationSuperseded recovers unpointed ready payloads
// after rechecking durable references and live publish-to-adopt claims.
func (c *Catalog) MarkUnreferencedRefViewGenerationSuperseded(
	ctx context.Context, generationID, activeBuildSince int64,
) (RefViewGenerationDisposition, error) {
	if generationID <= 0 || activeBuildSince < 0 {
		return RefViewGenerationDispositionNone, fmt.Errorf("%w: generation_id %d build_since %d",
			ErrCatalogInvalidValue, generationID, activeBuildSince)
	}
	var disposition RefViewGenerationDisposition
	var transitioned bool
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		disposition, transitioned, err = c.displaceRefViewGenerationTx(ctx, tx, generationID, false, activeBuildSince)
		return err
	})
	if err != nil {
		return RefViewGenerationDispositionNone, err
	}
	recordRefViewDisplacementOutcome(disposition, transitioned, true)
	return disposition, nil
}
