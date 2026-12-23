package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
)

const (
	BareOwnerDraining   = "draining"
	BareOwnerRebuilding = "rebuilding"
	BareOwnerComplete   = "complete"
)

// The journal keeps the immutable admission witness separate from mutable recovery progress.
const bareOwnerTransitionsSchemaSQL = `
CREATE TABLE IF NOT EXISTS bare_owner_transitions (
	graph_id TEXT PRIMARY KEY REFERENCES dedicated_graphs(graph_id) ON DELETE CASCADE,
	repo_prefix TEXT NOT NULL UNIQUE,
	source_id TEXT NOT NULL UNIQUE,
	transition_id TEXT NOT NULL DEFAULT (hex(randomblob(16))),
	observation TEXT NOT NULL,
	phase TEXT NOT NULL CHECK(phase IN ('draining','rebuilding','complete')),
	reason TEXT NOT NULL DEFAULT '',
	operator_required INTEGER NOT NULL DEFAULT 0,
	mutable_receipt TEXT NOT NULL DEFAULT '',
	new_generation_id INTEGER NOT NULL DEFAULT 0,
	staged_target_intent TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS prevent_bare_owner_intent BEFORE INSERT ON tracking_intents
WHEN NEW.active AND EXISTS (SELECT 1 FROM bare_owner_transitions WHERE source_id=NEW.checkout_id AND phase!='draining')
BEGIN SELECT RAISE(ABORT, 'historical bare checkout cannot reclaim tracking intent'); END;
CREATE TRIGGER IF NOT EXISTS prevent_bare_owner_reactivation BEFORE UPDATE OF active ON tracking_intents
WHEN NEW.active AND EXISTS (SELECT 1 FROM bare_owner_transitions WHERE source_id=NEW.checkout_id AND phase!='draining')
BEGIN SELECT RAISE(ABORT, 'historical bare checkout cannot reclaim tracking intent'); END;
CREATE TRIGGER IF NOT EXISTS retain_bare_owner_checkout BEFORE DELETE ON checkouts
WHEN EXISTS (SELECT 1 FROM bare_owner_transitions WHERE source_id=OLD.checkout_id AND
 (phase!='complete' OR EXISTS(SELECT 1 FROM view_generations WHERE checkout_id=OLD.checkout_id)))
BEGIN SELECT RAISE(ABORT, 'historical bare checkout still owns retained generations'); END;
CREATE TRIGGER IF NOT EXISTS retain_pending_bare_graph BEFORE DELETE ON dedicated_graphs
WHEN EXISTS (SELECT 1 FROM bare_owner_transitions WHERE graph_id=OLD.graph_id AND phase!='complete')
BEGIN SELECT RAISE(ABORT, 'bare owner transition protects graph'); END;
`

func createBareOwnerTransitions(tx *sql.Tx) error {
	_, err := tx.Exec(bareOwnerTransitionsSchemaSQL)
	return err
}

// A pre-release v45 journal lacked staged intents. Later opens could advance the version without altering the table.
func ensureBareOwnerTargetIntent(db *sql.DB) error {
	columns, err := nonGeneratedColumns(db, "bare_owner_transitions")
	if err != nil {
		return err
	}
	const legacy = "graph_id,repo_prefix,source_id,transition_id,observation,phase,reason,operator_required,mutable_receipt,new_generation_id"
	if strings.Join(columns, ",") != legacy {
		return nil
	}
	_, err = db.Exec(`ALTER TABLE bare_owner_transitions ADD COLUMN staged_target_intent TEXT NOT NULL DEFAULT ''`)
	return err
}

// BareOwnerObservation combines the verified Git/config mapping with the catalog snapshot it authorizes.
type BareOwnerObservation struct {
	Graph                                     DedicatedGraph
	Source, Target                            DedicatedBaseOwner
	BareRoot, CommonDir                       string
	TargetRoot, TargetGitDir, TargetAdminName string
	HeadRef, ConfigRevision                   string
	PrimaryEpoch                              int64
	Publication                               DedicatedBasePublication
}

