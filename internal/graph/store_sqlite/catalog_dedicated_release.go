package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

// A dormant automatic checkout still consumes its family's primary base. A
// selector starts consuming its graph as soon as its row exists, before it has
// an active generation. Both publication and release use this exact predicate.
const dedicatedBaseDemandSQL = `EXISTS (
	SELECT 1 FROM checkouts dep WHERE dep.family_id=d.family_id
	AND dep.checkout_id<>'' AND dep.checkout_id<>d.owner_checkout_id
	AND dep.state NOT IN (?,?)
	AND (dep.effective_mode=? OR dep.desired_mode=? OR dep.state=? OR EXISTS (
		SELECT 1 FROM intent_transitions t WHERE t.checkout_id=dep.checkout_id AND t.requested_mode=?))
) OR EXISTS (SELECT 1 FROM ref_views rv WHERE rv.graph_id=d.graph_id)`

func (c *Catalog) DedicatedBaseConsumers(ctx context.Context, graph DedicatedGraph) (bool, error) {
	var needed bool
	err := c.store.readPool().QueryRowContext(ctx, `SELECT `+dedicatedBaseDemandSQL+`
		FROM dedicated_graphs d WHERE d.graph_id=? AND d.family_id=? AND d.owner_checkout_id=?`,
		CheckoutStateForgetting, CheckoutStatePrimaryClosureRetiring, CheckoutModeAutomatic,
		CheckoutModeAutomatic, CheckoutStateDemoting, CheckoutModeAutomatic,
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
		// The receipt belongs to the last adoption, not to the most recent
		// desire. A failed return may still name its (possibly drained)
		// reservation. It cannot adopt and must not strand the owner.
		if p.ReleaseEpoch <= 0 || p.ReleaseEpoch > p.Desire.Epoch || p.ReleasedHeadTree == "" {
			return false
		}
		switch p.AttemptState {
		case "idle":
			return p.Claim.GenerationID == 0 && p.Claim.AttemptToken == ""
		case "failed":
			return p.Claim.ExpectedActiveGenerationID == 0 && p.Claim.AttemptToken != "" &&
				p.Claim.GenerationID > p.Desire.Authority.GenerationFloor
		default:
			return false
		}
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
		// graphBase reports an unavailable committed tree for a vanished owner.
		return "", 0, nil
	}
	return tree, releaseEpoch, err
}

// DedicatedBaseRelease is an observation, never deletion authority. The graph
// may have reverted to the same physical ID under a different desire or owner.
type DedicatedBaseRelease struct {
	Graph        DedicatedGraph
	PrimaryEpoch int64
	Publication  DedicatedBasePublication
	idleSince    int64
	observedAt   int64
	idleBefore   int64
}

// Start at the publication PK. In particular neither an untracked graph nor a
// legacy pointer without publication authority is a release candidate.
const unusedDedicatedBaseSQL = `SELECT d.graph_id,d.owner_checkout_id,d.repo_prefix,d.family_id,
	d.is_primary_base,COALESCE(d.active_generation_id,0),d.state,f.primary_epoch,COALESCE(i.since,0)
	FROM dedicated_base_publications p
	LEFT JOIN dedicated_base_idle i ON i.graph_id=p.graph_id
	JOIN dedicated_graphs d ON d.graph_id=p.graph_id AND d.owner_checkout_id=p.owner_checkout_id
		AND d.repo_prefix=p.repo_prefix AND d.family_id=p.family_id
	JOIN repository_families f ON f.family_id=d.family_id AND f.state='family_ready'
	JOIN checkouts o ON o.checkout_id=d.owner_checkout_id AND o.incarnation=p.owner_incarnation AND o.family_id=d.family_id
	WHERE d.state=? AND o.state=? AND o.desired_mode=? AND o.effective_mode=? AND COALESCE(o.active_intent_transition_id,'')=''
	AND p.desired_epoch>0 AND (i.since IS NULL OR i.since<=? OR i.since>?)
	AND ((d.active_generation_id>p.owner_generation_floor AND p.release_epoch=0)
	     OR (d.active_generation_id IS NULL AND p.attempt_state IN ('building','ready')))
	AND p.attempt_state IN ('adopted','idle','failed','building','ready')
	AND NOT EXISTS (SELECT 1 FROM bare_owner_transitions m WHERE m.graph_id=d.graph_id AND m.phase!='complete')
	AND NOT EXISTS (SELECT 1 FROM intent_transitions WHERE checkout_id=o.checkout_id)
	AND NOT EXISTS (SELECT 1 FROM cleanup_journal WHERE phase!='done' AND cleanup_id IN (
		'forget-checkout:'||o.checkout_id||':'||o.incarnation, 'retire-primary-closure:'||d.graph_id,
		'retire-graph:'||d.graph_id, 'forget-family:'||d.family_id))
	AND NOT (` + dedicatedBaseDemandSQL + `)`

