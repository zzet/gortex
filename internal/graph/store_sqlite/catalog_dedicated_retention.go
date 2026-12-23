package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
)

// DedicatedBaseRetention is the graph and publication evidence needed by a
// retirement pass. A negative floor means there is no verified authority.
// A pending claim and its parent stay protected even when the generation is
// still building and hence absent from the retirement inventory.
type DedicatedBaseRetention struct {
	GraphID, OwnerCheckoutID            string
	ActiveGenerationID, GenerationFloor int64
	ReleaseEpoch                        int64
	PendingGenerationID, PendingBaseID  int64
}

// Read the active pointer and its authority together, never a floor or release
// marker from a former owner. This is a read-side hint, not a deletion guard.
const dedicatedBaseRetentionSQL = `SELECT d.graph_id, COALESCE(d.owner_checkout_id,''),
	COALESCE(d.active_generation_id,0), COALESCE(p.owner_generation_floor,-1), COALESCE(p.release_epoch,0),
	CASE WHEN p.attempt_state IN ('building','ready') THEN p.generation_id ELSE 0 END,
	CASE WHEN p.attempt_state IN ('building','ready') THEN p.base_generation_id ELSE 0 END
	FROM dedicated_graphs d
	LEFT JOIN checkouts o ON o.checkout_id=d.owner_checkout_id AND o.family_id=d.family_id
	LEFT JOIN dedicated_base_publications p ON p.graph_id=d.graph_id AND p.owner_checkout_id=o.checkout_id
		AND p.owner_incarnation=o.incarnation AND p.repo_prefix=d.repo_prefix AND p.family_id=d.family_id
		AND p.authority_epoch>0 AND p.authority_token<>''`

func (r *DedicatedBaseRetention) scan(scan func(...any) error) error {
	return scan(&r.GraphID, &r.OwnerCheckoutID, &r.ActiveGenerationID, &r.GenerationFloor,
		&r.ReleaseEpoch, &r.PendingGenerationID, &r.PendingBaseID)
}

// GetDedicatedBaseRetention reads one graph for a sweep or quiet route check.
func (c *Catalog) GetDedicatedBaseRetention(ctx context.Context, graphID string) (DedicatedBaseRetention, bool, error) {
	var r DedicatedBaseRetention
	err := r.scan(c.store.readPool().QueryRowContext(ctx, dedicatedBaseRetentionSQL+` WHERE d.graph_id=?`, graphID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// ListDedicatedBaseRetentions reads the status census in one query, regardless
// of the number of repositories and their ancestry depths.
func (c *Catalog) ListDedicatedBaseRetentions(ctx context.Context) (map[string]DedicatedBaseRetention, error) {
	rows, err := c.store.readPool().QueryContext(ctx, dedicatedBaseRetentionSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]DedicatedBaseRetention)
	for rows.Next() {
		var r DedicatedBaseRetention
		if err := r.scan(rows.Scan); err != nil {
			return nil, err
		}
		out[r.GraphID] = r
	}
	return out, rows.Err()
}

// DedicatedBaseReuseCandidateLimit is the publisher's per-tree search bound.
const DedicatedBaseReuseCandidateLimit = maxDedicatedBaseReuseCandidates

func (d *DedicatedBaseDesire) matchesBaseLayer(g *ViewGeneration, allowBuilding bool) bool {
	return g.OwnerKind == "dedicated_graph" && g.GenerationKind == "dedicated" &&
		g.GraphID == d.Authority.GraphID && g.CheckoutID == d.Authority.Owner.CheckoutID &&
		(g.State == ViewGenerationReady || g.State == ViewGenerationSuperseded || allowBuilding && g.State == ViewGenerationBuilding) &&
		g.TreeOID != "" && g.BaseGenerationID >= 0 && g.ConfigHash == d.Identity.ConfigHash &&
		g.ExtractorVersions == d.Identity.ExtractorVersions && g.ResolverVersion == d.Identity.ResolverVersion
}

// ReusableBaseLayer checks one layer of a complete output. Only the tip's tree
// identifies the target; the policy, owner and floor apply to every layer.
func (d *DedicatedBaseDesire) ReusableBaseLayer(g *ViewGeneration) bool {
	return g.GenerationID > d.Authority.GenerationFloor && d.matchesBaseLayer(g, false) &&
		g.DependencyRevision == d.Identity.DependencyRevision
}