type BareOwnerTransition struct {
	BareOwnerObservation
	TransitionID     string
	Phase, Reason    string
	OperatorRequired bool
	MutableReceipt   string
	NewGenerationID  int64
	// StagedTargetIntent is the target's configuration intent this record created, revoked if the transfer never commits.
	StagedTargetIntent string
}

const bareOwnerColumns = `observation,transition_id,phase,reason,operator_required,mutable_receipt,new_generation_id,staged_target_intent`

func scanBareOwnerTransition(scan func(...any) error) (BareOwnerTransition, error) {
	var r BareOwnerTransition
	var raw string
	if err := scan(&raw, &r.TransitionID, &r.Phase, &r.Reason, &r.OperatorRequired, &r.MutableReceipt, &r.NewGenerationID, &r.StagedTargetIntent); err != nil {
		return r, err
	}
	err := json.Unmarshal([]byte(raw), &r.BareOwnerObservation)
	return r, err
}

func bareOwnerTransitionRow(ctx context.Context, q dedicatedBaseQuerier, graphID string) (BareOwnerTransition, bool, error) {
	r, err := scanBareOwnerTransition(q.QueryRowContext(ctx, `SELECT `+bareOwnerColumns+` FROM bare_owner_transitions WHERE graph_id=?`, graphID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return BareOwnerTransition{}, false, nil
	}
	return r, err == nil, err
}

func (c *Catalog) BareOwnerTransition(ctx context.Context, graphID string) (BareOwnerTransition, bool, error) {
	return bareOwnerTransitionRow(ctx, c.store.db, graphID)
}

func (c *Catalog) ListPendingBareOwnerTransitions(ctx context.Context) ([]BareOwnerTransition, error) {
	rows, err := c.store.db.QueryContext(ctx, `SELECT `+bareOwnerColumns+` FROM bare_owner_transitions WHERE phase!='complete' ORDER BY graph_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BareOwnerTransition
	for rows.Next() {
		r, err := scanBareOwnerTransition(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AUTOINCREMENT IDs make every row older than the transfer's new full base the former owner's corpus.
func (c *Catalog) PredatesBareOwnerTransfer(ctx context.Context, row ViewGeneration) (bool, error) {
	if row.GraphID == "" || row.GenerationID <= 0 {
		return false, nil
	}
	var stale bool
	err := c.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bare_owner_transitions WHERE graph_id=? AND phase='complete' AND new_generation_id>?)`, row.GraphID, row.GenerationID).Scan(&stale)
	return stale, err
}

func rejectBareOwnerPrefixRemoval(ctx context.Context, q dedicatedBaseQuerier, prefix any) error {
	var protected bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bare_owner_transitions WHERE repo_prefix=? AND phase!='complete')`, prefix).Scan(&protected); err != nil {
		return err
	}
	if protected {
		return bareOwnerStale("cannot remove prefix during owner transfer")
	}
	return nil
}

func bareOwnerStale(reason string) error {
	return fmt.Errorf("%w: bare owner transfer: %s", ErrCatalogStaleGuard, reason)
}

func verifyBareOwnerRecord(ctx context.Context, tx *sql.Tx, expected BareOwnerTransition) error {
	record, ok, err := bareOwnerTransitionRow(ctx, tx, expected.Graph.GraphID)
	if err != nil {
		return err
	}
	if !ok || record != expected {
		return bareOwnerStale("journal changed")
	}
	return nil
}

// The lifecycle revalidates Git and configuration under its registration guard immediately before each transition.
func validateBareOwnerBinding(ctx context.Context, tx *sql.Tx, o BareOwnerObservation, transferred bool) error {
	g := o.Graph
	if g.GraphID == "" || g.FamilyID == "" || g.RepoPrefix == "" || g.State != DedicatedGraphReady || g.OwnerCheckoutID != o.Source.CheckoutID ||
		o.Source.CheckoutID == "" || o.Source.Incarnation == "" || o.Target.CheckoutID == "" || o.Target.Incarnation == "" || o.Source.CheckoutID == o.Target.CheckoutID ||
		(!filepath.IsAbs(o.BareRoot) || (!pathkey.EqualPaths(o.CommonDir, o.BareRoot) && !pathkey.EqualPaths(o.CommonDir, filepath.Join(o.BareRoot, ".git")))) || !filepath.IsAbs(o.TargetRoot) || pathkey.EqualPaths(o.BareRoot, o.TargetRoot) || o.ConfigRevision == "" ||
		!strings.HasPrefix(o.HeadRef, "refs/heads/") || o.HeadRef == "refs/heads/" || o.TargetAdminName == "" || o.TargetAdminName == "@main" ||
		filepath.Base(o.TargetAdminName) != o.TargetAdminName || !pathkey.EqualPaths(o.TargetGitDir, filepath.Join(o.CommonDir, "worktrees", o.TargetAdminName)) {
		return bareOwnerStale("incomplete or conflicting observed mapping")
	}
	owner := o.Source
	if transferred {
		owner = o.Target
	}
	var commonDir string
	err := tx.QueryRowContext(ctx, `SELECT f.common_dir_identity FROM dedicated_graphs g JOIN repository_families f USING(family_id)
	 WHERE g.graph_id=? AND g.owner_checkout_id=? AND g.family_id=? AND g.repo_prefix=? AND g.is_primary_base=? AND g.state=?
	 AND f.state='family_ready' AND f.primary_epoch=?
	 AND NOT EXISTS(SELECT 1 FROM dedicated_graphs WHERE owner_checkout_id=? AND graph_id!=?)`,
		g.GraphID, owner.CheckoutID, g.FamilyID, g.RepoPrefix, g.IsPrimaryBase, DedicatedGraphReady, o.PrimaryEpoch, o.Target.CheckoutID, g.GraphID).Scan(&commonDir)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || !pathkey.EqualPaths(commonDir, o.CommonDir) {
		return bareOwnerStale("dedicated graph or family changed")
	}
	var matches bool
	for _, target := range []bool{false, true} {
		id, root, dir, admin := o.Source, o.BareRoot, o.CommonDir, "@main"
		if target {
			id, root, dir, admin = o.Target, o.TargetRoot, o.TargetGitDir, o.TargetAdminName
		}
		var co Checkout
		err := scanCheckout(tx.QueryRowContext(ctx, `SELECT `+checkoutColumns+` FROM checkouts WHERE checkout_id=?`, id.CheckoutID).Scan, &co)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Reconciliation stores git's spelling of these paths, which differs from the observed one on Windows.
		if co.Incarnation != id.Incarnation || co.FamilyID != g.FamilyID || !pathkey.EqualPaths(co.RootPath, root) || !pathkey.EqualPaths(co.GitDir, dir) || co.AdminName != admin ||
			co.State != CheckoutStateReady || co.DesiredMode != CheckoutModeDedicated || co.EffectiveMode != CheckoutModeDedicated ||
			co.ActiveIntentTransitionID != "" || co.Prunable || co.RemovalDeadline != 0 || co.RemovalDetectedAt != 0 || co.AvailabilityDeadline != 0 ||
			(target && co.HeadRef != o.HeadRef) {
			return bareOwnerStale("checkout unavailable, replaced or changing")
		}
		total, configured, err := activeConfigIntents(ctx, tx, id.CheckoutID, root)
		if err != nil {
			return err
		}
		want := 1
		if transferred && !target {
			want = 0
		}
		if total != want || len(configured) != want {
			return bareOwnerStale("expected configuration intent changed")
		}
	}
	// Match exact saga targets; a sibling retiring its own layers does not own this graph or family.
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cleanup_journal WHERE phase!='done' AND
		CASE WHEN json_valid(opaque_target_ids) THEN
		(json_extract(opaque_target_ids,'$.checkout_id') IN (?,?) OR json_extract(opaque_target_ids,'$.graph_id')=?
		OR (json_extract(opaque_target_ids,'$.kind')='forget_family' AND json_extract(opaque_target_ids,'$.family_id')=?))
		ELSE cleanup_id IN (?,?,?,?,?,?,?) END)
		OR EXISTS(SELECT 1 FROM intent_transitions WHERE checkout_id IN (?,?))`,
		o.Source.CheckoutID, o.Target.CheckoutID, g.GraphID, g.FamilyID,
		"forget-checkout:"+o.Source.CheckoutID+":"+o.Source.Incarnation, "purge-layers:"+o.Source.CheckoutID+":"+o.Source.Incarnation,
		"forget-checkout:"+o.Target.CheckoutID+":"+o.Target.Incarnation, "purge-layers:"+o.Target.CheckoutID+":"+o.Target.Incarnation,
		"retire-primary-closure:"+g.GraphID, "retire-graph:"+g.GraphID, "forget-family:"+g.FamilyID,
		o.Source.CheckoutID, o.Target.CheckoutID).Scan(&matches)
	if err != nil {
		return err
	}
	if matches {
		return bareOwnerStale("cleanup or mode change pending")
	}
	return nil
}