func unusedDedicatedBase(ctx context.Context, q dedicatedBaseQuerier, query, graphID string, observedAt, idleBefore int64) (DedicatedBaseRelease, bool, error) {
	r := DedicatedBaseRelease{observedAt: observedAt, idleBefore: idleBefore}
	g := &r.Graph
	err := q.QueryRowContext(ctx, query, DedicatedGraphReady, CheckoutStateReady, CheckoutModeDedicated, CheckoutModeDedicated,
		idleBefore, observedAt, CheckoutStateForgetting, CheckoutStatePrimaryClosureRetiring, CheckoutModeAutomatic,
		CheckoutModeAutomatic, CheckoutStateDemoting, CheckoutModeAutomatic, graphID).Scan(
		&g.GraphID, &g.OwnerCheckoutID, &g.RepoPrefix, &g.FamilyID, &g.IsPrimaryBase, &g.ActiveGenerationID, &g.State, &r.PrimaryEpoch, &r.idleSince)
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

// NextUnusedDedicatedBase returns a first idle observation or one due for
// release. Rows waiting out their grace period never take a writer turn.
func (c *Catalog) NextUnusedDedicatedBase(ctx context.Context, after string, now time.Time, grace time.Duration) (DedicatedBaseRelease, bool, error) {
	if grace <= 0 || now.Unix() <= 0 {
		return DedicatedBaseRelease{}, false, ErrCatalogInvalidValue
	}
	return unusedDedicatedBase(ctx, c.store.readPool(), unusedDedicatedBaseSQL+` AND p.graph_id>? ORDER BY p.graph_id LIMIT 1`,
		after, now.Unix(), now.Add(-grace).Unix())
}

// DedicatedBaseReleaseOutcome distinguishes progress through the idle census
// from physical retirement. A stale snapshot neither starts a timer nor releases.
type DedicatedBaseReleaseOutcome uint8

const (
	DedicatedBaseUnchanged DedicatedBaseReleaseOutcome = iota
	DedicatedBaseIdleStarted
	DedicatedBaseReleased
)

// ReleaseUnusedDedicatedBase records the first idle observation. Only a later
// observation of the same uninterrupted interval can detach a head or unbind
// an interrupted attempt. The caller must own exclusive publisher admission;
// the catalog rechecks durable demand, not process-local flights or actors.
func (c *Catalog) ReleaseUnusedDedicatedBase(ctx context.Context, expected DedicatedBaseRelease) (DedicatedBaseReleaseOutcome, error) {
	g := expected.Graph
	var outcome DedicatedBaseReleaseOutcome
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		current, found, err := unusedDedicatedBase(ctx, tx, unusedDedicatedBaseSQL+` AND p.graph_id=?`, g.GraphID, expected.observedAt, expected.idleBefore)
		if err != nil || !found || current != expected {
			return err
		}
		if current.idleSince == 0 || current.idleSince > current.observedAt {
			// A clock correction invalidates the old start, not the grace
			// period. The snapshot check above also fences a concurrent reset.
			_, err := tx.ExecContext(ctx, `INSERT INTO dedicated_base_idle(graph_id,family_id,since) VALUES (?,?,?)
				ON CONFLICT(graph_id) DO UPDATE SET since=excluded.since`,
				g.GraphID, g.FamilyID, current.observedAt)
			outcome = DedicatedBaseIdleStarted
			return err
		}
		p := current.Publication
		a := p.Desire.Authority
		if a.Token == "" || a.Epoch <= 0 || p.Desire.Epoch == math.MaxInt64 {
			return dedicatedBaseStale("invalid or exhausted release authority")
		}
		if p.AttemptState == "building" || p.AttemptState == "ready" {
			if err := abandonUnusedDedicatedClaimTx(ctx, tx, p.Claim, g.ActiveGenerationID); err != nil {
				return err
			}
		}
		if g.ActiveGenerationID > 0 {
			head, err := detachDedicatedHeadTx(ctx, tx, p, g.ActiveGenerationID)
			if err != nil {
				return err
			}
			p.ReleasedHeadTree, p.ReleasedHeadEpoch = head.TreeOID, head.CreatedAt
			p.ReleaseEpoch = p.Desire.Epoch + 1
		}
		// Invalidate stale observations as well as attempts. Recording the
		// same tree again would otherwise reuse the old desired epoch.
		if err := execGuardedTx(ctx, tx, "dedicated publication release", `UPDATE dedicated_base_publications SET
			desired_epoch=desired_epoch+1,release_epoch=?,released_head_tree=?,released_head_epoch=?,
			attempt_token='',attempt_state='idle',generation_id=0,base_generation_id=0,layer_id='',
			lower_view_fingerprint='',expected_active_generation_id=0,error='' WHERE graph_id=? AND desired_epoch=?`,
			p.ReleaseEpoch, p.ReleasedHeadTree, p.ReleasedHeadEpoch, g.GraphID, p.Desire.Epoch); err != nil {
			return err
		}
		outcome = DedicatedBaseReleased
		return nil
	})
	if err != nil {
		return DedicatedBaseUnchanged, err
	}
	if outcome == DedicatedBaseReleased {
		noteGenerationReferenceReleased(g.ActiveGenerationID)
		if id := expected.Publication.Claim.GenerationID; id != g.ActiveGenerationID {
			noteGenerationReferenceReleased(id)
		}
	}
	return outcome, nil
}

