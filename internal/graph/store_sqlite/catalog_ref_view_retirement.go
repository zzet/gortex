package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/viewmetrics"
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

func refViewGenerationParams(ids []int64, tail ...any) (string, []any, error) {
	if len(ids) > maxViewGenerationListing {
		return "", nil, fmt.Errorf("%w: generation_ids count %d exceeds %d",
			ErrCatalogInvalidValue, len(ids), maxViewGenerationListing)
	}
	args := make([]any, len(ids), len(ids)+len(tail))
	for i, id := range ids {
		if id <= 0 {
			return "", nil, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, id)
		}
		args[i] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), append(args, tail...), nil
}

// ListRefViewPointersByGenerations returns every active selector on a page of
// at most maxViewGenerationListing generation IDs. The active-generation index
// supplies the same descending order as ListRefViewRetentionPage, so callers
// can group selectors without a map or an allocation per generation.
func (c *Catalog) ListRefViewPointersByGenerations(
	ctx context.Context,
	generationIDs []int64,
) ([]RefViewPointer, error) {
	if len(generationIDs) == 0 {
		return nil, nil
	}
	placeholders, args, err := refViewGenerationParams(generationIDs)
	if err != nil {
		return nil, err
	}
	rows, err := c.store.readPool().QueryContext(ctx, `
SELECT ref_view_id, active_generation_id, route_epoch, last_selected
  FROM ref_views
 WHERE active_generation_id IN (`+placeholders+`)
 ORDER BY active_generation_id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefViewPointer
	var ptr RefViewPointer
	for rows.Next() {
		if err := rows.Scan(&ptr.RefViewID, &ptr.GenerationID, &ptr.RouteEpoch, &ptr.LastSelected); err != nil {
			return nil, err
		}
		if out == nil {
			out = make([]RefViewPointer, 0, len(generationIDs))
		}
		out = append(out, ptr)
	}
	return out, rows.Err()
}

const noLiveRefViewBuildSQL = `NOT EXISTS (
     SELECT 1 FROM ref_view_builds
      WHERE ref_view_id = ref_views.ref_view_id
        AND state = 'building'
        AND last_progress >= ?
   )`

// UnbuiltRefView is an inactive selector snapshot, not a payload candidate.
type UnbuiltRefView struct {
	RefViewID    string
	routeEpoch   int64
	lastSelected int64
	lastResolved int64
}

// ListInactiveUnbuiltRefViews pages selectors that generation inventory cannot
// see. Failed resolutions refresh last_resolved but not last_selected.
func (c *Catalog) ListInactiveUnbuiltRefViews(
	ctx context.Context, after string, inactiveBefore, activeBuildSince int64, limit int,
) ([]UnbuiltRefView, error) {
	if activeBuildSince <= 0 || limit < 0 {
		return nil, ErrCatalogInvalidValue
	}
	if limit == 0 || limit > maxViewGenerationListing {
		limit = maxViewGenerationListing
	}
	rows, err := c.store.readPool().QueryContext(ctx, `
SELECT ref_view_id, route_epoch, last_selected, last_resolved
  FROM ref_views
 WHERE ref_view_id > ? AND active_generation_id IS NULL
   AND last_selected < ? AND last_resolved < ?
   AND `+noLiveRefViewBuildSQL+`
 ORDER BY ref_view_id LIMIT ?`, after, inactiveBefore, inactiveBefore, activeBuildSince, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnbuiltRefView
	for rows.Next() {
		var view UnbuiltRefView
		if err := rows.Scan(&view.RefViewID, &view.routeEpoch, &view.lastSelected, &view.lastResolved); err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, rows.Err()
}

// ExpireUnbuiltRefView forgets only the observed selector. Legacy pending
// rows have no clock: give them one full window from first observation.
func (c *Catalog) ExpireUnbuiltRefView(ctx context.Context, view UnbuiltRefView, now, activeBuildSince int64) (bool, error) {
	if now <= 0 || activeBuildSince <= 0 {
		return false, ErrCatalogInvalidValue
	}
	const guard = `
 WHERE ref_view_id = ? AND active_generation_id IS NULL
   AND route_epoch = ? AND last_selected = ? AND last_resolved = ?
   AND ` + noLiveRefViewBuildSQL
	if view.lastSelected == 0 && view.lastResolved == 0 {
		_, err := c.exec(ctx, `UPDATE ref_views SET last_selected = ?`+guard,
			now, view.RefViewID, view.routeEpoch, 0, 0, activeBuildSince)
		return false, err
	}
	result, err := c.exec(ctx, `DELETE FROM ref_views`+guard,
		view.RefViewID, view.routeEpoch, view.lastSelected, view.lastResolved, activeBuildSince)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// RenewUnresolvedRefView keeps an unresolved selector registered while a
// retry samples its base and resolves the name. Never rewrite a newer desire.
func (c *Catalog) RenewUnresolvedRefView(ctx context.Context, id string, selected int64) error {
	return c.execGuarded(ctx, "ref view "+id, `
UPDATE ref_views SET last_selected = MAX(last_selected, ?)
 WHERE ref_view_id = ? AND active_generation_id IS NULL AND desired_build_fingerprint = ''`, selected, id)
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

// A live build can still adopt a ready payload or use it as its base. The
// literal state and CROSS JOIN drive the probe from the small partial
// ref_view_builds_single_inflight index before seeking selector rows.
const refViewBuildGuardSQL = `(? = 0 OR NOT EXISTS (
       SELECT 1 FROM ref_view_builds b
       CROSS JOIN ref_views rv ON rv.ref_view_id = b.ref_view_id
        WHERE b.state = 'building' AND b.last_progress >= ?
          AND (b.base_generation_id = %[1]s.generation_id OR
               (rv.graph_id = %[1]s.graph_id AND b.desired_tree = %[1]s.tree_oid
                AND COALESCE(b.base_generation_id, 0) = COALESCE(%[1]s.base_generation_id, 0)))
   ))`

// The last consumer is checked after the selector or child is detached, in
// the same writer transaction. Only recovery passes a nonzero build cutoff.
var supersedeRefViewSQL = `
UPDATE view_generations SET state = ?
 WHERE generation_id = ? AND owner_kind = ? AND state = ?
   AND NOT (` + viewGenerationReferencedSQL + `)
   AND ` + fmt.Sprintf(refViewBuildGuardSQL, "view_generations")

// Qualify the outer row so the child lookup cannot bind to its own ID.
var unheldRefViewGuardSQL = `
   AND candidate.owner_kind = ? AND candidate.state IN (?, ?)
   AND NOT (` + viewGenerationReferencedExceptSQL("candidate.generation_id", "") + `)
   AND (candidate.state = ? OR ` + fmt.Sprintf(refViewBuildGuardSQL, "candidate") + `)`

func unheldRefViewGenerationsQuery(ids []int64, activeBuildSince int64) (string, []any, error) {
	placeholders, args, err := refViewGenerationParams(ids,
		refViewGenerationOwnerKind, string(ViewGenerationReady), string(ViewGenerationSuperseded),
		string(ViewGenerationSuperseded), activeBuildSince, activeBuildSince)
	if err != nil {
		return "", nil, err
	}
	return `SELECT candidate.generation_id FROM view_generations candidate
 WHERE candidate.generation_id IN (` + placeholders + `)` + unheldRefViewGuardSQL, args, nil
}

// UnheldRefViewGenerations filters one page of unpointed candidates to ready
// or superseded ref payloads without durable holders. Ready payloads also
// respect the live-build cutoff (zero disables it). This read is advisory:
// supersession and retirement must still recheck in their writer transactions.
func (c *Catalog) UnheldRefViewGenerations(
	ctx context.Context, ids []int64, activeBuildSince int64,
) (map[int64]bool, error) {
	if activeBuildSince < 0 {
		return nil, fmt.Errorf("%w: build_since %d", ErrCatalogInvalidValue, activeBuildSince)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	query, args, err := unheldRefViewGenerationsQuery(ids, activeBuildSince)
	if err != nil {
		return nil, err
	}
	rows, err := c.store.readPool().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	unheld := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		unheld[id] = true
	}
	return unheld, rows.Err()
}

// Child deletion needs only the transition bit, not the reason a base stayed.
func (c *Catalog) supersedeUnreferencedRefViewGenerationTx(
	ctx context.Context, tx *sql.Tx, generationID, activeBuildSince int64,
) (bool, error) {
	if c.store.refFlights.hold(generationID) {
		return false, nil
	}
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

func recordRefViewSuperseded(transitioned bool) {
	if transitioned {
		viewmetrics.Count(viewmetrics.GenerationSupersededTotal, viewmetrics.OwnerRefView)
	}
}

// Only committed selector changes count. A retention-bound detach is an
// eviction rather than a displacement, but either path can leave a hold.
func recordRefViewDisplacementOutcome(disposition RefViewGenerationDisposition, transitioned, countDisplaced bool) {
	recordRefViewSuperseded(transitioned)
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
		if c.store.refFlights.selecting(req.RefViewID) {
			return nil
		}
		result, err := tx.ExecContext(ctx, `
DELETE FROM ref_views
 WHERE ref_view_id = ?
   AND active_generation_id = ?
   AND route_epoch = ?
   AND last_selected = ?
   AND `+noLiveRefViewBuildSQL,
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
		// Deleting the last child may already have superseded the parent
		// after inventory. Recheck its remaining references in that case.
		disposition, transitioned, err = c.displaceRefViewGenerationTx(ctx, tx, generationID, true, activeBuildSince)
		return err
	})
	if err != nil {
		return RefViewGenerationDispositionNone, err
	}
	recordRefViewSuperseded(transitioned)
	return disposition, nil
}