// Intent locators carry whichever spelling their writer had, such as git's forward slashes on Windows.
func activeConfigIntents(ctx context.Context, tx *sql.Tx, checkoutID, root string) (total int, configured []string, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT intent_id,source_kind,source_locator FROM tracking_intents WHERE checkout_id=? AND active=1`, checkoutID)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind, locator string
		if err := rows.Scan(&id, &kind, &locator); err != nil {
			return 0, nil, err
		}
		total++
		if kind == string(IntentSourceManualConfig) && pathkey.EqualPaths(locator, root) {
			configured = append(configured, id)
		}
	}
	return total, configured, rows.Err()
}

func validateBareOwnerSource(ctx context.Context, tx *sql.Tx, o BareOwnerObservation) error {
	if err := validateBareOwnerBinding(ctx, tx, o, false); err != nil {
		return err
	}
	p, ok, err := dedicatedBasePublicationRow(ctx, tx, o.Graph.GraphID)
	if err != nil {
		return err
	}
	a := p.Desire.Authority
	if !ok || p != o.Publication || a.Owner != o.Source || a.RepoPrefix != o.Graph.RepoPrefix || a.FamilyID != o.Graph.FamilyID ||
		a.Token == "" || a.Epoch == math.MaxInt64 || p.Desire.Epoch <= 0 || !p.StableHead(o.Graph.ActiveGenerationID) {
		return bareOwnerStale("adopted publication changed")
	}
	var active int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(active_generation_id,0) FROM dedicated_graphs WHERE graph_id=?`, o.Graph.GraphID).Scan(&active); err != nil {
		return err
	}
	if active != o.Graph.ActiveGenerationID {
		return bareOwnerStale("active generation changed")
	}
	if active == 0 {
		return nil // StableHead verified the release receipt; there is no chain to validate.
	}
	head, err := validateDedicatedBaseAncestryTx(ctx, tx, p.Desire, active, true)
	if err != nil {
		return err
	}
	if head.State != ViewGenerationReady {
		return bareOwnerStale("old active generation is not ready")
	}
	return nil
}