func detachDedicatedHeadTx(ctx context.Context, tx *sql.Tx, p DedicatedBasePublication, active int64) (ViewGeneration, error) {
	a := p.Desire.Authority
	head, err := dedicatedBaseGenerationTx(ctx, tx, active)
	if err != nil {
		return head, err
	}
	if head.State != ViewGenerationReady {
		return head, dedicatedBaseStale("active generation not ready")
	}
	if p.AttemptState == "adopted" {
		if !p.StableHead(active) {
			return head, dedicatedBaseStale("adopted head changed")
		}
		if err := validateDedicatedBaseClaimTx(ctx, tx, p.Claim); err != nil {
			return head, err
		}
	} else {
		// An unsuccessful advance can leave the last good head serving
		// under a different policy from the current desire.
		desire := DedicatedBaseDesire{Authority: a, Identity: DedicatedBaseIdentity{
			TreeOID: head.TreeOID, ConfigHash: head.ConfigHash, ExtractorVersions: head.ExtractorVersions,
			ResolverVersion: head.ResolverVersion, DependencyRevision: head.DependencyRevision,
		}}
		if _, err := validateDedicatedBaseAncestryTx(ctx, tx, desire, active, true); err != nil {
			return head, err
		}
	}
	changed, err := supersedeReplacedDedicatedHeadTx(ctx, tx, a, 0, active, 0)
	if err != nil {
		return head, err
	}
	if !changed {
		return head, dedicatedBaseStale("head not owned by release authority")
	}
	return head, execGuardedTx(ctx, tx, "dedicated base release", `UPDATE dedicated_graphs SET active_generation_id=NULL
		WHERE graph_id=? AND active_generation_id=?`, a.GraphID, active)
}

// An interrupted first build has no active head. The publication itself is
// the last durable reference. Do not steal a live flight or retire its parent.
func abandonUnusedDedicatedClaimTx(ctx context.Context, tx *sql.Tx, claim DedicatedBaseBuildClaim, active int64) error {
	if claim.AttemptToken == "" || claim.ExpectedActiveGenerationID != active {
		return dedicatedBaseStale("interrupted claim changed")
	}
	g, failed, err := failedDedicatedBaseClaimTx(ctx, tx, claim)
	if err != nil || failed {
		return err
	}
	if err := validateDedicatedBaseClaimTx(ctx, tx, claim, g.State == ViewGenerationBuilding); err != nil {
		return err
	}
	if g.State == ViewGenerationBuilding {
		return execGuardedTx(ctx, tx, "abandoned dedicated reservation", `UPDATE view_generations SET state='failed'
			WHERE generation_id=? AND state='building'`, g.GenerationID)
	}
	return nil
}
