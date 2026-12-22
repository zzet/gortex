package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"
)

// A dormant automatic checkout still consumes its family's primary base. A
// selector starts consuming its graph as soon as its row exists, before it has
// an active generation. Both publication and release use this exact predicate.
const dedicatedBaseDemandSQL = `EXISTS (
	SELECT 1 FROM checkouts dep WHERE dep.family_id=d.family_id
	AND dep.checkout_id<>'' AND dep.checkout_id<>d.owner_checkout_id
	AND dep.effective_mode=? AND dep.state NOT IN (?,?)
) OR EXISTS (SELECT 1 FROM ref_views rv WHERE rv.graph_id=d.graph_id)`

func (c *Catalog) DedicatedBaseConsumers(ctx context.Context, graph DedicatedGraph) (bool, error) {
	var needed bool
	err := c.store.readPool().QueryRowContext(ctx, `SELECT `+dedicatedBaseDemandSQL+`
		FROM dedicated_graphs d WHERE d.graph_id=? AND d.family_id=? AND d.owner_checkout_id=?`,
		CheckoutModeAutomatic, CheckoutStateForgetting, CheckoutStatePrimaryClosureRetiring,
		graph.GraphID, graph.FamilyID, graph.OwnerCheckoutID).Scan(&needed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, dedicatedBaseStale("consumer binding changed")
	}
	return needed, err
}

// StableHead distinguishes a deliberately released source from a clobbered
// pointer when a bare repository later transfers to a working checkout.
func (p DedicatedBasePublication) StableHead(active int64) bool {
	if active == 0 {
		return p.ReleaseEpoch > 0 && p.ReleaseEpoch == p.Desire.Epoch && p.ReleasedHeadTree != "" &&
			p.AttemptState == "idle" && p.Claim.GenerationID == 0 && p.Claim.AttemptToken == ""
	}
	return active > p.Desire.Authority.GenerationFloor && p.AttemptState == "adopted" &&
		p.Claim.AttemptToken != "" && p.Claim.GenerationID == active
}

// UnpublishedDedicatedHead reads the owner's mutable fallback and the demand
// throttle epoch together. It replaces the full checkout read on this path.
func (c *Catalog) UnpublishedDedicatedHead(ctx context.Context, graph DedicatedGraph) (tree string, releaseEpoch int64, err error) {
	err = c.store.readPool().QueryRowContext(ctx, `SELECT o.head_tree, COALESCE(p.release_epoch,0)
		FROM dedicated_graphs d JOIN checkouts o ON o.checkout_id=d.owner_checkout_id
		LEFT JOIN dedicated_base_publications p ON p.graph_id=d.graph_id AND p.owner_checkout_id=o.checkout_id
		AND p.owner_incarnation=o.incarnation WHERE d.graph_id=? AND d.owner_checkout_id=?`,
		graph.GraphID, graph.OwnerCheckoutID).Scan(&tree, &releaseEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		err = dedicatedBaseStale("fallback owner changed")
	}
	return tree, releaseEpoch, err
}

// DedicatedBaseRelease is an observation, never deletion authority. The graph
// may have reverted to the same physical ID under a different desire or owner.
type DedicatedBaseRelease struct {
	Graph        DedicatedGraph
	PrimaryEpoch int64
	Publication  DedicatedBasePublication
}

// Start at the publication PK. In particular neither an untracked graph nor a
// legacy pointer without publication authority is a release candidate.
const unusedDedicatedBaseSQL = `SELECT d.graph_id,d.owner_checkout_id,d.repo_prefix,d.family_id,
	d.is_primary_base,d.active_generation_id,d.state,f.primary_epoch
	FROM dedicated_base_publications p
	JOIN dedicated_graphs d ON d.graph_id=p.graph_id AND d.owner_checkout_id=p.owner_checkout_id
		AND d.repo_prefix=p.repo_prefix AND d.family_id=p.family_id
	JOIN repository_families f ON f.family_id=d.family_id AND f.state='family_ready'
	JOIN checkouts o ON o.checkout_id=d.owner_checkout_id AND o.incarnation=p.owner_incarnation AND o.family_id=d.family_id
	WHERE d.state=? AND o.state=? AND o.desired_mode=? AND o.effective_mode=? AND COALESCE(o.active_intent_transition_id,'')=''
	AND d.active_generation_id>p.owner_generation_floor AND p.desired_epoch>0 AND p.release_epoch=0
	AND p.attempt_state IN ('adopted','idle','failed')
	AND NOT EXISTS (SELECT 1 FROM bare_owner_transitions m WHERE m.graph_id=d.graph_id AND m.phase!='complete')
	AND NOT EXISTS (SELECT 1 FROM intent_transitions WHERE checkout_id=o.checkout_id)
	AND NOT EXISTS (SELECT 1 FROM cleanup_journal WHERE phase!='done' AND cleanup_id IN (
		'forget-checkout:'||o.checkout_id||':'||o.incarnation, 'retire-primary-closure:'||d.graph_id,
		'retire-graph:'||d.graph_id, 'forget-family:'||d.family_id))
	AND NOT (` + dedicatedBaseDemandSQL + `)`