func (c *Catalog) StageBareOwnerTransition(ctx context.Context, o BareOwnerObservation) (BareOwnerTransition, error) {
	out := BareOwnerTransition{BareOwnerObservation: o, Phase: BareOwnerDraining}
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		existing, found, err := bareOwnerTransitionRow(ctx, tx, o.Graph.GraphID)
		if err != nil {
			return err
		}
		if !found {
			if out.StagedTargetIntent, err = stageBareOwnerTargetIntent(ctx, tx, o); err != nil {
				return err
			}
		}
		if err := validateBareOwnerSource(ctx, tx, o); err != nil {
			return err
		}
		if found {
			if existing.BareOwnerObservation != o || existing.Phase != BareOwnerDraining {
				return bareOwnerStale("another transfer already owns this graph")
			}
			out = existing
			return nil
		}
		raw, err := json.Marshal(o)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `INSERT INTO bare_owner_transitions(graph_id,repo_prefix,source_id,observation,phase,staged_target_intent)
		VALUES(?,?,?,?,?,?) RETURNING transition_id`, o.Graph.GraphID, o.Graph.RepoPrefix, o.Source.CheckoutID, string(raw), BareOwnerDraining, out.StagedTargetIntent).Scan(&out.TransitionID)
	})
	return out, err
}

