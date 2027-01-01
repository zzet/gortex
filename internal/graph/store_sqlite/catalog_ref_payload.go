package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// RefPayloadPrefix distinguishes certified, content-addressed ref layers from
// selector-local fingerprints in an existing catalog. Only the former may be
// claimed or adopted across selectors.
const RefPayloadPrefix = "ref-payload-v1:"

const selectorRefBuildSQL = `
SELECT build_id, ` + refViewBuildColumns + ` FROM ref_view_builds
 WHERE ref_view_id = ? AND desired_tree = ? AND base_generation_id = ?
   AND build_fingerprint = ? AND state = 'building'`

// Search only the partial index of live attempts, not the build history.
const sharedRefBuildSQL = `
SELECT build_id, ` + refViewBuildColumns + ` FROM ref_view_builds b
 WHERE state = 'building' AND desired_tree = ? AND base_generation_id = ? AND build_fingerprint = ?
   AND EXISTS (SELECT 1 FROM ref_views src JOIN ref_views dst ON dst.graph_id = src.graph_id
                WHERE src.ref_view_id = b.ref_view_id AND dst.ref_view_id = ?
                  AND src.enrichment_profile = dst.enrichment_profile)`

// The layer ID covers the complete producer inputs, not the result of the
// pass. Never lend a truncated closure or a withdrawn structural capability.
// Ref-only limitations (e.g. no working-copy typecheck) are not truncation.
const completeRefPayloadSQL = `(
 SELECT count(*) FROM generation_producer_completeness p
  WHERE p.view_gen = v.generation_id AND p.state = 'complete'
    AND p.producer IN ('source.snapshot','source.config','graph.syntax','graph.resolution.local',
                       'graph.incoming_edges','search.symbols','search.content')) = 7`

const servingRefPayloadSQL = `EXISTS (
 SELECT 1 FROM ref_views src WHERE src.active_generation_id = v.generation_id
    AND src.graph_id = v.graph_id AND src.active_tree = v.tree_oid
    AND src.active_build_fingerprint = v.layer_id AND src.exact_view = 1
    AND src.enrichment_profile = dst.enrichment_profile)`

const refPayloadMatchSQL = `
 FROM ref_views dst JOIN dedicated_graphs g ON g.graph_id = dst.graph_id
 JOIN view_generations v ON v.graph_id = g.graph_id AND v.base_generation_id = g.active_generation_id
 WHERE dst.ref_view_id = ? AND v.state = 'ready' AND v.owner_kind = 'ref_view'
   AND v.generation_kind = 'commit' AND v.checkout_id IS NULL
   AND v.tree_oid = ? AND v.layer_id = ? AND v.base_generation_id > 0`

// Only a previously adopted payload is evidence of a successful claim. A
// ready generation alone may belong to a crashed or reclaimed writer.
func reusableRefPayloadTx(ctx context.Context, tx *sql.Tx, build RefViewBuild) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT v.generation_id`+refPayloadMatchSQL+`
   AND v.base_generation_id = ? AND `+servingRefPayloadSQL+` AND `+completeRefPayloadSQL+`
 ORDER BY v.generation_id DESC LIMIT 1`, build.RefViewID, build.DesiredTree, build.BuildFingerprint, build.BaseGenerationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// The first successful selector closes the one live claim. Later participants
// must prove the same token AND the generation that won. The surrounding
// transaction rolls this back if the individual selector's epoch has moved.
func admitRefPayloadTx(ctx context.Context, tx *sql.Tx, req AdoptRefViewGenerationRequest) error {
	if req.ActiveTree != req.ExpectedDesiredTree || req.ActiveBuildFingerprint != req.ExpectedDesiredBuildFingerprint || !req.ExactView {
		return fmt.Errorf("%w: mismatched ref payload", ErrCatalogStaleGuard)
	}
	var eligible bool
	const match = `SELECT EXISTS (SELECT 1` + refPayloadMatchSQL + ` AND v.generation_id = ?`
	const reuse = match + ` AND ` + servingRefPayloadSQL + ` AND ` + completeRefPayloadSQL + `)`
	const claimed = match + ` AND EXISTS (SELECT 1 FROM ref_view_builds b
 JOIN ref_views src ON src.ref_view_id = b.ref_view_id AND src.graph_id = v.graph_id
 WHERE b.build_id = ? AND b.build_token = ? AND b.build_fingerprint = v.layer_id
   AND b.desired_tree = v.tree_oid AND b.base_generation_id = v.base_generation_id
   AND b.enrichment_profile = dst.enrichment_profile
   AND (b.ref_view_id <> dst.ref_view_id OR b.captured_route_epoch = dst.route_epoch)
   AND (b.ref_view_id = dst.ref_view_id AND b.state = 'building' OR ` + completeRefPayloadSQL + `)))`
	var row *sql.Row
	if req.BuildID == "" {
		row = tx.QueryRowContext(ctx, reuse, req.RefViewID, req.ActiveTree, req.ActiveBuildFingerprint, req.GenerationID)
	} else {
		row = tx.QueryRowContext(ctx, claimed, req.RefViewID, req.ActiveTree, req.ActiveBuildFingerprint, req.GenerationID, req.BuildID, req.BuildToken)
	}
	if err := row.Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return fmt.Errorf("%w: ref payload %d is no longer eligible", ErrCatalogStaleGuard, req.GenerationID)
	}
	if req.BuildID == "" {
		return nil
	}
	return execGuardedTx(ctx, tx, "shared ref view build", `
UPDATE ref_view_builds SET state = 'ready', generation_id = ?, last_progress = ?, error = ''
 WHERE build_id = ? AND build_token = ? AND (state = 'building' OR (state = 'ready' AND generation_id = ?))`,
		req.GenerationID, req.LastProgress, req.BuildID, req.BuildToken, req.GenerationID)
}
