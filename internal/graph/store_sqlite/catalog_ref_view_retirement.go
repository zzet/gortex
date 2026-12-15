package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RefViewRetentionRow holds only what the janitor needs from a generation.
// Fetching counters in this read keeps each price paired with its generation.
type RefViewRetentionRow struct {
	GenerationPayloadCost
	GraphID                string
	BaseGenerationID       int64
	CreatedAt, PublishedAt int64
}

// RefViewRetentionPage has an exclusive descending generation cursor. A
// counter read failure invalidates byte decisions but not count or TTL.
type RefViewRetentionPage struct {
	Rows         []RefViewRetentionRow
	PricingError error
}

// ListRefViewRetentionPage omits full generation identities, build metadata
// and shared dedicated bases. Like ListViewGenerations, zero starts at newest.
func (c *Catalog) ListRefViewRetentionPage(ctx context.Context, before int64, limit int) (RefViewRetentionPage, error) {
	var page RefViewRetentionPage
	if before < 0 || limit < 0 {
		return page, ErrCatalogInvalidValue
	}
	if limit == 0 || limit > maxViewGenerationListing {
		limit = maxViewGenerationListing
	}
	const columns = `g.generation_id, g.state, g.graph_id, IFNULL(g.base_generation_id, 0), g.created_at, g.published_at`
	where := ` WHERE g.owner_kind = 'ref_view' AND g.generation_kind <> 'dedicated' AND g.graph_id <> ''`
	args := make([]any, 0, 2)
	if before > 0 {
		where += " AND g.generation_id < ?"
		args = append(args, before)
	}
	where += " ORDER BY g.generation_id DESC LIMIT ?"
	args = append(args, limit)
	pool := c.store.readPool()
	rows, counted, err := c.queryGenerationCosts(ctx, pool, columns, "view_generations g", where, args)
	if err != nil && counted && ctx.Err() == nil {
		page.PricingError = err
		rows, err = pool.QueryContext(ctx, `SELECT `+columns+`, g.storage_bytes FROM view_generations g`+where, args...)
		counted = false
	}
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var r RefViewRetentionRow
	var nodes, edges any
	dest := []any{&r.GenerationID, &r.State, &r.GraphID, &r.BaseGenerationID, &r.CreatedAt, &r.PublishedAt, &r.SourceBytes, &nodes, &edges}
	if !counted {
		dest = dest[:len(dest)-2]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return RefViewRetentionPage{}, err
		}
		var n, e sql.NullInt64
		if counted && page.PricingError == nil {
			// Decode counters separately: malformed counters must not discard
			// the rest of the inventory or erase the previous excess gauge.
			if err := n.Scan(nodes); err != nil {
				page.PricingError = err
			} else if err := e.Scan(edges); err != nil {
				page.PricingError = err
			}
		}
		r.GenerationPayloadCost = generationPayloadCost(r.GenerationID, r.State, r.SourceBytes, counted && page.PricingError == nil, n, e)
		page.Rows = append(page.Rows, r)
	}
	return page, rows.Err()
}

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

// ReleaseRefViewGeneration atomically releases a ref view only while it still
// matches the observed generation, route epoch, and selection timestamp with no
// live ref_view_builds claim, and verifies or transitions the generation state
// to superseded. A stale retention candidate changes nothing.
func (c *Catalog) ReleaseRefViewGeneration(
	ctx context.Context,
	req ReleaseRefViewGenerationRequest,
) (bool, error) {
	if err := requireCatalogID("ref_view_id", req.RefViewID); err != nil {
		return false, err
	}
	if req.GenerationID <= 0 {
		return false, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, req.GenerationID)
	}
	if req.ExpectedRouteEpoch < 0 || req.ExpectedLastSelected < 0 || req.ActiveBuildSince <= 0 {
		return false, fmt.Errorf("%w: invalid release guard (epoch=%d selected=%d build_since=%d)",
			ErrCatalogInvalidValue, req.ExpectedRouteEpoch, req.ExpectedLastSelected, req.ActiveBuildSince)
	}
	if req.ExpectedGenerationState != ViewGenerationReady && req.ExpectedGenerationState != ViewGenerationSuperseded {
		return false, fmt.Errorf("%w: expected_generation_state %q", ErrCatalogInvalidValue, req.ExpectedGenerationState)
	}
	var released bool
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
        AND state = ?
        AND last_progress >= ?
   )`,
			req.RefViewID, req.GenerationID, req.ExpectedRouteEpoch, req.ExpectedLastSelected,
			string(ViewGenerationBuilding), req.ActiveBuildSince,
		)
		if err != nil {
			return err
		}
		if deleted, err := result.RowsAffected(); err != nil || deleted == 0 {
			return err
		}
		if req.ExpectedGenerationState == ViewGenerationReady {
			result, err = tx.ExecContext(ctx,
				`UPDATE view_generations SET state = ? WHERE generation_id = ? AND state = ?`,
				string(ViewGenerationSuperseded), req.GenerationID, string(ViewGenerationReady),
			)
			if err != nil {
				return err
			}
			if marked, err := result.RowsAffected(); err != nil {
				return err
			} else if marked != 1 {
				return fmt.Errorf("ref view %s generation %d is not ready", req.RefViewID, req.GenerationID)
			}
		} else {
			var current string
			if err := tx.QueryRowContext(ctx,
				`SELECT state FROM view_generations WHERE generation_id = ?`, req.GenerationID,
			).Scan(&current); err != nil {
				return err
			}
			if ViewGenerationState(current) != ViewGenerationSuperseded {
				return fmt.Errorf("ref view %s generation %d is %s, want superseded", req.RefViewID, req.GenerationID, current)
			}
		}
		released = true
		return nil
	})
	if released && err == nil {
		noteGenerationReferenceReleased(req.GenerationID)
	}
	return released && err == nil, err
}

// MarkUnreferencedRefViewGenerationSuperseded makes an unpointed ready
// generation durable retirement work. Recheck all durable holders, including
// children outside the ref inventory, in the same transaction as the change.
func (c *Catalog) MarkUnreferencedRefViewGenerationSuperseded(
	ctx context.Context,
	generationID int64,
) (bool, error) {
	if generationID <= 0 {
		return false, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	var marked bool
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		held, err := viewGenerationRetirementReferencedTx(ctx, tx, generationID)
		if err != nil || held {
			return err
		}
		result, err := tx.ExecContext(ctx, `
UPDATE view_generations SET state = ? WHERE generation_id = ? AND state = ?`,
			string(ViewGenerationSuperseded), generationID, string(ViewGenerationReady))
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		marked = changed == 1
		return nil
	})
	return marked && err == nil, err
}