// The target's configuration intent commits with the record, so a refused admission leaves none behind.
// An intent the target already holds is not the record's to revoke.
func stageBareOwnerTargetIntent(ctx context.Context, tx *sql.Tx, o BareOwnerObservation) (string, error) {
	total, _, err := activeConfigIntents(ctx, tx, o.Target.CheckoutID, o.TargetRoot)
	if err != nil || total > 0 {
		return "", err
	}
	var id string
	err = tx.QueryRowContext(ctx, `INSERT INTO tracking_intents(intent_id,checkout_id,source_kind,source_locator,active,created_at,revoked_at,last_error)
		VALUES(lower(hex(randomblob(16))),?,?,?,1,unixepoch(),0,'')
		ON CONFLICT(checkout_id,source_kind,source_locator) DO UPDATE SET active=1,revoked_at=0,last_error=''
		RETURNING intent_id`, o.Target.CheckoutID, string(IntentSourceManualConfig), o.TargetRoot).Scan(&id)
	return id, err
}

func (c *Catalog) CancelBareOwnerDrain(ctx context.Context, expected BareOwnerTransition) error {
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if expected.Phase != BareOwnerDraining {
			return bareOwnerStale("only a draining transfer can be cancelled")
		}
		if err := verifyBareOwnerRecord(ctx, tx, expected); err != nil {
			return err
		}
		if err := validateBareOwnerSource(ctx, tx, expected.BareOwnerObservation); err != nil {
			return err
		}
		if expected.StagedTargetIntent != "" {
			if err := execGuardedTx(ctx, tx, "bare owner target intent", `UPDATE tracking_intents SET active=0,revoked_at=unixepoch() WHERE intent_id=? AND active=1`, expected.StagedTargetIntent); err != nil {
				return err
			}
		}
		return execGuardedTx(ctx, tx, "bare owner drain", `DELETE FROM bare_owner_transitions WHERE graph_id=?`, expected.Graph.GraphID)
	})
}