func unusedDedicatedBase(ctx context.Context, q dedicatedBaseQuerier, query, graphID string) (DedicatedBaseRelease, bool, error) {
	var r DedicatedBaseRelease
	g := &r.Graph
	err := q.QueryRowContext(ctx, query, DedicatedGraphReady, CheckoutStateReady, CheckoutModeDedicated, CheckoutModeDedicated,
		CheckoutModeAutomatic, CheckoutStateForgetting, CheckoutStatePrimaryClosureRetiring, graphID).Scan(
		&g.GraphID, &g.OwnerCheckoutID, &g.RepoPrefix, &g.FamilyID, &g.IsPrimaryBase, &g.ActiveGenerationID, &g.State, &r.PrimaryEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	var found bool
	r.Publication, found, err = dedicatedBasePublicationRow(ctx, q, g.GraphID)
	return r, found, err
}

// NextUnusedDedicatedBase returns at most one graph per background turn.
func (c *Catalog) NextUnusedDedicatedBase(ctx context.Context, after string) (DedicatedBaseRelease, bool, error) {
	return unusedDedicatedBase(ctx, c.store.readPool(), unusedDedicatedBaseSQL+` AND p.graph_id>? ORDER BY p.graph_id LIMIT 1`, after)
}

// ReleaseUnusedDedicatedBase moves the observed head off the graph and out of
// its publication atomically. A lost race has no effect, including on retries.
// Payload removal remains subject to ordinary route, ancestry and lease checks.
func (c *Catalog) ReleaseUnusedDedicatedBase(ctx context.Context, expected DedicatedBaseRelease) (bool, error) {
	g := expected.Graph
	released := false
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		current, found, err := unusedDedicatedBase(ctx, tx, unusedDedicatedBaseSQL+` AND p.graph_id=?`, g.GraphID)
		if err != nil || !found || current != expected {
			return err
		}
		p := current.Publication
		a := p.Desire.Authority
		if a.Token == "" || a.Epoch <= 0 || p.Desire.Epoch == math.MaxInt64 {
			return dedicatedBaseStale("invalid or exhausted release authority")
		}
		head, err := dedicatedBaseGenerationTx(ctx, tx, g.ActiveGenerationID)
		if err != nil {
			return err
		}
		if head.State != ViewGenerationReady {
			return dedicatedBaseStale("active generation not ready")
		}
		if p.AttemptState == "adopted" {
			if !p.StableHead(head.GenerationID) {
				return dedicatedBaseStale("adopted head changed")
			}
			if err := validateDedicatedBaseClaimTx(ctx, tx, p.Claim); err != nil {
				return err
			}
		} else {
			// A failed advance leaves the last good head serving under the
			// old policy, not necessarily the policy of the failed desire.
			desire := DedicatedBaseDesire{Authority: a, Identity: DedicatedBaseIdentity{
				TreeOID: head.TreeOID, ConfigHash: head.ConfigHash, ExtractorVersions: head.ExtractorVersions,
				ResolverVersion: head.ResolverVersion, DependencyRevision: head.DependencyRevision,
			}}
			if _, err := validateDedicatedBaseAncestryTx(ctx, tx, desire, head.GenerationID, true); err != nil {
				return err
			}
		}
		changed, err := supersedeReplacedDedicatedHeadTx(ctx, tx, a, 0, head.GenerationID, 0)
		if err != nil {
			return err
		}
		if !changed {
			return dedicatedBaseStale("head not owned by release authority")
		}
		if err := execGuardedTx(ctx, tx, "dedicated base release", `UPDATE dedicated_graphs SET active_generation_id=NULL
			WHERE graph_id=? AND active_generation_id=?`, g.GraphID, head.GenerationID); err != nil {
			return err
		}
		// Invalidate stale observations as well as attempts. Recording the
		// same tree again would otherwise reuse the old desired epoch.
		if err := execGuardedTx(ctx, tx, "dedicated publication release", `UPDATE dedicated_base_publications SET
			desired_epoch=desired_epoch+1,release_epoch=desired_epoch+1,released_head_tree=?,released_head_epoch=?,
			attempt_token='',attempt_state='idle',generation_id=0,base_generation_id=0,layer_id='',
			lower_view_fingerprint='',expected_active_generation_id=0,error='' WHERE graph_id=? AND desired_epoch=?`,
			head.TreeOID, head.CreatedAt, g.GraphID, p.Desire.Epoch); err != nil {
			return err
		}
		released = true
		return nil
	})
	if err != nil || !released {
		return false, err
	}
	noteGenerationReferenceReleased(g.ActiveGenerationID)
	return true, nil
}