func (c *Catalog) TransferBareOwner(ctx context.Context, expected BareOwnerTransition, newToken string, now int64) (BareOwnerTransition, error) {
	out := expected
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		a := expected.Publication.Desire.Authority
		if expected.Phase != BareOwnerDraining || expected.OperatorRequired || newToken == "" || newToken == a.Token || now <= 0 {
			return bareOwnerStale("drain or new authority unavailable")
		}
		if err := verifyBareOwnerRecord(ctx, tx, expected); err != nil {
			return err
		}
		if err := validateBareOwnerSource(ctx, tx, expected.BareOwnerObservation); err != nil {
			return err
		}
		if active := expected.Graph.ActiveGenerationID; active > 0 {
			changed, err := supersedeReplacedDedicatedHeadTx(ctx, tx, a, 0, active, 0)
			if err != nil {
				return err
			}
			if !changed {
				return bareOwnerStale("could not supersede the old active generation")
			}
		}
		_, configured, err := activeConfigIntents(ctx, tx, expected.Source.CheckoutID, expected.BareRoot)
		if err != nil {
			return err
		}
		if len(configured) != 1 {
			return bareOwnerStale("expected configuration intent changed")
		}
		if err := execGuardedTx(ctx, tx, "bare owner configuration", `UPDATE tracking_intents SET active=0,revoked_at=? WHERE intent_id=? AND active=1`, now, configured[0]); err != nil {
			return err
		}
		if err := execGuardedTx(ctx, tx, "bare owner binding", `UPDATE dedicated_graphs SET owner_checkout_id=?,active_generation_id=NULL WHERE graph_id=?`, expected.Target.CheckoutID, a.GraphID); err != nil {
			return err
		}
		if err := execGuardedTx(ctx, tx, "bare publication reset", `DELETE FROM dedicated_base_publications WHERE graph_id=?`, a.GraphID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO dedicated_base_publications(graph_id,owner_checkout_id,owner_incarnation,owner_generation_floor,repo_prefix,family_id,authority_epoch,authority_token)
			SELECT ?,?,?,COALESCE(MAX(generation_id),0),?,?,?,? FROM view_generations`, a.GraphID, expected.Target.CheckoutID, expected.Target.Incarnation, a.RepoPrefix, a.FamilyID, a.Epoch+1, newToken)
		if err != nil {
			return err
		}
		out.Phase, out.Reason = BareOwnerRebuilding, ""
		return execGuardedTx(ctx, tx, "bare owner rebuild", `UPDATE bare_owner_transitions SET phase=?,reason='' WHERE graph_id=?`, out.Phase, a.GraphID)
	})
	if err == nil {
		noteGenerationReferenceReleased(expected.Graph.ActiveGenerationID)
	}
	return out, err
}

func (c *Catalog) SetBareOwnerTransitionReason(ctx context.Context, expected BareOwnerTransition, reason string, operatorRequired bool) error {
	if expected.Phase == BareOwnerComplete || operatorRequired && reason == "" {
		return bareOwnerStale("invalid recovery status")
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := verifyBareOwnerRecord(ctx, tx, expected); err != nil {
			return err
		}
		if expected.OperatorRequired && !operatorRequired {
			if expected.Phase == BareOwnerDraining {
				if err := validateBareOwnerSource(ctx, tx, expected.BareOwnerObservation); err != nil {
					return err
				}
			} else if err := validateBareOwnerBinding(ctx, tx, expected.BareOwnerObservation, true); err != nil {
				return err
			}
		}
		return execGuardedTx(ctx, tx, "bare owner status", `UPDATE bare_owner_transitions SET reason=?,operator_required=? WHERE graph_id=?`, reason, operatorRequired, expected.Graph.GraphID)
	})
}

func (c *Catalog) RecordBareOwnerMutableReceipt(ctx context.Context, expected BareOwnerTransition, receipt string) (BareOwnerTransition, error) {
	out := expected
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		if expected.Phase != BareOwnerRebuilding || expected.OperatorRequired || receipt == "" {
			return bareOwnerStale("mutable rebuild receipt unavailable")
		}
		if err := verifyBareOwnerRecord(ctx, tx, expected); err != nil {
			return err
		}
		if err := validateBareOwnerBinding(ctx, tx, expected.BareOwnerObservation, true); err != nil {
			return err
		}
		out.MutableReceipt = receipt
		return execGuardedTx(ctx, tx, "bare owner receipt", `UPDATE bare_owner_transitions SET mutable_receipt=? WHERE graph_id=?`, receipt, expected.Graph.GraphID)
	})
	return out, err
}

func (c *Catalog) CompleteBareOwnerTransition(ctx context.Context, expected BareOwnerTransition, generationID int64, treeOID string) error {
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if expected.Phase != BareOwnerRebuilding || expected.OperatorRequired || expected.MutableReceipt == "" || generationID <= 0 || treeOID == "" {
			return bareOwnerStale("both rebuild receipts required")
		}
		if err := verifyBareOwnerRecord(ctx, tx, expected); err != nil {
			return err
		}
		if err := validateBareOwnerBinding(ctx, tx, expected.BareOwnerObservation, true); err != nil {
			return err
		}
		p, ok, err := dedicatedBasePublicationRow(ctx, tx, expected.Graph.GraphID)
		if err != nil {
			return err
		}
		a := p.Desire.Authority
		if !ok || p.AttemptState != "adopted" || a.Owner != expected.Target || a.Epoch <= expected.Publication.Desire.Authority.Epoch ||
			a.GenerationFloor < expected.Graph.ActiveGenerationID || p.Claim.BaseGenerationID != 0 || p.Claim.GenerationID != generationID ||
			p.Desire.Identity.TreeOID != treeOID {
			return bareOwnerStale("target full publication unavailable")
		}
		active, err := dedicatedBaseOwnerTx(ctx, tx, a.GraphID, a.Owner, a)
		if err != nil {
			return err
		}
		if active != generationID {
			return bareOwnerStale("target active generation changed")
		}
		g, err := validateDedicatedBaseAncestryTx(ctx, tx, p.Desire, active, true)
		if err != nil {
			return err
		}
		if g.State != ViewGenerationReady || g.BaseGenerationID != 0 {
			return bareOwnerStale("target full generation is not ready")
		}
		return execGuardedTx(ctx, tx, "bare owner completion", `UPDATE bare_owner_transitions SET phase=?,new_generation_id=?,reason='' WHERE graph_id=?`, BareOwnerComplete, generationID, a.GraphID)
	})
}
