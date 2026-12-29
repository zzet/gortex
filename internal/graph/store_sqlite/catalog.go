package store_sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
	"weak"

	sqlite "modernc.org/sqlite"

	"github.com/zzet/gortex/internal/viewmetrics"
)

// Catalog is the accessor for the checkout-lifecycle control plane — the
// families, checkouts, tracking intents, dedicated graphs, view generations,
// routes, ref views and cleanup work described by checkoutCatalogSchemaSQL.
//
// It is a separate handle rather than another few dozen methods on Store
// because none of it is graph payload: no call here reads or writes nodes,
// edges, files or their sidecars, and none of it participates in the
// analysis-generation invalidation that every payload mutation must run.
//
// Writes take the store's mutation gate and run on the active writer
// connection, so they serialise with graph writes exactly like every other
// durable write in this package. Reads go to the read pool.
type Catalog struct {
	store *Store
}

// Catalog returns the control-plane accessor for this store. It is pinned to
// the base handle: none of it is payload, so a catalog write must go through
// even when the caller holds a handle on a generation that no longer accepts
// payload writes.
func (s *Store) Catalog() *Catalog {
	store := s.atBase()
	store.backgroundRead = s.backgroundRead
	return &Catalog{store: store}
}

// exec runs one control-plane statement under the mutation gate. The gate is
// taken under the caller's context for the reason withTx gives: a deadline
// that bounds only the statement bounds nothing at all while the queue in
// front of it is a whole build.
func (c *Catalog) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if err := c.store.writeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer c.store.writeMu.Unlock()
	// Autocommit may succeed even if the driver reports late cancellation.
	defer c.store.beginCatalogWrite()()
	return c.store.execActiveWriteLocked(ctx, query, args...)
}

// execGuarded runs one compare-and-set statement and reports a no-op as a
// stale guard. A lone UPDATE is already its own transaction in SQLite, so the
// read of the guard columns and the write cannot be interleaved.
func (c *Catalog) execGuarded(ctx context.Context, subject string, query string, args ...any) error {
	result, err := c.exec(ctx, query, args...)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return fmt.Errorf("%w: %s", ErrCatalogStaleGuard, subject)
	}
	return nil
}

// execGuardedTx is execGuarded inside an open transaction, for a transition
// whose compare-and-set has to stand or fall with the other rows it writes.
func execGuardedTx(ctx context.Context, tx *sql.Tx, subject string, query string, args ...any) error {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return fmt.Errorf("%w: %s", ErrCatalogStaleGuard, subject)
	}
	return nil
}

// deleteOne runs a delete addressed at a single row and reports a no-op as
// ErrCatalogNotFound, so a caller can tell "it was already gone" from "the
// statement failed" without inspecting driver errors.
func (c *Catalog) deleteOne(ctx context.Context, subject string, query string, args ...any) error {
	result, err := c.exec(ctx, query, args...)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return fmt.Errorf("%w: %s", ErrCatalogNotFound, subject)
	}
	return nil
}

// withTx runs a multi-statement guarded transition as one transaction under
// the mutation gate.
//
// The gate is taken under the caller's context rather than unconditionally.
// It is held for as long as the pass in front holds it — a build's
// transactions run for as long as the build does — so a write with a deadline
// has to be able to stop waiting for its turn. Without that, the deadline
// bounded only the transaction and not the queue in front of it, and a caller
// that budgeted two seconds waited out the whole pass.
func (c *Catalog) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if err := c.store.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer c.store.writeMu.Unlock()
	return c.txLocked(ctx, fn)
}

// txLocked is withTx for a caller that already holds the mutation gate.
func (c *Catalog) txLocked(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := c.store.beginWriteContext(ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	defer c.store.beginCatalogWrite()()
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// catalogNullString stores the empty string as NULL, so "unset" and "set to
// empty" cannot be confused by a partial index or a uniqueness rule.
func catalogNullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// catalogNullInt stores 0 as NULL for the generation pointers, whose zero
// value means "no generation".
func catalogNullInt(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}

func catalogBoolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// --- repository families ----------------------------------------------

// UpsertRepositoryFamily writes one family row. It never uses INSERT OR
// REPLACE: REPLACE deletes the existing row first, which would cascade
// through every checkout that references it.
func (c *Catalog) UpsertRepositoryFamily(ctx context.Context, family RepositoryFamily) error {
	if err := family.validate(); err != nil {
		return err
	}
	_, err := c.exec(ctx, `
INSERT INTO repository_families
  (family_id, common_dir_identity, display_remote, state, primary_epoch, created_at, last_seen)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(family_id) DO UPDATE SET
  common_dir_identity = excluded.common_dir_identity,
  display_remote      = excluded.display_remote,
  state               = excluded.state,
  primary_epoch       = excluded.primary_epoch,
  created_at          = excluded.created_at,
  last_seen           = excluded.last_seen`,
		family.FamilyID, family.CommonDirIdentity, family.DisplayRemote, family.State,
		family.PrimaryEpoch, family.CreatedAt, family.LastSeen)
	return err
}

// GetRepositoryFamily returns one family. The bool is false when no row exists.
func (c *Catalog) GetRepositoryFamily(ctx context.Context, familyID string) (RepositoryFamily, bool, error) {
	family := RepositoryFamily{FamilyID: familyID}
	err := c.store.db.QueryRowContext(ctx, `
SELECT common_dir_identity, display_remote, state, primary_epoch, created_at, last_seen
  FROM repository_families WHERE family_id = ?`, familyID).Scan(
		&family.CommonDirIdentity, &family.DisplayRemote, &family.State,
		&family.PrimaryEpoch, &family.CreatedAt, &family.LastSeen)
	if err == sql.ErrNoRows {
		return RepositoryFamily{}, false, nil
	}
	if err != nil {
		return RepositoryFamily{}, false, err
	}
	return family, true, nil
}

// ListRepositoryFamilies returns every family the catalog holds, ordered by
// family id so two passes over an unchanged catalog see the same order.
//
// It is the entry point for a whole-catalog read. Every other listing is keyed
// by a family, a graph or a checkout, so without this the only way to enumerate
// what the daemon knows is to re-derive the families from the tracked corpus —
// which misses exactly the ones whose roots have gone away.
func (c *Catalog) ListRepositoryFamilies(ctx context.Context) ([]RepositoryFamily, error) {
	rows, err := c.store.db.QueryContext(ctx, `
SELECT family_id, common_dir_identity, display_remote, state, primary_epoch, created_at, last_seen
  FROM repository_families ORDER BY family_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepositoryFamily
	for rows.Next() {
		var family RepositoryFamily
		if err := rows.Scan(&family.FamilyID, &family.CommonDirIdentity, &family.DisplayRemote,
			&family.State, &family.PrimaryEpoch, &family.CreatedAt, &family.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, family)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteRepositoryFamily removes a family. Checkouts and dedicated graphs
// reference it with ON DELETE RESTRICT, so SQLite refuses the delete until the
// family is empty — the row is the last thing a family teardown removes.
func (c *Catalog) DeleteRepositoryFamily(ctx context.Context, familyID string) error {
	if err := requireCatalogID("family_id", familyID); err != nil {
		return err
	}
	return c.deleteOne(ctx, fmt.Sprintf("family %s", familyID),
		`DELETE FROM repository_families WHERE family_id = ?`, familyID)
}

// --- checkouts ---------------------------------------------------------

const checkoutColumns = `incarnation, family_id, root_path, git_dir, admin_name, state,
	desired_mode, effective_mode, locked, prunable, head_ref, head_commit, head_tree,
	last_accessible, unavailable_since, availability_deadline, removal_detected_at,
	removal_deadline, removal_evidence, active_intent_transition_id, last_seen, last_error`

// UpsertCheckout writes one checkout row.
func (c *Catalog) UpsertCheckout(ctx context.Context, checkout Checkout) error {
	if err := checkout.validate(); err != nil {
		return err
	}
	_, err := c.exec(ctx, `
INSERT INTO checkouts (checkout_id, `+checkoutColumns+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(checkout_id) DO UPDATE SET
  incarnation                 = excluded.incarnation,
  family_id                   = excluded.family_id,
  root_path                   = excluded.root_path,
  git_dir                     = excluded.git_dir,
  admin_name                  = excluded.admin_name,
  state                       = excluded.state,
  desired_mode                = excluded.desired_mode,
  effective_mode              = excluded.effective_mode,
  locked                      = excluded.locked,
  prunable                    = excluded.prunable,
  head_ref                    = excluded.head_ref,
  head_commit                 = excluded.head_commit,
  head_tree                   = excluded.head_tree,
  last_accessible             = excluded.last_accessible,
  unavailable_since           = excluded.unavailable_since,
  availability_deadline       = excluded.availability_deadline,
  removal_detected_at         = excluded.removal_detected_at,
  removal_deadline            = excluded.removal_deadline,
  removal_evidence            = excluded.removal_evidence,
  active_intent_transition_id = excluded.active_intent_transition_id,
  last_seen                   = excluded.last_seen,
  last_error                  = excluded.last_error`,
		checkout.CheckoutID, checkout.Incarnation, checkout.FamilyID, checkout.RootPath,
		checkout.GitDir, checkout.AdminName, string(checkout.State),
		string(checkout.DesiredMode), string(checkout.EffectiveMode),
		catalogBoolInt(checkout.Locked), catalogBoolInt(checkout.Prunable),
		checkout.HeadRef, checkout.HeadCommit, checkout.HeadTree,
		checkout.LastAccessible, checkout.UnavailableSince, checkout.AvailabilityDeadline,
		checkout.RemovalDetectedAt, checkout.RemovalDeadline, checkout.RemovalEvidence,
		catalogNullString(checkout.ActiveIntentTransitionID),
		checkout.LastSeen, checkout.LastError)
	return err
}

// AllocateCheckout mints the identity for a working copy the catalog has never
// seen. Unlike UpsertCheckout it refuses to add a second live identity for a
// (family_id, admin_name) that already has one: the insert carries its own
// existence test, so two actors racing to allocate the same working copy end
// with one row, and the loser gets ErrCatalogStaleGuard.
//
// The table's UNIQUE key cannot serve as that backstop — it includes the
// incarnation precisely so a removed-and-recreated path can be re-keyed under
// the same name — and the test is written into the statement rather than run
// as a read before it, because a separate read would leave open the very
// window it is meant to close.
func (c *Catalog) AllocateCheckout(ctx context.Context, checkout Checkout) error {
	if err := checkout.validate(); err != nil {
		return err
	}
	// The guard is keyed on the administrative name, so an allocation without
	// one cannot be guarded at all.
	if err := requireCatalogID("admin_name", checkout.AdminName); err != nil {
		return err
	}
	subject := fmt.Sprintf("family %s already holds admin name %s", checkout.FamilyID, checkout.AdminName)
	return c.execGuarded(ctx, subject, `
INSERT INTO checkouts (checkout_id, `+checkoutColumns+`)
SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
 WHERE NOT EXISTS (SELECT 1 FROM checkouts WHERE family_id = ? AND admin_name = ?)`,
		checkout.CheckoutID, checkout.Incarnation, checkout.FamilyID, checkout.RootPath,
		checkout.GitDir, checkout.AdminName, string(checkout.State),
		string(checkout.DesiredMode), string(checkout.EffectiveMode),
		catalogBoolInt(checkout.Locked), catalogBoolInt(checkout.Prunable),
		checkout.HeadRef, checkout.HeadCommit, checkout.HeadTree,
		checkout.LastAccessible, checkout.UnavailableSince, checkout.AvailabilityDeadline,
		checkout.RemovalDetectedAt, checkout.RemovalDeadline, checkout.RemovalEvidence,
		catalogNullString(checkout.ActiveIntentTransitionID),
		checkout.LastSeen, checkout.LastError,
		checkout.FamilyID, checkout.AdminName)
}

// scanCheckout reads the checkoutColumns projection in order.
func scanCheckout(scan func(...any) error, checkout *Checkout) error {
	var (
		state, desiredMode, effectiveMode string
		locked, prunable                  int
		activeTransition                  sql.NullString
	)
	if err := scan(
		&checkout.Incarnation, &checkout.FamilyID, &checkout.RootPath, &checkout.GitDir,
		&checkout.AdminName, &state, &desiredMode, &effectiveMode, &locked, &prunable,
		&checkout.HeadRef, &checkout.HeadCommit, &checkout.HeadTree,
		&checkout.LastAccessible, &checkout.UnavailableSince, &checkout.AvailabilityDeadline,
		&checkout.RemovalDetectedAt, &checkout.RemovalDeadline, &checkout.RemovalEvidence,
		&activeTransition, &checkout.LastSeen, &checkout.LastError); err != nil {
		return err
	}
	checkout.State = CheckoutState(state)
	checkout.DesiredMode = CheckoutMode(desiredMode)
	checkout.EffectiveMode = CheckoutMode(effectiveMode)
	checkout.Locked = locked != 0
	checkout.Prunable = prunable != 0
	checkout.ActiveIntentTransitionID = activeTransition.String
	return nil
}

// GetCheckout returns one checkout. The bool is false when no row exists.
func (c *Catalog) GetCheckout(ctx context.Context, checkoutID string) (Checkout, bool, error) {
	checkout := Checkout{CheckoutID: checkoutID}
	row := c.store.readPool().QueryRowContext(ctx, `SELECT `+checkoutColumns+` FROM checkouts WHERE checkout_id = ?`, checkoutID)
	err := scanCheckout(row.Scan, &checkout)
	if err == sql.ErrNoRows {
		return Checkout{}, false, nil
	}
	if err != nil {
		return Checkout{}, false, err
	}
	return checkout, true, nil
}

// ListCheckouts returns one family's checkouts. The scan rides the
// UNIQUE(family_id, admin_name, incarnation) index, so it is bounded by the
// family rather than by the table.
func (c *Catalog) ListCheckouts(ctx context.Context, familyID string) ([]Checkout, error) {
	rows, err := c.store.db.QueryContext(ctx, `
SELECT checkout_id, `+checkoutColumns+`
  FROM checkouts WHERE family_id = ? ORDER BY admin_name, incarnation`, familyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Checkout
	for rows.Next() {
		var checkout Checkout
		err := scanCheckout(func(dest ...any) error {
			return rows.Scan(append([]any{&checkout.CheckoutID}, dest...)...)
		}, &checkout)
		if err != nil {
			return nil, err
		}
		out = append(out, checkout)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateCheckoutState is the guarded checkout-state transition: it applies
// only when the stored incarnation still matches the caller's expectation, so
// a write aimed at a working copy that has since been removed and recreated
// changes nothing and reports ErrCatalogStaleGuard.
func (c *Catalog) UpdateCheckoutState(ctx context.Context, req UpdateCheckoutStateRequest) error {
	if err := requireCatalogID("checkout_id", req.CheckoutID); err != nil {
		return err
	}
	if err := requireCatalogID("incarnation", req.Incarnation); err != nil {
		return err
	}
	if err := requireCatalogValue("state", req.State, checkoutStates); err != nil {
		return err
	}
	if err := requireCatalogValue("desired_mode", req.DesiredMode, checkoutModes); err != nil {
		return err
	}
	if err := requireCatalogValue("effective_mode", req.EffectiveMode, checkoutModes); err != nil {
		return err
	}
	return c.execGuarded(ctx, fmt.Sprintf("checkout %s incarnation %s", req.CheckoutID, req.Incarnation), `
UPDATE checkouts
   SET state = ?, desired_mode = ?, effective_mode = ?, last_seen = ?, last_error = ?
 WHERE checkout_id = ? AND incarnation = ?`,
		string(req.State), string(req.DesiredMode), string(req.EffectiveMode),
		req.LastSeen, req.LastError, req.CheckoutID, req.Incarnation)
}

// UpdateCheckoutObservation is the guarded write a reconciliation pass makes
// after looking at a checkout: it moves the state axis, both durable clock
// axes and the observed git / filesystem facts in one statement, under the
// same incarnation guard UpdateCheckoutState uses. The statement runs in a
// transaction with the read the fence decides on, so the pair is as atomic
// against a concurrent writer as the lone statement was.
//
// It exists beside UpdateCheckoutState because the two answer different
// questions. UpdateCheckoutState is the mode-transition write and touches only
// what a promotion or demotion changes. This is the observation write, and the
// clocks have to land in the same statement as the state they justify: split
// across two statements, a crash between them leaves a state whose deadline
// says something else. The identity columns (checkout_id, incarnation,
// family_id, admin_name) are deliberately absent — an observation never
// re-keys the row it observed.
//
// The two mode columns are absent for a different reason. An observer reads
// what git and the filesystem say; it has nothing to say about how a checkout
// is served. Writing back the modes it happened to read would let a pass whose
// read predates a promotion revert it, because the incarnation guard does not
// move on a mode transition. The two writers touch disjoint columns instead,
// so neither can lose the other's update.
//
// # Why the write is ordered, and ordered on every axis
//
// The incarnation guard says the row is still the same working copy. It says
// nothing about WHEN the facts being written were sampled, and three writers
// move these columns from separately taken samples: the reconciliation pass
// (internal/reconcile), an explicit track (internal/indexer's
// CheckoutLifecycle.confirmPresent) and the committed-base publisher through
// AdoptDedicatedBaseGeneration. Two of them racing land in either order, and
// an older sample landing last does real damage on every axis it carries:
//
//   - head_ref / head_commit / head_tree — head_tree is what every dependent
//     worktree's layer identity keys on (checkout_coordinator.go's graphBase),
//     so restoring an older one publishes a base the family has moved past.
//   - state, and both grace clocks with the removal evidence — an earlier
//     sample took them while the working copy was still present, so landing it
//     after a newer pass resets the state to ready and zeroes a removal grace
//     that pass had just opened, restarting the grace interval.
//   - last_error — the diagnosis of a working copy as it was two samples ago.
//
// So an observation is either the newest one this row has seen, in which case
// all of it lands, or it is not, in which case none of it does and the row is
// left exactly as it was found. A fence scoped to some axes and not others is
// the worst of both: a row half-way between two samples, describing a working
// copy that never looked like that at any instant.
//
// # What orders them
//
// The ordering token is a monotonic observation position, allocated by the
// process (checkoutObservationLedger) in the order the catalog accepts
// observations. It never decreases, so a host clock that jumps — an NTP
// correction, a VM resume, a restored snapshot — cannot reorder observations
// that have already been accepted, and it cannot be argued with by a stored
// clock nothing will reach again.
//
// The pass clock (LastSeen) is what a caller states, and it decides only
// whether a pass may claim the NEXT position; it never orders two accepted
// observations against each other. A pass at or past the clock the current
// position was accepted at takes the next position and writes. A pass behind
// it is refused and reported.
//
// A refused pass writes nothing at all, so it cannot move any clock backwards.
// Neither can an accepted one: last_seen is written as MAX(stored, observed),
// which is also exactly the invariant advanceDedicatedBaseOwnerHeadTx's
// `last_seen <= ?` guard reads when it makes adoption and observation one
// ordered sequence instead of two racing ones.
//
// # Why a refusal cannot wedge the row
//
// Refusing everything behind the stored clock FOREVER, and refusing it as an
// error, is a wedge — which is what the whole-row fence this replaces did.
// Both production callers read ErrCatalogStaleGuard as "another actor
// owns this row" and return — reconcile's observe turns it into
// ActionGuardLost and skips its own follow-on path-evidence write,
// confirmPresent returns nil — so after a clock step back nothing pulls the
// row forward again: a checkout that cannot leave its removal grace and a
// state axis frozen, silently, for as long as the skew lasts.
//
// The fence separates a stale observer from a stepped-back clock with the only
// evidence that distinguishes them. A stale sample is transient: the observer
// that produced it re-samples on its next pass, and each production observer
// holds at most one sample in flight. A clock that stepped back is persistent:
// every pass after it is behind the floor. So the fence refuses
// observationRegressionQuorum consecutive passes behind the floor and adopts
// the next one as the row's new clock domain — two skipped passes, bounded,
// reported, and never an operator.
//
// # Except the head axis, which is never rebased
//
// The rebase is safe on the state, availability and removal axes: they describe
// the working copy as the observer found it, and adopting a stepped-back clock
// costs at most a grace interval restated from a slightly older sample. It is
// NOT safe on the head axis. head_tree is what every dependent worktree's layer
// identity keys on, and a head an adoption published is the point a whole family
// was built over — the pass that triggers a rebase is, by definition, one the
// row's own clock says was sampled before that publication, so letting it write
// the head would republish a base the family has moved past. That is precisely
// the damage this fence exists to prevent, and it would be invisible: last_seen
// is MAX(stored, observed), so the ordering token would still name the newer
// sample.
//
// So the head has a floor of its own, and the rebase does not touch it. A head
// published by an adoption carries the adoption's sequence — the clock the
// active generation was created at, read back durably by adoptedHeadEpochTx, so
// a restart does not forget it — and a pass may overwrite that head only when
// it is at or past that sequence, or when it states the sequence outright
// (UpdateCheckoutObservationAtHeadEpoch, which is the HEAD-change path's entry
// point). A plain reconciliation sample from behind the publication keeps its
// other axes and is refused on the head alone, which is recorded in the report
// (HeadRefused) and traced durably in last_error under
// CheckoutHeadRefusedMarker. A head no adoption published has no floor and moves
// as it always did.
//
// # The diagnostic
//
// A refusal is reported two ways, because it has two audiences.
//
// To a caller that only takes an error, it is ErrCatalogObservationFenced,
// which wraps ErrCatalogStaleGuard. That is deliberate and it is what both
// production callers already do the right thing with: reconcile's observe
// turns it into ActionGuardLost ("another actor moved this row first; its
// write is the one that counts") and skips the follow-on path-evidence write
// it would otherwise make from the same superseded sample, and confirmPresent
// returns nil and leaves the row to the pass that owns it. Neither records a
// transition that did not happen. What used to make that handling a wedge was
// a fence that never let go; the quorum above is what fixes that, so the
// honest error is safe to return again.
//
// To a caller that wants to tell the two apart — a newer observation holds the
// row, versus the row is no longer keyed the way you read it — the wrapped
// sentinel and CheckoutObservationReport.Verdict both say which, and
// UpdateCheckoutObservationWithReport hands back the report on the refusal
// along with the position and clock that refused it.
//
// An unclocked request (LastSeen == 0) states no position in the sequence and
// is not fenced against one — it is a test or an administrative repair stating
// one column, and fencing it against a stored clock would refuse it for the
// life of the row. Both production observers stamp their pass clock.
//
// An empty head_tree is not refused here, and must not be: the catalog cannot
// tell a pass that could not sample the working copy from one that sampled it
// and found an unborn branch, which is a fact and has to be recorded. That
// distinction lives where the sample is taken — reconcile.headFor's `sampled`
// return — and an unsampled pass writes the stored tree back itself.
func (c *Catalog) UpdateCheckoutObservation(ctx context.Context, req UpdateCheckoutObservationRequest) error {
	_, err := c.UpdateCheckoutObservationWithReport(ctx, req)
	return err
}

// CheckoutObservationVerdict is what an observation write did with the request
// it was given. It is the diagnostic the error cannot carry: a refused
// observation is not a failed write, and an accepted one that had to adopt a
// stepped-back clock is not an ordinary one.
type CheckoutObservationVerdict string

const (
	// CheckoutObservationApplied: this observation was the newest the row had
	// seen, and every column it stated landed.
	CheckoutObservationApplied CheckoutObservationVerdict = "applied"
	// CheckoutObservationFenced: a newer observation holds the row, so nothing
	// was written. The row is intact and the caller's pass is simply not the
	// one that counts.
	CheckoutObservationFenced CheckoutObservationVerdict = "fenced"
	// CheckoutObservationRebased: passes kept arriving behind the row's clock,
	// which is a host clock that moved and not an observer that is late, so the
	// fence adopted the new clock domain rather than refusing forever. The
	// write landed.
	CheckoutObservationRebased CheckoutObservationVerdict = "rebased"
)

// CheckoutObservationReport is the diagnostic half of an observation write: it
// says what the write actually recorded, which the error alone cannot, because
// a refused observation is not a refused row.
type CheckoutObservationReport struct {
	// Verdict says whether the write landed, and why not when it did not.
	Verdict CheckoutObservationVerdict
	// Position is the monotonic observation position the row stands at after
	// the call: this write's, when it landed, and the newer observation's when
	// it was refused. It never moves backwards, not even when the host clock
	// does.
	Position int64
	// FencedBy and FencingObservation name the observation that refused this
	// one — its position and the pass clock it was accepted at. Both are 0
	// when nothing refused anything.
	FencedBy           int64
	FencingObservation int64
	// HeadRef, HeadCommit and HeadTree are the head facts the row holds after
	// the call, whether this request stated them or the fence kept them.
	HeadRef, HeadCommit, HeadTree string
	// HeadRefused says the head axis alone was held back: the rest of the
	// request landed, but the head the row carries was published by an
	// adoption this sample is behind, so the sample's head was not written.
	// The row keeps the published head and the refusal is traced durably in
	// last_error.
	HeadRefused bool
	// HeadEpoch is the clock at which an adoption published the head the row
	// holds, and 0 when no adoption published it — the sequence a sample has
	// to reference before it may move that head.
	HeadEpoch int64
}

// Fenced reports the refusal, which is the one verdict a caller has to branch
// on: its sample was superseded and nothing it stated was written.
func (r CheckoutObservationReport) Fenced() bool {
	return r.Verdict == CheckoutObservationFenced
}

// UpdateCheckoutObservationWithReport is UpdateCheckoutObservation with the
// fence's verdict preserved. See UpdateCheckoutObservation for the contract;
// this is the entry point for a caller that wants to log or count a refused
// observation instead of discarding it.
func (c *Catalog) UpdateCheckoutObservationWithReport(
	ctx context.Context,
	req UpdateCheckoutObservationRequest,
) (CheckoutObservationReport, error) {
	return c.UpdateCheckoutObservationAtHeadEpoch(ctx, req, 0)
}

// UpdateCheckoutObservationAtHeadEpoch is UpdateCheckoutObservationWithReport
// for an observer that can say which published head its sample references.
//
// headEpoch is the adoption sequence — the clock the committed base the sample
// saw was published at. It is the only thing that lets a sample from behind the
// row's observation floor move the head axis: a plain reconciliation pass
// states none (0), so it can never rewrite a head an adoption published, while
// an observer that sampled the working copy AFTER that publication says so and
// is believed. The Git watcher's HEAD-change path is the observer that has this
// to state; everything else goes through UpdateCheckoutObservation and is head-
// fenced against the published head.
//
// Nothing else about the write changes: the state, availability and removal
// axes follow the same fence and the same quorum rebase they always did.
func (c *Catalog) UpdateCheckoutObservationAtHeadEpoch(
	ctx context.Context,
	req UpdateCheckoutObservationRequest,
	headEpoch int64,
) (CheckoutObservationReport, error) {
	if err := req.validate(); err != nil {
		return CheckoutObservationReport{}, err
	}
	subject := fmt.Sprintf("checkout %s incarnation %s", req.CheckoutID, req.Incarnation)
	ledger := c.observationLedger()
	key := checkoutObservationKey{checkoutID: req.CheckoutID, incarnation: req.Incarnation}
	var report CheckoutObservationReport
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		report = CheckoutObservationReport{}
		var (
			storedLastSeen                      int64
			storedRef, storedCommit, storedTree string
		)
		// The read, the fence decision and the write are in one transaction
		// under the mutation gate, so no other writer can interleave between
		// them — the same atomicity the single guarded statement had.
		err := tx.QueryRowContext(ctx, `
SELECT last_seen, head_ref, head_commit, head_tree
  FROM checkouts WHERE checkout_id = ? AND incarnation = ?`,
			req.CheckoutID, req.Incarnation).
			Scan(&storedLastSeen, &storedRef, &storedCommit, &storedTree)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrCatalogStaleGuard, subject)
		}
		if err != nil {
			return err
		}

		verdict, err := ledger.admit(key, checkoutObservationPass{
			storedClock: storedLastSeen,
			passClock:   req.LastSeen,
			// Only a pass that states something different can regress a head,
			// and a pass that restates the head the row already holds is not a
			// head write at all — so it is never traced as a refused one.
			headStated: req.HeadRef != storedRef || req.HeadCommit != storedCommit ||
				req.HeadTree != storedTree,
			headEpoch: headEpoch,
			publishedHead: func() (int64, error) {
				return adoptedHeadEpochTx(ctx, tx, req.CheckoutID, storedTree)
			},
		})
		if err != nil {
			return err
		}
		report = CheckoutObservationReport{
			Verdict:            verdict.verdict,
			Position:           verdict.position,
			FencedBy:           verdict.fencedBy,
			FencingObservation: verdict.fencingObservation,
			HeadRef:            storedRef,
			HeadCommit:         storedCommit,
			HeadTree:           storedTree,
			HeadEpoch:          verdict.headEpoch,
		}
		if report.Fenced() {
			// Every axis is refused together, so the refusal is the absence of
			// a statement rather than a statement of the stored values: the
			// row keeps the newer observation whole, and no clock moves.
			return fmt.Errorf("%w: %s at clock %d, superseded by observation %d at clock %d",
				ErrCatalogObservationFenced, subject, req.LastSeen,
				report.FencedBy, report.FencingObservation)
		}
		lastError := req.LastError
		if verdict.headAdmitted {
			report.HeadRef, report.HeadCommit, report.HeadTree = req.HeadRef, req.HeadCommit, req.HeadTree
		} else {
			// The head axis alone is held: the row keeps the head its adoption
			// published, and the refusal is written where it outlives the
			// process that decided it, because the in-band report is a return
			// value and a regressed head is a durable fact about the row.
			report.HeadRefused = true
			lastError = checkoutHeadRefusalTrace(req.LastError, req.LastSeen, verdict.headEpoch, storedTree)
		}

		result, err := tx.ExecContext(ctx, `
UPDATE checkouts
   SET state = ?,
       root_path = ?, git_dir = ?, locked = ?, prunable = ?,
       head_ref = ?, head_commit = ?, head_tree = ?,
       last_accessible = ?, unavailable_since = ?, availability_deadline = ?,
       removal_detected_at = ?, removal_deadline = ?, removal_evidence = ?,
       last_seen = ?, last_error = ?
 WHERE checkout_id = ? AND incarnation = ?`,
			string(req.State),
			req.RootPath, req.GitDir, catalogBoolInt(req.Locked), catalogBoolInt(req.Prunable),
			report.HeadRef, report.HeadCommit, report.HeadTree,
			req.LastAccessible, req.UnavailableSince, req.AvailabilityDeadline,
			req.RemovalDetectedAt, req.RemovalDeadline, req.RemovalEvidence,
			max(storedLastSeen, req.LastSeen), lastError, req.CheckoutID, req.Incarnation)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return fmt.Errorf("%w: %s", ErrCatalogStaleGuard, subject)
		}
		return nil
	})
	if errors.Is(err, ErrCatalogObservationFenced) {
		// The refusal is a verdict, not a lost row: the report that describes
		// it rides out with the error rather than being thrown away with it.
		return report, err
	}
	if err != nil {
		return CheckoutObservationReport{}, err
	}
	return report, nil
}

// ErrCatalogObservationFenced is the refusal: a newer observation already
// holds the row, so nothing this one stated was written.
//
// It wraps ErrCatalogStaleGuard because that is what the outcome IS for a
// caller that does not distinguish — the write did not apply because the row
// moved on — and because both production observers already handle that error
// correctly for a refusal. A caller that wants the distinction tests this
// sentinel, or reads CheckoutObservationReport.Verdict.
var ErrCatalogObservationFenced = fmt.Errorf("%w: superseded by a newer observation", ErrCatalogStaleGuard)

// CheckoutHeadRefusedMarker prefixes the durable trace a refused head write
// leaves in the checkout's last_error.
//
// A refused head is the one refusal that does not reach the caller as an error
// — the rest of the observation landed — so without a trace it would be
// invisible after the fact: the row would simply carry a head older than the
// sample that was just written, and nothing would say why. An operator, or a
// later diagnostic, greps for this.
const CheckoutHeadRefusedMarker = "head-write-refused"

// checkoutHeadRefusalTrace renders that trace, keeping whatever diagnosis the
// pass itself carried: the refusal is one more fact about the row, not a reason
// to drop the observer's own.
func checkoutHeadRefusalTrace(passError string, passClock, headEpoch int64, keptTree string) string {
	trace := fmt.Sprintf("%s: sample at clock %d kept the head published at clock %d (tree %q)",
		CheckoutHeadRefusedMarker, passClock, headEpoch, keptTree)
	if passError == "" {
		return trace
	}
	return passError + "; " + trace
}

// observationRegressionQuorum is how many consecutive passes behind a row's
// observation floor the fence refuses before it concludes that the host clock
// moved rather than the observers being late.
//
// It is 2 because each production observer holds at most one sample in flight:
// the reconciliation pass and an explicit track can each contribute one write
// sampled before the newest observation, and nothing else writes these columns
// from a sample of its own. A third consecutive pass behind the floor cannot
// be another stale sample from those two, so it is the clock that moved, and
// refusing it further would wedge the row.
const observationRegressionQuorum = 2

// maxCheckoutObservationFences bounds the process-local ledger. The live
// population is one entry per tracked working copy, so the cap is a safety
// valve for a long-lived process that has seen many incarnations, not a
// working limit. Losing an entry costs nothing durable: the next observation
// re-seeds the floor from the row's own last_seen.
const maxCheckoutObservationFences = 4096

// checkoutObservationKey identifies the row an observation position belongs
// to. The incarnation is part of it because a re-keyed row is a different
// working copy, whose observations start their own sequence.
type checkoutObservationKey struct {
	checkoutID  string
	incarnation string
}

// checkoutObservationFence is one row's place in the observation sequence.
type checkoutObservationFence struct {
	// position is the monotonic position of the newest accepted observation.
	position int64
	// floor is the pass clock that position was accepted at. A pass behind it
	// sampled before the observation the row already holds.
	floor int64
	// stored is the row's own last_seen as of the last decision. The durable
	// clock is evidence about the row that this ledger did not produce, so it
	// raises the floor when it MOVES — a mode transition, a base adoption —
	// and not merely when it is higher, which it stays after a rebase has
	// deliberately put the floor below it.
	stored int64
	// behind counts the consecutive passes refused against this floor, and
	// refused is the lowest clock they carried. Both reset on an accepted
	// write. Together they are how a host clock that moved backwards is told
	// apart from an observer that is merely late.
	behind  int
	refused int64
	// headEpoch is the clock an adoption published the head this row carries
	// at, and 0 when no adoption published it. It is a floor of its own,
	// deliberately not rebased with the rest: the quorum exists so a stepped-
	// back clock cannot freeze the state axis, and the price of that is that
	// the pass which triggers the rebase is one the row's own clock says is
	// old. Letting such a pass rewrite an adopted head would publish a base the
	// family has moved past, which is the damage the fence exists to prevent,
	// so the head axis is held until a sample either carries a clock at or past
	// the publication or states the adoption sequence outright.
	//
	// It is seeded durably rather than remembered, so it survives the restart
	// that a process-local memory would not: the head an adoption published is
	// the active generation's tree, which the catalog can read back.
	headEpoch int64
}

// checkoutObservationLedger orders the observation writes of one database.
//
// It is process-local by design rather than by omission. It orders writers
// that are in flight AT THE SAME TIME, and every such writer is inside this
// process — the catalog's mutation gate is what serialises them. Across a
// restart there is nothing left to order: the samples of a dead process are
// gone with it, and a fresh ledger re-seeds each row's floor from the last_seen
// the row itself carries, which is the durable half of the same ordering.
//
// The positions are allocated per ledger, not per row, so they also order the
// rows against each other; nothing depends on that, but it makes a position
// comparable across a diagnostic that names two checkouts.
type checkoutObservationLedger struct {
	mu     sync.Mutex
	next   int64
	fences map[checkoutObservationKey]*checkoutObservationFence
}

// checkoutObservationDecision is what the ledger says about one pass.
type checkoutObservationDecision struct {
	verdict            CheckoutObservationVerdict
	position           int64
	fencedBy           int64
	fencingObservation int64
	// headAdmitted says the head axis may take this pass's values. It is false
	// only for a pass that states a head different from the stored one on a row
	// whose head an adoption published at a clock this pass is behind.
	headAdmitted bool
	// headEpoch is that publication clock, carried out for the report and the
	// durable trace. Zero when no adoption published the stored head.
	headEpoch int64
}

// checkoutObservationPass is one pass presented to the ledger: the two clocks
// that order it, what it says about the head axis, and how to find out what
// published the head it would overwrite.
type checkoutObservationPass struct {
	// storedClock is the row's own last_seen, read in the same transaction.
	storedClock int64
	// passClock is the clock the caller stamped on its sample.
	passClock int64
	// headStated is true when the request's head facts differ from the ones the
	// row holds. A pass that restates the stored head writes no head at all, so
	// it is never held back and never traced.
	headStated bool
	// headEpoch is the adoption sequence the caller states its sample
	// references. Zero — every caller but the HEAD-change path — states none.
	headEpoch int64
	// publishedHead reports the clock an adoption published the head the
	// row currently holds at, or 0 when no adoption published it. It is a
	// durable read and is called at most once per row per process: when the
	// ledger first sees the row, and again when a writer with no position of
	// its own has moved the row's clock (which is what an adoption is).
	publishedHead func() (int64, error)
}

// admitsHead reports whether this pass may move the head axis.
//
// An unclocked pass is outside the sequence entirely — it states no position
// and is not fenced against one — and keeps that carve-out here for the same
// reason it has it above: it is an administrative repair stating one column,
// and fencing it against a clock it never claimed would refuse it for the life
// of the row. Both production observers stamp their pass clock.
func (f *checkoutObservationFence) admitsHead(pass checkoutObservationPass) bool {
	switch {
	case !pass.headStated:
		return true
	case f.headEpoch == 0:
		return true
	case pass.headEpoch >= f.headEpoch:
		return true
	case pass.passClock == 0:
		return true
	default:
		return pass.passClock >= f.headEpoch
	}
}

// admit places one pass in the row's observation sequence.
//
// storedClock is the row's own last_seen, read in the same transaction: it is
// the durable floor, and it is what re-seeds a ledger that has never seen this
// row (a fresh process) or that has been moved by a writer with no sample of
// its own (a mode transition, a base adoption).
//
// The decision is taken inside the caller's transaction, which is what makes
// it atomic with the write: the mutation gate is held from the read that feeds
// this call to the commit that follows it, so no two observations can be
// admitted against the same floor. A transaction that then fails leaves the
// floor raised for a write that did not land, which costs at most the passes
// behind it — they are refused, then the quorum adopts them — and never a
// wedge.
//
// pass.publishedHead reads the caller's transaction, and so runs under this
// ledger's mutex. That is not a lock inversion and not contention: the mutation
// gate already serialises every writer over one database before it reaches
// here, and the probe is taken at most twice per row per process — once when
// the ledger first sees the row, once more if a writer with no position of its
// own moves the row's clock. A fence whose head floor is derived from the
// database cannot be re-derived outside the transaction it has to be consistent
// with.
func (l *checkoutObservationLedger) admit(
	key checkoutObservationKey, pass checkoutObservationPass,
) (checkoutObservationDecision, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fences == nil {
		l.fences = make(map[checkoutObservationKey]*checkoutObservationFence)
	}
	fence, known := l.fences[key]
	if !known {
		// A row this process has never observed takes its own durable clock as
		// the floor: the ordering a previous process left behind. The head it
		// carries is read back the same way, from the publication that put it
		// there — a fresh ledger that forgot the adoption would otherwise let
		// the very next stale pass regress it.
		epoch, err := pass.publishedHead()
		if err != nil {
			return checkoutObservationDecision{}, err
		}
		fence = &checkoutObservationFence{
			position: l.allocate(), floor: pass.storedClock, stored: pass.storedClock,
			headEpoch: epoch,
		}
		l.remember(key, fence)
	} else if pass.storedClock > fence.stored {
		// Somebody with no position of its own pushed the row's clock past the
		// last observation. It is evidence about the row, so it becomes the
		// floor, and the refusals standing against the old one no longer mean
		// anything. An adoption is exactly such a writer, and it may have
		// republished the head in the same transaction, so the head's own floor
		// is re-read here rather than inferred from the clock.
		epoch, err := pass.publishedHead()
		if err != nil {
			return checkoutObservationDecision{}, err
		}
		fence.floor, fence.behind, fence.refused = pass.storedClock, 0, 0
		fence.headEpoch = max(fence.headEpoch, epoch)
	}
	fence.stored = pass.storedClock
	// The head axis is decided against its own floor, before the clock axes
	// below can rebase theirs: an adopted head is never moved by a pass the
	// row's clock says is older than the publication.
	admitted := fence.admitsHead(pass)
	decision := func(verdict CheckoutObservationVerdict) (checkoutObservationDecision, error) {
		if admitted && pass.headStated {
			// The head the row will carry is this pass's, so the floor becomes
			// this pass's: whatever sequence it stated, and none when it stated
			// none. The adopted head it replaced is gone, and a floor that
			// outlived it would defend a tree the row no longer holds — the
			// axis would freeze instead of being ordered. An adoption that
			// republishes re-seeds the floor through the stored clock above.
			fence.headEpoch = pass.headEpoch
		}
		return checkoutObservationDecision{
			verdict: verdict, position: fence.position,
			headAdmitted: admitted, headEpoch: fence.headEpoch,
		}, nil
	}
	switch {
	case pass.passClock == 0:
		// An unclocked writer states no position and is not fenced against
		// one. It still takes a position: it is an observation of the row, and
		// the next fenced comparison should name it.
		fence.position = l.allocate()
		return decision(CheckoutObservationApplied)
	case pass.passClock >= fence.floor:
		fence.floor, fence.behind, fence.refused = pass.passClock, 0, 0
		fence.position = l.allocate()
		return decision(CheckoutObservationApplied)
	case fence.behind >= observationRegressionQuorum && pass.passClock >= fence.refused:
		// The passes kept coming from behind and this one is not falling
		// further back: the clock domain moved, so the row moves with it
		// rather than refusing until an operator notices. The head axis does
		// not move with it — admitsHead has already refused a stated head
		// against the publication this pass is behind.
		fence.floor, fence.behind, fence.refused = pass.passClock, 0, 0
		fence.position = l.allocate()
		return decision(CheckoutObservationRebased)
	default:
		fence.behind++
		if fence.refused == 0 || pass.passClock < fence.refused {
			fence.refused = pass.passClock
		}
		return checkoutObservationDecision{
			verdict:            CheckoutObservationFenced,
			position:           fence.position,
			fencedBy:           fence.position,
			fencingObservation: fence.floor,
			headEpoch:          fence.headEpoch,
		}, nil
	}
}

// allocate hands out the next observation position. Callers hold l.mu.
func (l *checkoutObservationLedger) allocate() int64 {
	l.next++
	return l.next
}

// remember files a row's fence and keeps the ledger bounded, dropping the
// entries nothing has observed for the longest. Callers hold l.mu.
func (l *checkoutObservationLedger) remember(key checkoutObservationKey, fence *checkoutObservationFence) {
	l.fences[key] = fence
	if len(l.fences) <= maxCheckoutObservationFences {
		return
	}
	cut := l.next - maxCheckoutObservationFences/2
	for stale, entry := range l.fences {
		if entry.position < cut {
			delete(l.fences, stale)
		}
	}
}

// checkoutObservationLedgers holds one ledger per open database, keyed by the
// identity of its core.
//
// It hangs off the core rather than living in it because it is not part of the
// store's state: nothing reads it back, it is never persisted, and a handle
// that never observes a checkout never allocates one. The key is weak and the
// entry is dropped when the core it belongs to is collected, so a process that
// opens many databases — a test binary, most of all — does not accumulate
// ledgers for stores that are gone.
var checkoutObservationLedgers sync.Map // weak.Pointer[storeCore] -> *checkoutObservationLedger

// observationLedger returns the observation ledger every handle over this
// database shares.
func (c *Catalog) observationLedger() *checkoutObservationLedger {
	core := c.store.storeCore
	if core == nil {
		// A handle with nothing behind it cannot write anyway; the write below
		// fails on its own terms rather than on a nil map here.
		return &checkoutObservationLedger{}
	}
	key := weak.Make(core)
	if existing, ok := checkoutObservationLedgers.Load(key); ok {
		return existing.(*checkoutObservationLedger)
	}
	fresh := &checkoutObservationLedger{
		fences: make(map[checkoutObservationKey]*checkoutObservationFence),
	}
	if existing, loaded := checkoutObservationLedgers.LoadOrStore(key, fresh); loaded {
		return existing.(*checkoutObservationLedger)
	}
	runtime.AddCleanup(core, func(collected weak.Pointer[storeCore]) {
		checkoutObservationLedgers.Delete(collected)
	}, key)
	return fresh
}

// DeleteCheckout removes a checkout. Its tracking intents, in-flight intent
// transition and path evidence go with it through ON DELETE CASCADE; a route
// does not cascade, so a routed checkout must be un-routed first and SQLite
// refuses the delete until then.
func (c *Catalog) DeleteCheckout(ctx context.Context, checkoutID string) error {
	if err := requireCatalogID("checkout_id", checkoutID); err != nil {
		return err
	}
	return c.deleteOne(ctx, fmt.Sprintf("checkout %s", checkoutID),
		`DELETE FROM checkouts WHERE checkout_id = ?`, checkoutID)
}

// --- tracking intents --------------------------------------------------

// UpsertTrackingIntent writes one tracking intent. A repeated request from the
// same source for the same checkout updates the existing row rather than
// adding a duplicate.
func (c *Catalog) UpsertTrackingIntent(ctx context.Context, intent TrackingIntent) error {
	if err := intent.validate(); err != nil {
		return err
	}
	_, err := c.exec(ctx, `
INSERT INTO tracking_intents
  (intent_id, checkout_id, source_kind, source_locator, active, created_at, revoked_at, last_error)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(checkout_id, source_kind, source_locator) DO UPDATE SET
  active     = excluded.active,
  revoked_at = excluded.revoked_at,
  last_error = excluded.last_error`,
		intent.IntentID, intent.CheckoutID, string(intent.SourceKind), intent.SourceLocator,
		catalogBoolInt(intent.Active), intent.CreatedAt, intent.RevokedAt, intent.LastError)
	return err
}

// ListTrackingIntents returns one checkout's intents, riding the
// UNIQUE(checkout_id, source_kind, source_locator) index.
func (c *Catalog) ListTrackingIntents(ctx context.Context, checkoutID string) ([]TrackingIntent, error) {
	rows, err := c.store.db.QueryContext(ctx, `
SELECT intent_id, source_kind, source_locator, active, created_at, revoked_at, last_error
  FROM tracking_intents WHERE checkout_id = ? ORDER BY source_kind, source_locator`, checkoutID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrackingIntent
	for rows.Next() {
		intent := TrackingIntent{CheckoutID: checkoutID}
		var (
			sourceKind string
			active     int
		)
		if err := rows.Scan(&intent.IntentID, &sourceKind, &intent.SourceLocator, &active,
			&intent.CreatedAt, &intent.RevokedAt, &intent.LastError); err != nil {
			return nil, err
		}
		intent.SourceKind = IntentSourceKind(sourceKind)
		intent.Active = active != 0
		out = append(out, intent)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// RevokeTrackingIntents atomically withdraws every active intent when, and
// only when, all of them belong to one of the caller-approved source kinds.
// The preflight read and the update share the catalog write transaction, so a
// cancellation or a non-revocable source cannot leave a partially revoked
// checkout.
func (c *Catalog) RevokeTrackingIntents(
	ctx context.Context,
	checkoutID string,
	revokedAt int64,
	revocableKinds []IntentSourceKind,
) (revoked, blocked []TrackingIntent, err error) {
	if checkoutID == "" {
		return nil, nil, fmt.Errorf("%w: checkout_id is required", ErrCatalogInvalidValue)
	}
	allowed := make(map[IntentSourceKind]struct{}, len(revocableKinds))
	for _, kind := range revocableKinds {
		if err := requireCatalogValue("source_kind", kind, intentSourceKinds); err != nil {
			return nil, nil, err
		}
		allowed[kind] = struct{}{}
	}

	var candidates []TrackingIntent
	err = c.withTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
SELECT intent_id, source_kind, source_locator, active, created_at, revoked_at, last_error
  FROM tracking_intents WHERE checkout_id = ? ORDER BY source_kind, source_locator`, checkoutID)
		if err != nil {
			return err
		}
		for rows.Next() {
			intent := TrackingIntent{CheckoutID: checkoutID}
			var (
				sourceKind string
				active     int
			)
			if err := rows.Scan(&intent.IntentID, &sourceKind, &intent.SourceLocator, &active,
				&intent.CreatedAt, &intent.RevokedAt, &intent.LastError); err != nil {
				_ = rows.Close()
				return err
			}
			intent.SourceKind = IntentSourceKind(sourceKind)
			intent.Active = active != 0
			if !intent.Active {
				continue
			}
			if _, ok := allowed[intent.SourceKind]; !ok {
				blocked = append(blocked, intent)
				continue
			}
			candidates = append(candidates, intent)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(blocked) != 0 || len(candidates) == 0 {
			return nil
		}
		result, err := tx.ExecContext(ctx, `
UPDATE tracking_intents SET active = 0, revoked_at = ?
 WHERE checkout_id = ? AND active = 1`, revokedAt, checkoutID)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != int64(len(candidates)) {
			return ErrCatalogStaleGuard
		}
		for i := range candidates {
			candidates[i].Active = false
			candidates[i].RevokedAt = revokedAt
		}
		revoked = candidates
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if len(blocked) != 0 {
		return nil, blocked, nil
	}
	return revoked, nil, nil
}

// --- intent transitions ------------------------------------------------

// BeginIntentTransition records the single in-flight mode change for a
// checkout and points the checkout row at it, in one transaction. A checkout
// that already has one reports ErrCatalogIntentTransitionActive and nothing is
// written — UNIQUE(checkout_id) is the enforcement, the pre-check only turns
// it into a typed error.
func (c *Catalog) BeginIntentTransition(ctx context.Context, transition IntentTransition) error {
	if err := transition.validate(); err != nil {
		return err
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		var existing string
		err := tx.QueryRowContext(ctx,
			`SELECT transition_id FROM intent_transitions WHERE checkout_id = ?`,
			transition.CheckoutID).Scan(&existing)
		switch {
		case err == nil:
			return fmt.Errorf("%w: checkout %s holds transition %s",
				ErrCatalogIntentTransitionActive, transition.CheckoutID, existing)
		case err != sql.ErrNoRows:
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO intent_transitions
  (transition_id, checkout_id, cause, prior_desired_mode, prior_effective_mode,
   requested_mode, prior_checkout_state, source_snapshot_hash, state,
   created_at, last_progress, last_error)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			transition.TransitionID, transition.CheckoutID, transition.Cause,
			catalogNullString(string(transition.PriorDesiredMode)),
			catalogNullString(string(transition.PriorEffectiveMode)),
			catalogNullString(string(transition.RequestedMode)),
			catalogNullString(string(transition.PriorCheckoutState)),
			catalogNullString(transition.SourceSnapshotHash),
			string(transition.State), transition.CreatedAt,
			transition.LastProgress, transition.LastError); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE checkouts SET active_intent_transition_id = ? WHERE checkout_id = ?`,
			transition.TransitionID, transition.CheckoutID)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return fmt.Errorf("%w: checkout %s", ErrCatalogNotFound, transition.CheckoutID)
		}
		return nil
	})
}

// GetIntentTransition returns a checkout's in-flight transition. The bool is
// false when the checkout has none.
func (c *Catalog) GetIntentTransition(ctx context.Context, checkoutID string) (IntentTransition, bool, error) {
	transition := IntentTransition{CheckoutID: checkoutID}
	var (
		priorDesired, priorEffective, requested sql.NullString
		priorState, snapshotHash                sql.NullString
		state                                   string
	)
	err := c.store.db.QueryRowContext(ctx, `
SELECT transition_id, cause, prior_desired_mode, prior_effective_mode, requested_mode,
       prior_checkout_state, source_snapshot_hash, state, created_at, last_progress, last_error
  FROM intent_transitions WHERE checkout_id = ?`, checkoutID).Scan(
		&transition.TransitionID, &transition.Cause, &priorDesired, &priorEffective,
		&requested, &priorState, &snapshotHash, &state,
		&transition.CreatedAt, &transition.LastProgress, &transition.LastError)
	if err == sql.ErrNoRows {
		return IntentTransition{}, false, nil
	}
	if err != nil {
		return IntentTransition{}, false, err
	}
	transition.PriorDesiredMode = CheckoutMode(priorDesired.String)
	transition.PriorEffectiveMode = CheckoutMode(priorEffective.String)
	transition.RequestedMode = CheckoutMode(requested.String)
	transition.PriorCheckoutState = CheckoutState(priorState.String)
	transition.SourceSnapshotHash = snapshotHash.String
	transition.State = IntentTransitionState(state)
	return transition, true, nil
}

// UpdateIntentTransitionProgress records how far an in-flight mode change
// got. Both ids guard the write, so a caller holding a stale transition id
// cannot stamp progress onto the transition that replaced its own.
//
// A transition that stays pending is one a retry may adopt; the error it
// carries is why the last attempt stopped, not a terminal verdict.
func (c *Catalog) UpdateIntentTransitionProgress(
	ctx context.Context,
	checkoutID, transitionID string,
	state IntentTransitionState,
	lastError string,
	lastProgress int64,
) error {
	if err := requireCatalogID("checkout_id", checkoutID); err != nil {
		return err
	}
	if err := requireCatalogID("transition_id", transitionID); err != nil {
		return err
	}
	if err := requireCatalogValue("state", state, intentTransitionStates); err != nil {
		return err
	}
	return c.execGuarded(ctx, fmt.Sprintf("transition %s on checkout %s", transitionID, checkoutID), `
UPDATE intent_transitions
   SET state = ?, last_error = ?, last_progress = ?
 WHERE transition_id = ? AND checkout_id = ?`,
		string(state), lastError, lastProgress, transitionID, checkoutID)
}

// CompleteIntentTransition releases the transition slot: it deletes the row
// and clears the checkout's pointer in one transaction. The delete is guarded
// by both ids, so a caller holding a stale transition id cannot release a
// transition that replaced its own.
func (c *Catalog) CompleteIntentTransition(ctx context.Context, checkoutID, transitionID string) error {
	if err := requireCatalogID("checkout_id", checkoutID); err != nil {
		return err
	}
	if err := requireCatalogID("transition_id", transitionID); err != nil {
		return err
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx,
			`DELETE FROM intent_transitions WHERE transition_id = ? AND checkout_id = ?`,
			transitionID, checkoutID)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return fmt.Errorf("%w: transition %s on checkout %s", ErrCatalogStaleGuard, transitionID, checkoutID)
		}
		_, err = tx.ExecContext(ctx, `
UPDATE checkouts SET active_intent_transition_id = NULL
 WHERE checkout_id = ? AND active_intent_transition_id = ?`, checkoutID, transitionID)
		return err
	})
}

// --- checkout path evidence --------------------------------------------

// UpsertCheckoutPathEvidence replaces a checkout's filesystem sample.
func (c *Catalog) UpsertCheckoutPathEvidence(ctx context.Context, evidence CheckoutPathEvidence) error {
	if err := requireCatalogID("checkout_id", evidence.CheckoutID); err != nil {
		return err
	}
	_, err := c.exec(ctx, `
INSERT INTO checkout_path_evidence
  (checkout_id, root_path_identity, root_volume_kind, root_volume_token,
   nearest_existing_ancestor_path, ancestor_volume_kind, ancestor_volume_token,
   common_dir_volume_kind, common_dir_volume_token, sampled_at, sample_generation)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(checkout_id) DO UPDATE SET
  root_path_identity             = excluded.root_path_identity,
  root_volume_kind               = excluded.root_volume_kind,
  root_volume_token              = excluded.root_volume_token,
  nearest_existing_ancestor_path = excluded.nearest_existing_ancestor_path,
  ancestor_volume_kind           = excluded.ancestor_volume_kind,
  ancestor_volume_token          = excluded.ancestor_volume_token,
  common_dir_volume_kind         = excluded.common_dir_volume_kind,
  common_dir_volume_token        = excluded.common_dir_volume_token,
  sampled_at                     = excluded.sampled_at,
  sample_generation              = excluded.sample_generation`,
		evidence.CheckoutID, evidence.RootPathIdentity, evidence.RootVolumeKind,
		evidence.RootVolumeToken, evidence.NearestExistingAncestorPath,
		evidence.AncestorVolumeKind, evidence.AncestorVolumeToken,
		evidence.CommonDirVolumeKind, evidence.CommonDirVolumeToken,
		evidence.SampledAt, evidence.SampleGeneration)
	return err
}

// GetCheckoutPathEvidence returns a checkout's last filesystem sample.
func (c *Catalog) GetCheckoutPathEvidence(ctx context.Context, checkoutID string) (CheckoutPathEvidence, bool, error) {
	evidence := CheckoutPathEvidence{CheckoutID: checkoutID}
	err := c.store.db.QueryRowContext(ctx, `
SELECT root_path_identity, root_volume_kind, root_volume_token,
       nearest_existing_ancestor_path, ancestor_volume_kind, ancestor_volume_token,
       common_dir_volume_kind, common_dir_volume_token, sampled_at, sample_generation
  FROM checkout_path_evidence WHERE checkout_id = ?`, checkoutID).Scan(
		&evidence.RootPathIdentity, &evidence.RootVolumeKind, &evidence.RootVolumeToken,
		&evidence.NearestExistingAncestorPath, &evidence.AncestorVolumeKind,
		&evidence.AncestorVolumeToken, &evidence.CommonDirVolumeKind,
		&evidence.CommonDirVolumeToken, &evidence.SampledAt, &evidence.SampleGeneration)
	if err == sql.ErrNoRows {
		return CheckoutPathEvidence{}, false, nil
	}
	if err != nil {
		return CheckoutPathEvidence{}, false, err
	}
	return evidence, true, nil
}

// --- dedicated graphs ---------------------------------------------------

// UpsertDedicatedGraph writes one dedicated-graph row. Setting IsPrimaryBase
// here is only legal while no other graph in the family holds it — the partial
// unique index refuses a second one. Moving the flag between graphs is
// SetPrimaryDedicatedGraph's job, which clears the incumbent first.
func (c *Catalog) UpsertDedicatedGraph(ctx context.Context, dedicated DedicatedGraph) error {
	return c.upsertDedicatedGraphIdentity(ctx, dedicated)
}

// GetDedicatedGraph returns one dedicated graph.
func (c *Catalog) GetDedicatedGraph(ctx context.Context, graphID string) (DedicatedGraph, bool, error) {
	dedicated := DedicatedGraph{GraphID: graphID}
	var (
		owner         sql.NullString
		activeGen     sql.NullInt64
		isPrimaryBase int
	)
	err := c.store.db.QueryRowContext(ctx, `
SELECT owner_checkout_id, repo_prefix, family_id, is_primary_base, active_generation_id, state
  FROM dedicated_graphs WHERE graph_id = ?`, graphID).Scan(
		&owner, &dedicated.RepoPrefix, &dedicated.FamilyID, &isPrimaryBase,
		&activeGen, &dedicated.State)
	if err == sql.ErrNoRows {
		return DedicatedGraph{}, false, nil
	}
	if err != nil {
		return DedicatedGraph{}, false, err
	}
	dedicated.OwnerCheckoutID = owner.String
	dedicated.ActiveGenerationID = activeGen.Int64
	dedicated.IsPrimaryBase = isPrimaryBase != 0
	return dedicated, true, nil
}

// GetDedicatedGraphByOwner returns the graph bound to one checkout owner.
// owner_checkout_id is unique, so it is the stable lookup when a restart or
// reload derives a different presentation prefix for an existing binding.
func (c *Catalog) GetDedicatedGraphByOwner(
	ctx context.Context, ownerCheckoutID string,
) (DedicatedGraph, bool, error) {
	if err := requireCatalogID("owner checkout", ownerCheckoutID); err != nil {
		return DedicatedGraph{}, false, err
	}
	dedicated := DedicatedGraph{OwnerCheckoutID: ownerCheckoutID}
	var (
		activeGen     sql.NullInt64
		isPrimaryBase int
	)
	err := c.store.db.QueryRowContext(ctx, `
SELECT graph_id, repo_prefix, family_id, is_primary_base, active_generation_id, state
  FROM dedicated_graphs WHERE owner_checkout_id = ?`, ownerCheckoutID).Scan(
		&dedicated.GraphID, &dedicated.RepoPrefix, &dedicated.FamilyID, &isPrimaryBase,
		&activeGen, &dedicated.State)
	if err == sql.ErrNoRows {
		return DedicatedGraph{}, false, nil
	}
	if err != nil {
		return DedicatedGraph{}, false, err
	}
	dedicated.ActiveGenerationID = activeGen.Int64
	dedicated.IsPrimaryBase = isPrimaryBase != 0
	return dedicated, true, nil
}

// ListDedicatedGraphs returns one family's dedicated graphs, ordered by graph
// id so two passes over an unchanged family see the same order. It is how a
// caller finds the family's primary base and the graph a given checkout owns,
// neither of which is addressable by a graph id it does not know yet.
func (c *Catalog) ListDedicatedGraphs(ctx context.Context, familyID string) ([]DedicatedGraph, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cached, epoch, hit := c.store.catalogGraphCache.get(c.store, familyID)
	if hit {
		return slices.Clone(cached), nil
	}
	rows, err := c.store.catalogReadDB().QueryContext(ctx, `
SELECT graph_id, owner_checkout_id, repo_prefix, is_primary_base, active_generation_id, state
  FROM dedicated_graphs WHERE family_id = ? ORDER BY graph_id`, familyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DedicatedGraph
	for rows.Next() {
		dedicated := DedicatedGraph{FamilyID: familyID}
		var (
			owner         sql.NullString
			activeGen     sql.NullInt64
			isPrimaryBase int
		)
		if err := rows.Scan(&dedicated.GraphID, &owner, &dedicated.RepoPrefix,
			&isPrimaryBase, &activeGen, &dedicated.State); err != nil {
			return nil, err
		}
		dedicated.OwnerCheckoutID = owner.String
		dedicated.ActiveGenerationID = activeGen.Int64
		dedicated.IsPrimaryBase = isPrimaryBase != 0
		out = append(out, dedicated)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	c.store.catalogGraphCache.put(c.store, familyID, epoch, slices.Clone(out))
	return out, nil
}

// DeleteDedicatedGraph removes a dedicated-graph row. The graph's generations
// are not touched: active_generation_id is a plain integer, so a caller that
// wants them gone prunes them itself.
func (c *Catalog) DeleteDedicatedGraph(ctx context.Context, graphID string) error {
	if err := requireCatalogID("graph_id", graphID); err != nil {
		return err
	}
	err := c.deleteOne(ctx, fmt.Sprintf("dedicated graph %s", graphID),
		`DELETE FROM dedicated_graphs WHERE graph_id = ?`, graphID)
	if err == nil {
		noteAnyGenerationReferenceReleased()
	}
	return err
}

// SetPrimaryDedicatedGraph moves the family's primary base to one graph. The
// family's primary_epoch is the compare-and-set token: a promotion carrying a
// stale epoch changes nothing and reports ErrCatalogStaleGuard, so two
// reconcilers cannot each believe they installed the primary. The incumbent is
// cleared before the new holder is set, because the partial unique index
// permits exactly one is_primary_base row per family at any point.
func (c *Catalog) SetPrimaryDedicatedGraph(ctx context.Context, req SetPrimaryDedicatedGraphRequest) error {
	if err := requireCatalogID("family_id", req.FamilyID); err != nil {
		return err
	}
	if err := requireCatalogID("graph_id", req.GraphID); err != nil {
		return err
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateDedicatedGraphAdmissionTx(ctx, tx, req.GraphID); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
UPDATE repository_families
   SET primary_epoch = primary_epoch + 1, last_seen = ?
 WHERE family_id = ? AND primary_epoch = ?`,
			req.LastSeen, req.FamilyID, req.ExpectedPrimaryEpoch)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return fmt.Errorf("%w: family %s primary epoch %d",
				ErrCatalogStaleGuard, req.FamilyID, req.ExpectedPrimaryEpoch)
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE dedicated_graphs SET is_primary_base = 0
 WHERE family_id = ? AND is_primary_base = 1 AND graph_id <> ?`,
			req.FamilyID, req.GraphID); err != nil {
			return err
		}
		result, err = tx.ExecContext(ctx, `
UPDATE dedicated_graphs SET is_primary_base = 1
 WHERE graph_id = ? AND family_id = ?`, req.GraphID, req.FamilyID)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			return fmt.Errorf("%w: graph %s in family %s", ErrCatalogNotFound, req.GraphID, req.FamilyID)
		}
		return nil
	})
}

// --- view generations ---------------------------------------------------

const viewGenerationColumns = `owner_kind, graph_id, layer_id, checkout_id, generation_kind,
	base_generation_id, lower_view_fingerprint, tree_oid, provenance_commit_oid, config_hash,
	extractor_versions, resolver_version, dependency_revision, state, covered_files, affected_files, storage_bytes,
	completeness, created_at, published_at, last_selected, error`

const insertViewGenerationSQL = `
INSERT INTO view_generations (` + viewGenerationColumns + `)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// viewGenerationInsertArgs binds one generation row in viewGenerationColumns
// order, so the plain insert and the coalescing one cannot drift.
func viewGenerationInsertArgs(generation ViewGeneration) []any {
	return []any{
		generation.OwnerKind, generation.GraphID,
		catalogNullString(generation.LayerID), catalogNullString(generation.CheckoutID),
		generation.GenerationKind, catalogNullInt(generation.BaseGenerationID),
		generation.LowerViewFingerprint, generation.TreeOID,
		catalogNullString(generation.ProvenanceCommitOID), generation.ConfigHash,
		generation.ExtractorVersions, generation.ResolverVersion, generation.DependencyRevision, string(generation.State),
		generation.CoveredFiles, generation.AffectedFiles, generation.StorageBytes,
		generation.Completeness, generation.CreatedAt, generation.PublishedAt,
		generation.LastSelected, generation.Error,
	}
}

// CreateViewGeneration inserts a generation and returns its assigned id. The
// row is written exactly once; afterwards only PublishViewGeneration may
// change it, and only out of the building state.
func (c *Catalog) CreateViewGeneration(ctx context.Context, generation ViewGeneration) (int64, error) {
	if err := generation.validate(); err != nil {
		return 0, err
	}
	var generationID int64
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateDedicatedGraphAdmissionTx(ctx, tx, generation.GraphID); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, insertViewGenerationSQL, viewGenerationInsertArgs(generation)...)
		if err != nil {
			return err
		}
		generationID, err = result.LastInsertId()
		if err != nil {
			return err
		}
		if generation.BaseGenerationID <= 0 {
			return nil
		}
		return validateViewGenerationAdmissionTx(ctx, tx, generation.BaseGenerationID)
	})
	if err != nil {
		return 0, err
	}
	return generationID, nil
}

// scanViewGeneration reads one row in viewGenerationColumns order, folding the
// nullable columns back to their zero value. The single read and the listing
// share it so the two cannot drift.
func scanViewGeneration(scan func(...any) error, generation *ViewGeneration) error {
	var (
		layerID, checkoutID, provenance sql.NullString
		baseGeneration                  sql.NullInt64
		state                           string
	)
	err := scan(
		&generation.OwnerKind, &generation.GraphID, &layerID, &checkoutID,
		&generation.GenerationKind, &baseGeneration, &generation.LowerViewFingerprint,
		&generation.TreeOID, &provenance, &generation.ConfigHash,
		&generation.ExtractorVersions, &generation.ResolverVersion, &generation.DependencyRevision, &state,
		&generation.CoveredFiles, &generation.AffectedFiles, &generation.StorageBytes,
		&generation.Completeness, &generation.CreatedAt, &generation.PublishedAt,
		&generation.LastSelected, &generation.Error)
	if err != nil {
		return err
	}
	generation.LayerID = layerID.String
	generation.CheckoutID = checkoutID.String
	generation.ProvenanceCommitOID = provenance.String
	generation.BaseGenerationID = baseGeneration.Int64
	generation.State = ViewGenerationState(state)
	return nil
}

// GetViewGeneration returns one generation.
func (c *Catalog) GetViewGeneration(ctx context.Context, generationID int64) (ViewGeneration, bool, error) {
	generation := ViewGeneration{GenerationID: generationID}
	row := c.store.readPool().QueryRowContext(ctx,
		`SELECT `+viewGenerationColumns+` FROM view_generations WHERE generation_id = ?`,
		generationID)
	err := scanViewGeneration(row.Scan, &generation)
	if err == sql.ErrNoRows {
		return ViewGeneration{}, false, nil
	}
	if err != nil {
		return ViewGeneration{}, false, err
	}
	return generation, true, nil
}

// maxReusableViewGenerationCandidates bounds one FindReusableViewGenerations
// call, the way maxDedicatedBaseReuseCandidates bounds the committed base's
// own equal-identity lookup. A layer identity that has been built more than a
// handful of times has a servable row at the top of the list or nowhere.
const maxReusableViewGenerationCandidates = 16

// reusableViewGenerationMatchSQL finds the servable generations a repeat build
// request may route instead of rebuilding.
//
// It is buildingViewGenerationMatchSQL's sibling and compares exactly the same
// identity columns — the two must agree about what "the same build" is, or the
// reuse lookup would route a payload the coalescing rule would not have shared.
// The only differences are the states (a build that has finished rather than
// one in flight) and the ordering (newest first: an identical identity built
// twice is the same payload, and the newest row is the one least likely to be
// retired under the caller).
//
// It reads metadata only — no payload row is touched.
//
// It names ONE state, and FindReusableViewGenerations runs it once per servable
// state rather than folding both into an IN. That is a query-plan decision, not
// a style one. view_generations_by_graph_state is (graph_id, state,
// generation_id DESC), so a single-state predicate lets the index supply the
// ordering too: EXPLAIN QUERY PLAN reports
//
//	SEARCH view_generations USING INDEX view_generations_by_graph_state (graph_id=? AND state=?)
//
// and nothing else. With `state IN (?, ?)` the index still seeks — the scan is
// never over the whole table — but the ordering spans two disjoint ranges, so
// the plan grows a `USE TEMP B-TREE FOR ORDER BY` that materialises and sorts
// every ready-or-superseded generation of the graph before LIMIT can apply.
// This is a per-cache-miss cost on the coordinator's hot cycle path, in an item
// whose whole purpose is to do less work, so the sort is not paid.
const reusableViewGenerationMatchSQL = `
SELECT generation_id, ` + viewGenerationColumns + ` FROM view_generations
 WHERE state = ? AND graph_id = ? AND owner_kind = ? AND generation_kind = ?
   AND IFNULL(layer_id, '') = ? AND IFNULL(checkout_id, '') = ?
   AND IFNULL(base_generation_id, 0) = ?
   AND lower_view_fingerprint = ? AND tree_oid = ?
   AND IFNULL(provenance_commit_oid, '') = ? AND config_hash = ?
   AND extractor_versions = ? AND resolver_version = ? AND dependency_revision = ?
 ORDER BY generation_id DESC LIMIT ?`

// FindReusableViewGenerations returns the servable generations whose build
// identity is exactly identity's, newest first.
//
// This is the durable half of layer reuse. A coordinator's own cache is
// process-local and a few entries deep, so a daemon restart — or a branch
// visited once more than the cache is wide — re-indexes a tree whose payload is
// still sitting in the database. The catalog is where that payload is
// addressable by identity rather than by pointer.
//
// It is a read. Nothing here allocates, adopts, publishes or retires: the
// caller decides whether to route what it finds, and routing is its own
// compare-and-set. A generation still being built is deliberately outside the
// result — it is not servable, and coalescing onto it is
// AdoptOrCreateViewGeneration's job, not this one's.
//
// An identity with no layer id is refused rather than matched, the same
// exclusion AdoptOrCreateViewGeneration makes: an unnamed build is nobody's
// layer and must never be handed to a second owner.
//
// The two servable states are asked for separately and merged here, so that
// each seek can ride the index's own generation_id DESC ordering instead of
// sorting the graph's whole servable population — see
// reusableViewGenerationMatchSQL for the plan. Each arm is bounded by the same
// limit and the merge re-applies it, so the call reads at most twice the limit
// and returns at most the limit, newest first.
func (c *Catalog) FindReusableViewGenerations(
	ctx context.Context,
	identity ViewGeneration,
	limit int,
) ([]ViewGeneration, error) {
	if identity.LayerID == "" {
		return nil, fmt.Errorf("%w: layer_id is required for reuse", ErrCatalogInvalidValue)
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: limit %d", ErrCatalogInvalidValue, limit)
	}
	if limit == 0 || limit > maxReusableViewGenerationCandidates {
		limit = maxReusableViewGenerationCandidates
	}
	var out []ViewGeneration
	for _, state := range []ViewGenerationState{ViewGenerationReady, ViewGenerationSuperseded} {
		found, err := c.reusableViewGenerationsInState(ctx, identity, state, limit)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	// Each arm is already newest-first; the merge is only between them.
	slices.SortFunc(out, func(a, b ViewGeneration) int {
		return cmp.Compare(b.GenerationID, a.GenerationID)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// reusableViewGenerationsInState is one arm of the reuse lookup: the servable
// generations in exactly one state whose identity is identity's, newest first
// and bounded.
func (c *Catalog) reusableViewGenerationsInState(
	ctx context.Context,
	identity ViewGeneration,
	state ViewGenerationState,
	limit int,
) ([]ViewGeneration, error) {
	rows, err := c.store.db.QueryContext(ctx, reusableViewGenerationMatchSQL,
		string(state),
		identity.GraphID, identity.OwnerKind, identity.GenerationKind,
		identity.LayerID, identity.CheckoutID, identity.BaseGenerationID,
		identity.LowerViewFingerprint, identity.TreeOID, identity.ProvenanceCommitOID,
		identity.ConfigHash, identity.ExtractorVersions, identity.ResolverVersion,
		identity.DependencyRevision, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ViewGeneration
	for rows.Next() {
		var generation ViewGeneration
		err := scanViewGeneration(func(dest ...any) error {
			return rows.Scan(append([]any{&generation.GenerationID}, dest...)...)
		}, &generation)
		if err != nil {
			return nil, err
		}
		out = append(out, generation)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// maxViewGenerationListing bounds one ListViewGenerations call, whether or not
// the caller asked for a bound.
//
// The scan's only caller is a janitor pass that offers what it finds for
// retirement, and a pass that returned the whole table would grow with the
// installation while collecting the same handful of generations each time. 512
// is far more than the layers a family accumulates between two sweeps, so a
// healthy store is enumerated whole; a store that somehow holds more is
// collected across several passes instead of in one unbounded read.
const maxViewGenerationListing = 512

// ListViewGenerations enumerates generations, newest id first.
//
// It is the recovery read for retirement. Every other handle on a generation is
// something that points at it, so the set of generations nobody should be
// keeping is exactly the set nothing names — which cannot be derived from the
// pointers. The listing is what lets a caller re-derive it from the rows.
//
// A filter that names a graph rides view_generations_by_graph_state, whose
// trailing generation_id DESC is this ordering; one that does not scans the
// table under the same bound.
func (c *Catalog) ListViewGenerations(ctx context.Context, filter ViewGenerationFilter) ([]ViewGeneration, error) {
	if filter.Limit < 0 {
		return nil, fmt.Errorf("%w: limit %d", ErrCatalogInvalidValue, filter.Limit)
	}
	if filter.BeforeGenerationID < 0 {
		return nil, fmt.Errorf("%w: before_generation_id %d", ErrCatalogInvalidValue, filter.BeforeGenerationID)
	}
	if filter.GraphID != "" && filter.MissingGraph {
		return nil, fmt.Errorf("%w: graph_id and missing_graph are mutually exclusive", ErrCatalogInvalidValue)
	}
	limit := filter.Limit
	if limit == 0 || limit > maxViewGenerationListing {
		limit = maxViewGenerationListing
	}

	var (
		clauses []string
		args    []any
	)
	if filter.GraphID != "" {
		clauses = append(clauses, `graph_id = ?`)
		args = append(args, filter.GraphID)
	}
	if filter.MissingGraph {
		clauses = append(clauses, `graph_id <> '' AND NOT EXISTS (`+
			`SELECT 1 FROM dedicated_graphs WHERE dedicated_graphs.graph_id = view_generations.graph_id`+
			`)`)
	}
	if filter.ExcludeContractAttached {
		clauses = append(clauses, `NOT (generation_kind = 'contract_analysis' AND `+contractAttachmentReferenceCorrelatedSQL+`)`)
	}
	if filter.BeforeGenerationID > 0 {
		clauses = append(clauses, `generation_id < ?`)
		args = append(args, filter.BeforeGenerationID)
	}
	if len(filter.States) > 0 {
		placeholders := make([]string, len(filter.States))
		for i, state := range filter.States {
			if err := requireCatalogValue("state", state, viewGenerationStates); err != nil {
				return nil, err
			}
			placeholders[i] = "?"
			args = append(args, string(state))
		}
		clauses = append(clauses, `state IN (`+strings.Join(placeholders, ", ")+`)`)
	}
	if filter.OwnerKind != "" {
		clauses = append(clauses, `owner_kind = ?`)
		args = append(args, filter.OwnerKind)
	}
	if filter.CheckoutID != "" {
		clauses = append(clauses, `checkout_id = ?`)
		args = append(args, filter.CheckoutID)
	}
	if filter.GenerationKind != "" {
		clauses = append(clauses, `generation_kind = ?`)
		args = append(args, filter.GenerationKind)
	}
	if filter.TreeOID != "" {
		clauses = append(clauses, `tree_oid = ?`)
		args = append(args, filter.TreeOID)
	}

	query := `SELECT generation_id, ` + viewGenerationColumns + ` FROM view_generations`
	if len(clauses) > 0 {
		query += ` WHERE ` + strings.Join(clauses, " AND ")
	}
	query += ` ORDER BY generation_id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := c.store.readPool().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ViewGeneration
	for rows.Next() {
		var generation ViewGeneration
		err := scanViewGeneration(func(dest ...any) error {
			return rows.Scan(append([]any{&generation.GenerationID}, dest...)...)
		}, &generation)
		if err != nil {
			return nil, err
		}
		out = append(out, generation)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// PublishViewGeneration is the building -> ready transition and the only write
// a generation ever receives after creation. The WHERE clause carries the
// expected state, so a generation that is already ready (or failed, or
// retiring) is immutable: the update matches nothing and reports
// ErrCatalogStaleGuard.
func (c *Catalog) PublishViewGeneration(ctx context.Context, generationID, publishedAt int64) error {
	return c.publishViewGenerationWithInputWitness(ctx, generationID, publishedAt, nil)
}

func (c *Catalog) publishViewGenerationWithInputWitness(ctx context.Context, generationID, publishedAt int64, witness *PayloadInputWitness) error {
	if generationID <= 0 {
		return fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	return c.execGuardedWithInputWitness(ctx, witness, fmt.Sprintf("view generation %d is not building", generationID), `
UPDATE view_generations SET state = ?, published_at = ?
 WHERE generation_id = ? AND state = ?`,
		string(ViewGenerationReady), publishedAt, generationID, string(ViewGenerationBuilding))
}

// buildingViewGenerationMatchSQL finds the in-flight generation a repeat build
// request may adopt. Every column of the build identity is compared, so two
// requests coalesce only when they would produce the same payload. The
// nullable columns are folded to their zero value first: SQLite compares NULL
// to anything as NULL, which would make an unset layer match nothing including
// itself.
const buildingViewGenerationMatchSQL = `
SELECT generation_id FROM view_generations
 WHERE state = ? AND graph_id = ? AND owner_kind = ? AND generation_kind = ?
   AND IFNULL(layer_id, '') = ? AND IFNULL(checkout_id, '') = ?
   AND IFNULL(base_generation_id, 0) = ?
   AND lower_view_fingerprint = ? AND tree_oid = ?
   AND IFNULL(provenance_commit_oid, '') = ? AND config_hash = ?
   AND extractor_versions = ? AND resolver_version = ? AND dependency_revision = ?
 ORDER BY generation_id LIMIT 1`

// AdoptOrCreateViewGeneration returns the id of the building generation this
// request may share, creating one when none matches. The bool reports adoption.
//
// Coalescing follows ref_view_builds_single_inflight: two requests for the same
// inputs share one in-flight build instead of racing to produce the same
// generation twice. A generation with no layer is deliberately outside the rule
// — the same exclusion that index makes for a build with no base generation —
// so an unnamed build always gets its own generation.
//
// The lookup and the insert run in one transaction under the mutation gate,
// which is what makes the check-then-insert atomic against a concurrent begin.
func (c *Catalog) AdoptOrCreateViewGeneration(ctx context.Context, generation ViewGeneration) (int64, bool, error) {
	if err := generation.validate(); err != nil {
		return 0, false, err
	}
	if generation.State != ViewGenerationBuilding {
		return 0, false, fmt.Errorf("%w: state %q, want %q",
			ErrCatalogInvalidValue, generation.State, ViewGenerationBuilding)
	}
	var (
		generationID int64
		adopted      bool
	)
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateDedicatedGraphAdmissionTx(ctx, tx, generation.GraphID); err != nil {
			return err
		}
		if generation.LayerID != "" {
			err := tx.QueryRowContext(ctx, buildingViewGenerationMatchSQL,
				string(ViewGenerationBuilding), generation.GraphID, generation.OwnerKind,
				generation.GenerationKind, generation.LayerID, generation.CheckoutID,
				generation.BaseGenerationID, generation.LowerViewFingerprint,
				generation.TreeOID, generation.ProvenanceCommitOID, generation.ConfigHash,
				generation.ExtractorVersions, generation.ResolverVersion, generation.DependencyRevision).Scan(&generationID)
			if err == nil {
				adopted = true
				// The exact match includes BaseGenerationID; reusing its row
				// does not authorize grandfathered retiring ancestry.
				return validateViewGenerationAdmissionTx(ctx, tx, generation.BaseGenerationID)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, insertViewGenerationSQL, viewGenerationInsertArgs(generation)...)
		if err != nil {
			return err
		}
		generationID, err = result.LastInsertId()
		if err != nil {
			return err
		}
		return validateViewGenerationAdmissionTx(ctx, tx, generation.BaseGenerationID)
	})
	if err != nil {
		return 0, false, err
	}
	return generationID, adopted, nil
}

// SetViewGenerationState moves a generation to another lifecycle state. The
// expected states are the compare-and-set guard; passing none accepts whatever
// the row currently holds. Retirement must use BeginViewGenerationRetirement,
// which atomically checks references before installing the retiring fence.
func (c *Catalog) SetViewGenerationState(ctx context.Context, generationID int64, next ViewGenerationState, expected ...ViewGenerationState) error {
	if generationID <= 0 {
		return fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	if err := requireCatalogValue("state", next, viewGenerationStates); err != nil {
		return err
	}
	query := `UPDATE view_generations SET state = ? WHERE generation_id = ?`
	args := []any{string(next), generationID}
	if len(expected) > 0 {
		placeholders := make([]string, len(expected))
		for i, state := range expected {
			if err := requireCatalogValue("expected_state", state, viewGenerationStates); err != nil {
				return err
			}
			placeholders[i] = "?"
			args = append(args, string(state))
		}
		query += ` AND state IN (` + strings.Join(placeholders, ", ") + `)`
	}
	return c.execGuarded(ctx, fmt.Sprintf("view generation %d cannot become %s", generationID, next), query, args...)
}

const viewGenerationErrorMaxBytes = 1024

// trimViewGenerationError normalizes a view-generation failure reason and
// bounds it to viewGenerationErrorMaxBytes without splitting a UTF-8 rune.
func trimViewGenerationError(reason string) string {
	reason = strings.TrimSpace(reason)
	if len(reason) <= viewGenerationErrorMaxBytes {
		return reason
	}
	cut := viewGenerationErrorMaxBytes
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut]
}

// FailViewGeneration marks a generation failed and records why it did not
// reach ready in view_generations.error. The expected states are the
// compare-and-set guard; passing none accepts whatever the row currently holds.
func (c *Catalog) FailViewGeneration(ctx context.Context, generationID int64, reason string, expected ...ViewGenerationState) error {
	if generationID <= 0 {
		return fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	query := `UPDATE view_generations SET state = ?, error = ? WHERE generation_id = ?`
	args := []any{string(ViewGenerationFailed), trimViewGenerationError(reason), generationID}
	if len(expected) > 0 {
		placeholders := make([]string, len(expected))
		for i, state := range expected {
			if err := requireCatalogValue("expected_state", state, viewGenerationStates); err != nil {
				return err
			}
			placeholders[i] = "?"
			args = append(args, string(state))
		}
		query += ` AND state IN (` + strings.Join(placeholders, ", ") + `)`
	}
	return c.execGuarded(ctx, fmt.Sprintf("view generation %d cannot become %s", generationID, ViewGenerationFailed), query, args...)
}

// UpdateViewGenerationRollup records the payload measurements taken just
// before a publish. It is guarded on the building state for the same reason
// PublishViewGeneration is: a published generation's row is immutable.
func (c *Catalog) UpdateViewGenerationRollup(ctx context.Context, generationID, coveredFiles, affectedFiles, storageBytes int64) error {
	if generationID <= 0 {
		return fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	return c.execGuarded(ctx, fmt.Sprintf("view generation %d is not building", generationID), `
UPDATE view_generations SET covered_files = ?, affected_files = ?, storage_bytes = ?
 WHERE generation_id = ? AND state = ?`,
		coveredFiles, affectedFiles, storageBytes, generationID, string(ViewGenerationBuilding))
}

// WithdrawProducer marks one producer of a generation unavailable.
//
// It is the write behind a capability a view has stopped being able to serve
// — the source bytes it was built from have left the object store, say. One
// producer row moves and nothing else does, so everything the generation
// already holds keeps answering; the read that discovered the loss is what
// calls it, and a second discovery reports a stale guard rather than writing
// the same verdict twice.
//
// It is a control-plane write on purpose. A published generation is sealed
// against payload writes, and this has to go through on exactly such a
// generation: the withdrawal is a statement about what the payload can no
// longer produce, not a change to the payload.
func (c *Catalog) WithdrawProducer(ctx context.Context, generationID int64, producer, reason string) error {
	if generationID <= 0 {
		return fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	if err := requireCatalogID("producer", producer); err != nil {
		return err
	}
	return c.execGuarded(ctx,
		fmt.Sprintf("producer %s of generation %d is already unavailable or undeclared", producer, generationID), `
UPDATE generation_producer_completeness SET state = ?, reason = ?
 WHERE view_gen = ? AND producer = ? AND state != ?`,
		string(ProducerStateUnavailable), reason, generationID, producer, string(ProducerStateUnavailable))
}

// ViewGenerationReferences is which kinds of pointer still name a generation.
// It is the reference guard's verdict broken out by holder, so a refused
// retirement can say why it was refused instead of only that it was.
type ViewGenerationReferences struct {
	// Routed is a checkout route naming the generation in either slot.
	Routed bool
	// RefViewed is a ref view serving it as its active generation.
	RefViewed bool
	// Based is another generation naming it as the layer beneath.
	Based bool
	// GraphActive is a dedicated graph's active pointer.
	GraphActive bool
	// DedicatedPublication is the graph's current build/publication association.
	DedicatedPublication bool
	ContractAttached     bool
}

// Any reports whether any pointer names the generation. It is the boolean the
// delete guard enforces.
func (r ViewGenerationReferences) Any() bool {
	return r.Routed || r.RefViewed || r.Based || r.GraphActive || r.DedicatedPublication || r.ContractAttached
}

// ViewGenerationReferenced reports whether anything still points at a
// generation. It asks exactly what DeleteViewGeneration's guard asks, so a
// caller about to delete a generation's payload can refuse before it starts
// instead of after.
func (c *Catalog) ViewGenerationReferenced(ctx context.Context, generationID int64) (bool, error) {
	refs, err := c.ViewGenerationReferences(ctx, generationID)
	return refs.Any(), err
}

// ViewGenerationReferences reports which pointers still name a generation, in
// one query. It is the same set of EXISTS clauses the delete guard runs, kept
// apart rather than OR-ed together so the caller can classify the refusal.
func (c *Catalog) ViewGenerationReferences(
	ctx context.Context, generationID int64,
) (ViewGenerationReferences, error) {
	var refs ViewGenerationReferences
	if generationID <= 0 {
		return refs, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	err := c.store.readPool().QueryRowContext(ctx, viewGenerationReferencesSQL,
		generationID, generationID, generationID, generationID, generationID, generationID, generationID,
	).Scan(&refs.Routed, &refs.RefViewed, &refs.Based, &refs.GraphActive, &refs.DedicatedPublication, &refs.ContractAttached)
	return refs, err
}

// The delete guard and the read-pool probe differ only in how they name
// the generation: seven bound IDs for a single row, or the outer query's
// generation_id for a batch. Expand only these fixed SQL expressions at init.
const viewGenerationReferencedSQLTemplate = `
SELECT EXISTS(SELECT 1 FROM checkout_routes WHERE commit_generation_id = %[1]s OR dirty_generation_id = %[1]s)
    OR EXISTS(SELECT 1 FROM ref_views WHERE active_generation_id = %[1]s)
    OR EXISTS(SELECT 1 FROM view_generations WHERE base_generation_id = %[1]s%[2]s)
    OR EXISTS(SELECT 1 FROM dedicated_graphs WHERE active_generation_id = %[1]s)
    OR EXISTS(SELECT 1 FROM dedicated_base_publications
              WHERE generation_id = %[1]s AND attempt_state IN ('building', 'ready', 'adopted'))
    OR ` + contractAttachmentReferenceSQL

var viewGenerationReferencedSQL = viewGenerationReferencedExceptSQL("?", "")

// viewGenerationReferencedExceptSQL is the reference check for generation, with
// exceptBase narrowing which generations count when they are based on it.
func viewGenerationReferencedExceptSQL(generation, exceptBase string) string {
	return fmt.Sprintf(viewGenerationReferencedSQLTemplate, generation, exceptBase)
}

// viewGenerationReferencesSQL is the same guard with its clauses kept apart,
// so one round trip answers both "is it referenced" and "by what".
var viewGenerationReferencesSQL = `
SELECT EXISTS(SELECT 1 FROM checkout_routes WHERE commit_generation_id = ? OR dirty_generation_id = ?),
       EXISTS(SELECT 1 FROM ref_views WHERE active_generation_id = ?),
       EXISTS(SELECT 1 FROM view_generations WHERE base_generation_id = ?),
       EXISTS(SELECT 1 FROM dedicated_graphs WHERE active_generation_id = ?),
       EXISTS(SELECT 1 FROM dedicated_base_publications
               WHERE generation_id = ? AND attempt_state IN ('building', 'ready', 'adopted')),
       ` + fmt.Sprintf(contractAttachmentReferenceSQL, "?")

// DeleteViewGeneration removes a generation nothing points at. SQLite's own
// foreign keys already refuse a delete under a route, a ref view, or another
// generation's base pointer (a non-deferred NO ACTION constraint is enforced
// as RESTRICT); this checks the same references — plus dedicated_graphs'
// deliberately key-free active pointer and current dedicated publication
// associations — first, so the caller gets one typed refusal instead of a driver
// constraint string.
func (c *Catalog) DeleteViewGeneration(ctx context.Context, generationID int64) error {
	_, _, err := c.deleteViewGeneration(ctx, generationID)
	return err
}

// deleteViewGeneration is DeleteViewGeneration reporting the base the deleted
// row named when it was deleted (0 for none): the generation whose "based"
// reference the delete released. It is read in the deleting transaction, so a
// rebase that moved the row after a caller read it is not missed. It also
// reports whether releasing the child superseded that base.
func (c *Catalog) deleteViewGeneration(ctx context.Context, generationID int64) (base int64, baseSuperseded bool, err error) {
	if generationID <= 0 {
		return 0, false, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, generationID)
	}
	err = c.withTx(ctx, func(tx *sql.Tx) error {
		base, baseSuperseded, err = c.deleteViewGenerationTx(ctx, tx, generationID)
		return err
	})
	if err != nil {
		return 0, false, err
	}
	recordRefViewSuperseded(baseSuperseded)
	return base, baseSuperseded, nil
}

// deleteViewGenerationTx is deleteViewGeneration inside the caller's
// transaction. A generation that is missing or referenced again is refused
// before anything is written.
func (c *Catalog) deleteViewGenerationTx(ctx context.Context, tx *sql.Tx, generationID int64) (base int64, baseSuperseded bool, err error) {
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(base_generation_id, 0) FROM view_generations WHERE generation_id = ?`, generationID,
	).Scan(&base); errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("%w: generation %d", ErrCatalogNotFound, generationID)
	} else if err != nil {
		return 0, false, err
	}
	referenced, err := viewGenerationRetirementReferencedTx(ctx, tx, generationID)
	if err != nil {
		return 0, false, err
	}
	if referenced {
		return 0, false, fmt.Errorf("%w: generation %d", ErrCatalogGenerationReferenced, generationID)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM contract_attachment_inputs WHERE (repo_prefix,checkout_id,input_version,input_fingerprint) IN (SELECT repo_prefix,checkout_id,input_version,input_fingerprint FROM contract_attachments WHERE payload_generation=?)`, generationID); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM contract_attachment_work WHERE (repo_prefix,checkout_id,attachment_version,attachment_fingerprint) IN (SELECT repo_prefix,checkout_id,input_version,input_fingerprint FROM contract_attachments WHERE payload_generation=?)`, generationID); err != nil {
		return 0, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM contract_attachments WHERE payload_generation=?`, generationID); err != nil {
		return 0, false, err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM view_generations WHERE generation_id = ?`, generationID)
	if err != nil {
		return 0, false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if changed == 0 {
		return 0, false, fmt.Errorf("%w: generation %d", ErrCatalogNotFound, generationID)
	}
	if base > 0 {
		baseSuperseded, err = c.supersedeUnreferencedRefViewGenerationTx(ctx, tx, base, 0)
	}
	return base, baseSuperseded, err
}

// --- view layers --------------------------------------------------------

// UpsertViewLayer writes one layer row.
func (c *Catalog) UpsertViewLayer(ctx context.Context, layer ViewLayer) error {
	if err := layer.validate(); err != nil {
		return err
	}
	_, err := c.exec(ctx, `
INSERT INTO view_layers (layer_id, kind, graph_id, checkout_id, target_ref, target_commit, target_tree)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(layer_id) DO UPDATE SET
  kind          = excluded.kind,
  graph_id      = excluded.graph_id,
  checkout_id   = excluded.checkout_id,
  target_ref    = excluded.target_ref,
  target_commit = excluded.target_commit,
  target_tree   = excluded.target_tree`,
		layer.LayerID, layer.Kind, layer.GraphID,
		catalogNullString(layer.CheckoutID), catalogNullString(layer.TargetRef),
		layer.TargetCommit, layer.TargetTree)
	return err
}

// GetViewLayer returns one layer.
func (c *Catalog) GetViewLayer(ctx context.Context, layerID string) (ViewLayer, bool, error) {
	layer := ViewLayer{LayerID: layerID}
	var checkoutID, targetRef sql.NullString
	err := c.store.db.QueryRowContext(ctx, `
SELECT kind, graph_id, checkout_id, target_ref, target_commit, target_tree
  FROM view_layers WHERE layer_id = ?`, layerID).Scan(
		&layer.Kind, &layer.GraphID, &checkoutID, &targetRef,
		&layer.TargetCommit, &layer.TargetTree)
	if err == sql.ErrNoRows {
		return ViewLayer{}, false, nil
	}
	if err != nil {
		return ViewLayer{}, false, err
	}
	layer.CheckoutID = checkoutID.String
	layer.TargetRef = targetRef.String
	return layer, true, nil
}

// --- checkout routes ----------------------------------------------------

// UpsertCheckoutRoute writes a checkout's route row, including its epoch.
// Repointing an existing route is FlipCheckoutRoute's job: this write does not
// compare-and-set, so it is for installing a route, not for moving one.
func (c *Catalog) UpsertCheckoutRoute(ctx context.Context, route CheckoutRoute) error {
	if err := route.validate(); err != nil {
		return err
	}
	var previous []int64
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateDedicatedGraphAdmissionTx(ctx, tx, route.GraphID); err != nil {
			return err
		}
		var err error
		if previous, err = routeGenerationsTx(ctx, tx, route.CheckoutID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
INSERT INTO checkout_routes
  (checkout_id, graph_id, commit_generation_id, dirty_generation_id, route_epoch, state)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(checkout_id) DO UPDATE SET
  graph_id             = excluded.graph_id,
  commit_generation_id = excluded.commit_generation_id,
  dirty_generation_id  = excluded.dirty_generation_id,
  route_epoch          = excluded.route_epoch,
  state                = excluded.state`,
			route.CheckoutID, route.GraphID, catalogNullInt(route.CommitGenerationID),
			catalogNullInt(route.DirtyGenerationID), route.RouteEpoch, string(route.State))
		if err != nil {
			return err
		}
		if err := validateViewGenerationAdmissionTx(ctx, tx, route.CommitGenerationID); err != nil {
			return err
		}
		if route.DirtyGenerationID != route.CommitGenerationID {
			return validateViewGenerationAdmissionTx(ctx, tx, route.DirtyGenerationID)
		}
		return nil
	})
	if err == nil {
		// A route re-installed over an existing row may have let go of what
		// it named before.
		if released := releasedRouteGenerations(previous, route.CommitGenerationID, route.DirtyGenerationID); len(released) > 0 {
			noteGenerationReferencesReleased(GenerationReferenceRelease{Released: released})
		}
	}
	return err
}

// GetCheckoutRoute returns one checkout's route.
func (c *Catalog) GetCheckoutRoute(ctx context.Context, checkoutID string) (CheckoutRoute, bool, error) {
	if err := ctx.Err(); err != nil {
		return CheckoutRoute{}, false, err
	}
	cached, epoch, hit := c.store.catalogRouteCache.get(c.store, checkoutID)
	if hit {
		return cached.route, cached.present, nil
	}
	route := CheckoutRoute{CheckoutID: checkoutID}
	var (
		commitGen, dirtyGen sql.NullInt64
		state               string
	)
	err := c.store.catalogReadDB().QueryRowContext(ctx, `
SELECT graph_id, commit_generation_id, dirty_generation_id, route_epoch, state
  FROM checkout_routes WHERE checkout_id = ?`, checkoutID).Scan(
		&route.GraphID, &commitGen, &dirtyGen, &route.RouteEpoch, &state)
	if err == sql.ErrNoRows {
		c.store.catalogRouteCache.put(c.store, checkoutID, epoch, catalogRouteResult{})
		return CheckoutRoute{}, false, nil
	}
	if err != nil {
		return CheckoutRoute{}, false, err
	}
	route.CommitGenerationID = commitGen.Int64
	route.DirtyGenerationID = dirtyGen.Int64
	route.State = RouteState(state)
	c.store.catalogRouteCache.put(c.store, checkoutID, epoch, catalogRouteResult{route: route, present: true})
	return route, true, nil
}

// checkoutRouteLookupBatchSize stays below SQLite's host-parameter ceiling and
// bounds both the generated statement and the rows one read can materialize.
const checkoutRouteLookupBatchSize = 512

type checkoutRouteBatchReader func(context.Context, []string) (map[string]CheckoutRoute, error)

// GetCheckoutRoutes returns the existing routes among checkoutIDs, keyed by
// checkout id. Missing and empty ids are omitted. Input is de-duplicated before
// the read and large requests are split into bounded batches.
func (c *Catalog) GetCheckoutRoutes(ctx context.Context, checkoutIDs []string) (map[string]CheckoutRoute, error) {
	return getCheckoutRoutesBatched(ctx, checkoutIDs, c.getCheckoutRouteBatch)
}

func getCheckoutRoutesBatched(
	ctx context.Context,
	checkoutIDs []string,
	readBatch checkoutRouteBatchReader,
) (map[string]CheckoutRoute, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unique := make([]string, 0, len(checkoutIDs))
	seen := make(map[string]struct{}, len(checkoutIDs))
	for _, checkoutID := range checkoutIDs {
		if checkoutID == "" {
			continue
		}
		if _, duplicate := seen[checkoutID]; duplicate {
			continue
		}
		seen[checkoutID] = struct{}{}
		unique = append(unique, checkoutID)
	}
	routes := make(map[string]CheckoutRoute)
	for first := 0; first < len(unique); first += checkoutRouteLookupBatchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		last := min(first+checkoutRouteLookupBatchSize, len(unique))
		batch, err := readBatch(ctx, unique[first:last])
		if err != nil {
			return nil, err
		}
		for checkoutID, route := range batch {
			routes[checkoutID] = route
		}
	}
	return routes, nil
}

func (c *Catalog) getCheckoutRouteBatch(ctx context.Context, checkoutIDs []string) (map[string]CheckoutRoute, error) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(checkoutIDs)), ",")
	args := make([]any, len(checkoutIDs))
	for i, checkoutID := range checkoutIDs {
		args[i] = checkoutID
	}
	rows, err := c.store.db.QueryContext(ctx, `
SELECT checkout_id, graph_id, commit_generation_id, dirty_generation_id, route_epoch, state
  FROM checkout_routes WHERE checkout_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	routes := make(map[string]CheckoutRoute)
	for rows.Next() {
		var (
			route               CheckoutRoute
			commitGen, dirtyGen sql.NullInt64
			state               string
		)
		if err := rows.Scan(
			&route.CheckoutID, &route.GraphID, &commitGen, &dirtyGen, &route.RouteEpoch, &state,
		); err != nil {
			return nil, err
		}
		route.CommitGenerationID = commitGen.Int64
		route.DirtyGenerationID = dirtyGen.Int64
		route.State = RouteState(state)
		routes[route.CheckoutID] = route
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return routes, nil
}

// DeleteCheckoutRoute withdraws a checkout's route. The route row is the one
// child of a checkout that does not cascade, so removing it is what unblocks
// DeleteCheckout.
func (c *Catalog) DeleteCheckoutRoute(ctx context.Context, checkoutID string) error {
	if err := requireCatalogID("checkout_id", checkoutID); err != nil {
		return err
	}
	err := c.deleteOne(ctx, fmt.Sprintf("route for checkout %s", checkoutID),
		`DELETE FROM checkout_routes WHERE checkout_id = ?`, checkoutID)
	if err == nil {
		noteAnyGenerationReferenceReleased()
	}
	return err
}

// FlipCheckoutRoute repoints a route and bumps its epoch in one guarded
// statement. A flip carrying a stale epoch changes nothing and reports
// ErrCatalogStaleGuard, so two reconcilers cannot interleave halves of two
// different routes.
func (c *Catalog) FlipCheckoutRoute(ctx context.Context, req FlipCheckoutRouteRequest) error {
	if err := requireCatalogID("checkout_id", req.CheckoutID); err != nil {
		return err
	}
	if err := requireCatalogID("graph_id", req.GraphID); err != nil {
		return err
	}
	if err := requireCatalogValue("state", req.State, routeStates); err != nil {
		return err
	}
	var previous []int64
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateDedicatedGraphAdmissionTx(ctx, tx, req.GraphID); err != nil {
			return err
		}
		var err error
		if previous, err = routeGenerationsTx(ctx, tx, req.CheckoutID); err != nil {
			return err
		}
		err = execGuardedTx(ctx, tx, fmt.Sprintf("route for checkout %s at epoch %d", req.CheckoutID, req.ExpectedRouteEpoch), `
UPDATE checkout_routes
   SET graph_id = ?, commit_generation_id = ?, dirty_generation_id = ?,
       route_epoch = route_epoch + 1, state = ?
 WHERE checkout_id = ? AND route_epoch = ?`,
			req.GraphID, catalogNullInt(req.CommitGenerationID), catalogNullInt(req.DirtyGenerationID),
			string(req.State), req.CheckoutID, req.ExpectedRouteEpoch)
		if err != nil {
			return err
		}
		if err := validateViewGenerationAdmissionTx(ctx, tx, req.CommitGenerationID); err != nil {
			return err
		}
		if req.DirtyGenerationID != req.CommitGenerationID {
			return validateViewGenerationAdmissionTx(ctx, tx, req.DirtyGenerationID)
		}
		return nil
	})
	if err == nil {
		// Whatever the route named before and no longer names lost a
		// reference: a commit layer another checkout's route held, say.
		if released := releasedRouteGenerations(previous, req.CommitGenerationID, req.DirtyGenerationID); len(released) > 0 {
			noteGenerationReferencesReleased(GenerationReferenceRelease{Released: released})
		}
	}
	return err
}

// flipRouteSlotSQL is one guarded statement per slot. Naming a single column
// leaves the other slot's pointer exactly as it was without reading it first,
// so a flip of the dirty generation can never revert a commit generation a
// concurrent flip installed.
var flipRouteSlotSQL = map[RouteSlot]string{
	RouteSlotCommit: `
UPDATE checkout_routes
   SET commit_generation_id = ?, route_epoch = route_epoch + 1, state = ?
 WHERE checkout_id = ? AND route_epoch = ?`,
	RouteSlotDirty: `
UPDATE checkout_routes
   SET dirty_generation_id = ?, route_epoch = route_epoch + 1, state = ?
 WHERE checkout_id = ? AND route_epoch = ?`,
}

// FlipCheckoutRouteSlot repoints one of a route's two generation pointers and
// bumps its epoch, leaving the other pointer untouched. A generation id of 0
// clears the slot. Like FlipCheckoutRoute, a stale epoch changes nothing and
// reports ErrCatalogStaleGuard.
func (c *Catalog) FlipCheckoutRouteSlot(ctx context.Context, req FlipCheckoutRouteSlotRequest) error {
	if err := requireCatalogID("checkout_id", req.CheckoutID); err != nil {
		return err
	}
	if err := requireCatalogValue("slot", req.Slot, routeSlots); err != nil {
		return err
	}
	if err := requireCatalogValue("state", req.State, routeStates); err != nil {
		return err
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateRouteGraphAdmissionTx(ctx, tx, req.CheckoutID); err != nil {
			return err
		}
		err := execGuardedTx(ctx, tx,
			fmt.Sprintf("%s slot of route for checkout %s at epoch %d", req.Slot, req.CheckoutID, req.ExpectedRouteEpoch),
			flipRouteSlotSQL[req.Slot],
			catalogNullInt(req.GenerationID), string(req.State), req.CheckoutID, req.ExpectedRouteEpoch)
		if err != nil {
			return err
		}
		return validateViewGenerationAdmissionTx(ctx, tx, req.GenerationID)
	})
}

// --- ref views ----------------------------------------------------------

const refViewColumns = `graph_id, selector_kind, selector_value, desired_ref, desired_commit,
	desired_tree, active_generation_id, active_ref, active_commit, active_tree,
	enrichment_profile, desired_build_fingerprint, active_build_fingerprint, route_epoch,
	state, exact_view, last_resolved, last_selected, last_error`

// insertRefViewSQL is the row insert both writers share: the upsert below adds
// its conflict clause to it, and GetOrCreateRefView uses it as it stands.
const insertRefViewSQL = `
INSERT INTO ref_views (ref_view_id, ` + refViewColumns + `)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// refViewInsertArgs renders a view in insertRefViewSQL's parameter order.
func refViewInsertArgs(view RefView) []any {
	return []any{
		view.RefViewID, view.GraphID, view.SelectorKind, view.SelectorValue,
		view.DesiredRef, view.DesiredCommit, view.DesiredTree,
		catalogNullInt(view.ActiveGenerationID), catalogNullString(view.ActiveRef),
		catalogNullString(view.ActiveCommit), catalogNullString(view.ActiveTree),
		view.EnrichmentProfile, view.DesiredBuildFingerprint,
		catalogNullString(view.ActiveBuildFingerprint), view.RouteEpoch,
		string(view.State), catalogBoolInt(view.ExactView),
		view.LastResolved, view.LastSelected, view.LastError,
	}
}

// UpsertRefView writes one ref-view row. The UNIQUE selector key means a
// second row for the same (graph, selector, profile) is a constraint failure,
// not a duplicate view.
func (c *Catalog) UpsertRefView(ctx context.Context, view RefView) error {
	if err := view.validate(); err != nil {
		return err
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateDedicatedGraphAdmissionTx(ctx, tx, view.GraphID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, insertRefViewSQL+`
ON CONFLICT(ref_view_id) DO UPDATE SET
  graph_id                  = excluded.graph_id,
  selector_kind             = excluded.selector_kind,
  selector_value            = excluded.selector_value,
  desired_ref               = excluded.desired_ref,
  desired_commit            = excluded.desired_commit,
  desired_tree              = excluded.desired_tree,
  active_generation_id      = excluded.active_generation_id,
  active_ref                = excluded.active_ref,
  active_commit             = excluded.active_commit,
  active_tree               = excluded.active_tree,
  enrichment_profile        = excluded.enrichment_profile,
  desired_build_fingerprint = excluded.desired_build_fingerprint,
  active_build_fingerprint  = excluded.active_build_fingerprint,
  route_epoch               = excluded.route_epoch,
  state                     = excluded.state,
  exact_view                = excluded.exact_view,
  last_resolved             = excluded.last_resolved,
  last_selected             = excluded.last_selected,
  last_error                = excluded.last_error`,
			refViewInsertArgs(view)...)
		if err != nil {
			return err
		}
		return validateViewGenerationAdmissionTx(ctx, tx, view.ActiveGenerationID)
	})
}

// GetOrCreateRefView returns the stored row for a view, creating it from the
// argument when the selector has never been asked for before.
//
// It is not UpsertRefView with a read after it: two selections of the same
// view race, and an upsert would let the second one reset a row the first has
// already advanced — its desire, its epoch, or the generation it is serving.
// The insert declines the conflict instead, so an existing row is read back
// exactly as it stands.
func (c *Catalog) GetOrCreateRefView(ctx context.Context, view RefView) (RefView, error) {
	if err := view.validate(); err != nil {
		return RefView{}, err
	}
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateDedicatedGraphAdmissionTx(ctx, tx, view.GraphID); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, insertRefViewSQL+` ON CONFLICT DO NOTHING`, refViewInsertArgs(view)...)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted == 0 {
			return nil
		}
		return validateViewGenerationAdmissionTx(ctx, tx, view.ActiveGenerationID)
	})
	if err != nil {
		return RefView{}, err
	}
	stored, found, err := c.GetRefView(ctx, view.RefViewID)
	if err != nil {
		return RefView{}, err
	}
	if !found {
		// The insert was declined and the id is not there, so another row
		// already owns this selector under a different id. That is a caller
		// minting ids two ways for one view, not a race.
		return RefView{}, fmt.Errorf("%w: selector %s=%s in graph %s is held by another ref view",
			ErrCatalogInvalidValue, view.SelectorKind, view.SelectorValue, view.GraphID)
	}
	return stored, nil
}

// UpdateRefViewDesire stamps what a selection resolved the view's selector to.
//
// The epoch arithmetic is the whole point: route_epoch moves only when the
// tree or the fingerprint changed. Two concurrent selections that resolve to
// the same state write the same values and leave the epoch alone, so neither
// invalidates a build the other captured; a selection that re-targets the view
// bumps it, and every build captured under the old epoch loses its adoption.
func (c *Catalog) UpdateRefViewDesire(ctx context.Context, req UpdateRefViewDesireRequest) error {
	if err := requireCatalogID("ref_view_id", req.RefViewID); err != nil {
		return err
	}
	if err := requireCatalogValue("state", req.State, refViewStates); err != nil {
		return err
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateRefGraphAdmissionTx(ctx, tx, req.RefViewID); err != nil {
			return err
		}
		return execGuardedTx(ctx, tx, fmt.Sprintf("ref view %s", req.RefViewID), `
UPDATE ref_views
   SET desired_ref = ?, desired_commit = ?, desired_tree = ?,
       desired_build_fingerprint = ?, state = ?,
       last_resolved = ?, last_selected = ?, last_error = '',
       route_epoch = route_epoch +
           (CASE WHEN desired_tree = ? AND desired_build_fingerprint = ? THEN 0 ELSE 1 END)
 WHERE ref_view_id = ?`,
			req.DesiredRef, req.DesiredCommit, req.DesiredTree,
			req.DesiredBuildFingerprint, string(req.State),
			req.LastResolved, req.LastSelected,
			req.DesiredTree, req.DesiredBuildFingerprint, req.RefViewID)
	})
}

const refViewAdmissionSQL = `
SELECT COALESCE(r.active_generation_id, 0), closing.graph_id,
       EXISTS(SELECT 1 FROM view_generations v
               WHERE v.generation_id = ? AND v.graph_id = r.graph_id AND v.state = ?)
  FROM ref_views r
  LEFT JOIN dedicated_graphs closing ON closing.graph_id = r.graph_id AND closing.state = ?
 WHERE r.ref_view_id = ?`

const adoptRefViewSQL = `
UPDATE ref_views
   SET active_generation_id = ?, active_ref = ?, active_commit = ?, active_tree = ?,
       active_build_fingerprint = ?, state = ?, exact_view = ?,
       last_resolved = ?, last_selected = ?, last_error = '',
       route_epoch = route_epoch + 1
 WHERE ref_view_id = ? AND route_epoch = ?
   AND desired_tree = ? AND desired_build_fingerprint = ?`

// AdoptRefViewGeneration points a ref view at a finished build's generation
// and closes the attempt that produced it, in one transaction. It supersedes a
// displaced ref payload only if the move releases its last durable consumer.
//
// The guard is the epoch the build captured plus the tree and fingerprint it
// was built for, so a view that moved while the build ran adopts nothing and
// reports ErrCatalogStaleGuard. The epoch is bumped on success for the same
// reason a route flip bumps it: whatever else was in flight against this view
// has just been overtaken.
//
// A named claim is guarded the same way and in the same transaction: an
// attempt reclaimed as abandoned while its worker was still running has left
// the building state, so its late adoption is refused rather than published
// behind the successor that now owns the slot — and an adoption the view
// refuses leaves the attempt open instead of recording a publish that did not
// happen.
func (c *Catalog) AdoptRefViewGeneration(ctx context.Context, req AdoptRefViewGenerationRequest) (RefViewAdoptionOutcome, error) {
	var outcome RefViewAdoptionOutcome
	if err := requireCatalogID("ref_view_id", req.RefViewID); err != nil {
		return outcome, err
	}
	if req.GenerationID <= 0 {
		return outcome, fmt.Errorf("%w: generation_id %d", ErrCatalogInvalidValue, req.GenerationID)
	}
	if req.BuildID != "" {
		if err := requireCatalogID("build_token", req.BuildToken); err != nil {
			return outcome, err
		}
	}
	var transitioned bool
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		var prevGen int64
		var closing sql.NullString
		var readyInGraph bool
		if err := tx.StmtContext(ctx, c.store.stmtRefViewAdmission).QueryRowContext(ctx,
			req.GenerationID, string(ViewGenerationReady), DedicatedGraphClosing, req.RefViewID,
		).Scan(&prevGen, &closing, &readyInGraph); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: ref view %s", ErrCatalogNotFound, req.RefViewID)
			}
			return err
		}
		if closing.Valid {
			return fmt.Errorf("%w: graph %s", ErrCatalogGraphClosing, closing.String)
		}
		if strings.HasPrefix(req.ExpectedDesiredBuildFingerprint, RefPayloadPrefix) {
			if err := admitRefPayloadTx(ctx, tx, req); err != nil {
				return err
			}
		} else if req.BuildID != "" {
			err := execGuardedTx(ctx, tx, fmt.Sprintf("ref view build %s", req.BuildID), `
UPDATE ref_view_builds SET state = ?, generation_id = ?, last_progress = ?, error = ''
 WHERE build_id = ? AND build_token = ? AND state = ?`,
				string(ViewGenerationReady), req.GenerationID, req.LastProgress,
				req.BuildID, req.BuildToken, string(ViewGenerationBuilding))
			if err != nil {
				return err
			}
		}
		result, err := tx.StmtContext(ctx, c.store.stmtAdoptRefView).ExecContext(ctx,
			req.GenerationID, catalogNullString(req.ActiveRef), catalogNullString(req.ActiveCommit),
			catalogNullString(req.ActiveTree), catalogNullString(req.ActiveBuildFingerprint),
			string(RefViewReady), catalogBoolInt(req.ExactView),
			req.LastResolved, req.LastSelected,
			req.RefViewID, req.ExpectedRouteEpoch,
			req.ExpectedDesiredTree, req.ExpectedDesiredBuildFingerprint)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("%w: ref view %s at epoch %d", ErrCatalogStaleGuard, req.RefViewID, req.ExpectedRouteEpoch)
		}
		// A ready target in the selector's already-admitted graph needs no
		// second graph check. Preserve the general admission rules and stale
		// guard precedence for every other target.
		if !readyInGraph {
			if err := validateViewGenerationAdmissionTx(ctx, tx, req.GenerationID); err != nil {
				return err
			}
		}
		if prevGen > 0 && prevGen != req.GenerationID {
			outcome.DisplacedGenerationID = prevGen
			outcome.DisplacedDisposition, transitioned, err = c.displaceRefViewGenerationTx(
				ctx, tx, prevGen, true, 0)
		}
		return err
	})
	if err != nil {
		return RefViewAdoptionOutcome{}, err
	}
	if outcome.DisplacedGenerationID > 0 {
		noteGenerationReferenceReleased(outcome.DisplacedGenerationID)
		recordRefViewDisplacementOutcome(outcome.DisplacedDisposition, transitioned, true)
	}
	return outcome, nil
}

// TouchRefViewSelection re-stamps the ref and commit a selection observed, and
// the selection clock, leaving the active generation exactly where it is. The
// epoch guard keeps the stamp off a view another actor has just re-targeted;
// it is not bumped, because nothing about what the view serves changed.
func (c *Catalog) TouchRefViewSelection(ctx context.Context, req TouchRefViewSelectionRequest) error {
	if err := requireCatalogID("ref_view_id", req.RefViewID); err != nil {
		return err
	}
	return c.execGuarded(ctx,
		fmt.Sprintf("ref view %s at epoch %d", req.RefViewID, req.ExpectedRouteEpoch), `
UPDATE ref_views
   SET active_ref = ?, active_commit = ?, last_resolved = ?, last_selected = ?
 WHERE ref_view_id = ? AND route_epoch = ?`,
		catalogNullString(req.ActiveRef), catalogNullString(req.ActiveCommit),
		req.LastResolved, req.LastSelected, req.RefViewID, req.ExpectedRouteEpoch)
}

// FailRefView records why a selection could not be served. The active pointer
// is deliberately absent from the statement: a failed resolution or build says
// nothing about the payload the view was already serving.
func (c *Catalog) FailRefView(ctx context.Context, req FailRefViewRequest) error {
	if err := requireCatalogID("ref_view_id", req.RefViewID); err != nil {
		return err
	}
	return c.execGuarded(ctx,
		fmt.Sprintf("ref view %s at epoch %d", req.RefViewID, req.ExpectedRouteEpoch), `
UPDATE ref_views SET state = ?, last_error = ?, last_resolved = ?
 WHERE ref_view_id = ? AND route_epoch = ?`,
		string(RefViewFailed), req.LastError, req.LastResolved,
		req.RefViewID, req.ExpectedRouteEpoch)
}

// scanRefView reads the refViewColumns projection in order.
func scanRefView(scan func(...any) error, view *RefView) error {
	var (
		activeGeneration                                       sql.NullInt64
		activeRef, activeCommit, activeTree, activeFingerprint sql.NullString
		state                                                  string
		exactView                                              int
	)
	if err := scan(
		&view.GraphID, &view.SelectorKind, &view.SelectorValue, &view.DesiredRef,
		&view.DesiredCommit, &view.DesiredTree, &activeGeneration, &activeRef,
		&activeCommit, &activeTree, &view.EnrichmentProfile,
		&view.DesiredBuildFingerprint, &activeFingerprint, &view.RouteEpoch,
		&state, &exactView, &view.LastResolved, &view.LastSelected, &view.LastError); err != nil {
		return err
	}
	view.ActiveGenerationID = activeGeneration.Int64
	view.ActiveRef = activeRef.String
	view.ActiveCommit = activeCommit.String
	view.ActiveTree = activeTree.String
	view.ActiveBuildFingerprint = activeFingerprint.String
	view.State = RefViewState(state)
	view.ExactView = exactView != 0
	return nil
}

// ListRefViews returns every named view rooted in one graph, ordered by view
// id. Retiring a graph has to find its views without knowing their ids, and
// the ref_views UNIQUE selector key makes graph_id the leading column of a
// usable index for the scan.
func (c *Catalog) ListRefViews(ctx context.Context, graphID string) ([]RefView, error) {
	rows, err := c.store.db.QueryContext(ctx,
		`SELECT ref_view_id, `+refViewColumns+` FROM ref_views WHERE graph_id = ? ORDER BY ref_view_id`, graphID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefView
	for rows.Next() {
		var view RefView
		err := scanRefView(func(dest ...any) error {
			return rows.Scan(append([]any{&view.RefViewID}, dest...)...)
		}, &view)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteRefView removes a ref view. Its build attempts go with it through ON
// DELETE CASCADE; the generation it pointed at does not, because the pointer
// is the child side of the reference.
func (c *Catalog) DeleteRefView(ctx context.Context, refViewID string) error {
	if err := requireCatalogID("ref_view_id", refViewID); err != nil {
		return err
	}
	err := c.deleteOne(ctx, fmt.Sprintf("ref view %s", refViewID),
		`DELETE FROM ref_views WHERE ref_view_id = ?`, refViewID)
	if err == nil {
		noteAnyGenerationReferenceReleased()
	}
	return err
}

// GetRefView returns one ref view.
func (c *Catalog) GetRefView(ctx context.Context, refViewID string) (RefView, bool, error) {
	view := RefView{RefViewID: refViewID}
	row := c.store.db.QueryRowContext(ctx,
		`SELECT `+refViewColumns+` FROM ref_views WHERE ref_view_id = ?`, refViewID)
	err := scanRefView(row.Scan, &view)
	if err == sql.ErrNoRows {
		return RefView{}, false, nil
	}
	if err != nil {
		return RefView{}, false, err
	}
	return view, true, nil
}

// --- ref view builds ----------------------------------------------------

const refViewBuildColumns = `ref_view_id, desired_ref, desired_commit, desired_tree,
	base_generation_id, enrichment_profile, build_fingerprint, generation_id,
	captured_route_epoch, state, build_token, created_at, last_progress, error`

// insertRefViewBuildSQL is the row insert both writers share.
const insertRefViewBuildSQL = `
INSERT INTO ref_view_builds (build_id, ` + refViewBuildColumns + `)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// refViewBuildInsertArgs renders a build in insertRefViewBuildSQL's parameter
// order.
//
// base_generation_id is written as a plain integer, zero included: zero is the
// base corpus, which is a concrete layer to build over rather than an absent
// one. Storing it as NULL would put every build over the base corpus outside
// the coalescing index — SQLite compares NULLs as distinct — which is exactly
// the case where two selections of one branch would otherwise race.
func refViewBuildInsertArgs(build RefViewBuild) []any {
	return []any{
		build.BuildID, build.RefViewID, build.DesiredRef, build.DesiredCommit,
		build.DesiredTree, build.BaseGenerationID, build.EnrichmentProfile,
		build.BuildFingerprint, catalogNullInt(build.GenerationID),
		build.CapturedRouteEpoch, string(build.State), build.BuildToken,
		build.CreatedAt, build.LastProgress, build.Error,
	}
}

// UpsertRefViewBuild writes one build attempt. While the row is in the
// building state the partial unique index coalesces requests: a second attempt
// for the same ref view, tree, base and fingerprint fails rather than racing
// the first to produce the same generation twice.
func (c *Catalog) UpsertRefViewBuild(ctx context.Context, build RefViewBuild) error {
	if err := build.validate(); err != nil {
		return err
	}
	return c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateRefBuildUpsertAdmissionTx(ctx, tx, build); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, insertRefViewBuildSQL+`
ON CONFLICT(build_id) DO UPDATE SET
  ref_view_id          = excluded.ref_view_id,
  desired_ref          = excluded.desired_ref,
  desired_commit       = excluded.desired_commit,
  desired_tree         = excluded.desired_tree,
  base_generation_id   = excluded.base_generation_id,
  enrichment_profile   = excluded.enrichment_profile,
  build_fingerprint    = excluded.build_fingerprint,
  generation_id        = excluded.generation_id,
  captured_route_epoch = excluded.captured_route_epoch,
  state                = excluded.state,
  build_token          = excluded.build_token,
  created_at           = excluded.created_at,
  last_progress        = excluded.last_progress,
  error                = excluded.error`,
			refViewBuildInsertArgs(build)...)
		return err
	})
}

// abandonedRefViewBuildError is what a reclaimed attempt records as its cause.
const abandonedRefViewBuildError = "abandoned: the worker holding this claim stopped reporting progress"

// ClaimRefViewBuild starts an attempt or reports its live owner alongside
// ErrRefViewBuildInFlight. A shared payload already serving another selector
// returns Ready with a generation and no claim. The lookup and reservation
// share the writer transaction so a concurrent publication cannot slip between
// them. Legacy keys retain the selector-local partial unique index.
//
// A unique failure that no in-flight row explains is not coalescing: it is a
// caller reusing a build id or a build token, and it comes back unchanged.
//
// abandonedBefore is the liveness cutoff, in unix seconds. A colliding row
// without recent progress or a local payload flight belongs to a dead worker.
// Fail it and take its place in the same transaction, or every later claimant
// would wait for a build nobody is running. Zero disables reclamation.
func (c *Catalog) ClaimRefViewBuild(
	ctx context.Context,
	build RefViewBuild,
	abandonedBefore int64,
) (RefViewBuild, error) {
	if err := build.validate(); err != nil {
		return RefViewBuild{}, err
	}
	if build.State != ViewGenerationBuilding {
		return RefViewBuild{}, fmt.Errorf("%w: state %q, want %q",
			ErrCatalogInvalidValue, build.State, ViewGenerationBuilding)
	}
	var (
		inFlight  RefViewBuild
		coalesced bool
		reclaimed bool
	)
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		if err := validateRefGraphAdmissionTx(ctx, tx, build.RefViewID); err != nil {
			return err
		}
		if build.BaseGenerationID > 0 && strings.HasPrefix(build.BuildFingerprint, RefPayloadPrefix) {
			row := tx.QueryRowContext(ctx, sharedRefBuildSQL, build.DesiredTree, build.BaseGenerationID,
				build.BuildFingerprint, build.RefViewID)
			err := scanRefViewBuild(row.Scan, &inFlight)
			if errors.Is(err, sql.ErrNoRows) {
				id, err := reusableRefPayloadTx(ctx, tx, build)
				if err != nil {
					return err
				}
				if id != 0 {
					build.BuildID, build.BuildToken = "", ""
					build.State, build.GenerationID = ViewGenerationReady, id
					return nil
				}
				_, err = tx.ExecContext(ctx, insertRefViewBuildSQL, refViewBuildInsertArgs(build)...)
				return err
			}
			if err != nil {
				return err
			}
		} else {
			_, err := tx.ExecContext(ctx, insertRefViewBuildSQL, refViewBuildInsertArgs(build)...)
			if err == nil || !isSQLiteUniqueViolation(err) {
				return err
			}
			row := tx.QueryRowContext(ctx, selectorRefBuildSQL,
				build.RefViewID, build.DesiredTree, build.BaseGenerationID, build.BuildFingerprint)
			switch lookupErr := scanRefViewBuild(row.Scan, &inFlight); {
			case errors.Is(lookupErr, sql.ErrNoRows):
				return err
			case lookupErr != nil:
				return lookupErr
			}
		}
		if c.store.refFlights.abandoned(inFlight, abandonedBefore) {
			// Failing the dead attempt releases the index slot it held, so the
			// retry is an ordinary insert. A second reclaimer racing this one
			// collides with the fresh claim instead and coalesces on it.
			if _, failErr := tx.ExecContext(ctx, `
UPDATE ref_view_builds SET state = ?, last_progress = ?, error = ?
 WHERE build_id = ? AND state = ?`,
				string(ViewGenerationFailed), build.LastProgress, abandonedRefViewBuildError,
				inFlight.BuildID, string(ViewGenerationBuilding)); failErr != nil {
				return failErr
			}
			if _, retryErr := tx.ExecContext(ctx, insertRefViewBuildSQL, refViewBuildInsertArgs(build)...); retryErr != nil {
				return retryErr
			}
			reclaimed = true
			return nil
		}
		coalesced = true
		return nil
	})
	if err != nil {
		return RefViewBuild{}, err
	}
	if reclaimed {
		// Counted after the commit, and only here: the caller is handed a
		// plain claim either way, so a claim that took over a dead worker's
		// slot is invisible everywhere else — and it is the signal that a
		// build died holding one.
		viewmetrics.Count(viewmetrics.RefViewSelectionTotal, viewmetrics.RefViewReclaimed)
	}
	if coalesced {
		return inFlight, fmt.Errorf("%w: ref view %s at tree %s",
			ErrRefViewBuildInFlight, build.RefViewID, build.DesiredTree)
	}
	return build, nil
}

// CompleteRefViewBuild takes one attempt out of the building state. The token
// and the building state together are the guard, so an attempt is completed by
// its own worker and completed once; anything else reports ErrCatalogStaleGuard
// and leaves the row alone.
func (c *Catalog) CompleteRefViewBuild(ctx context.Context, req CompleteRefViewBuildRequest) error {
	if err := requireCatalogID("build_id", req.BuildID); err != nil {
		return err
	}
	if err := requireCatalogID("build_token", req.BuildToken); err != nil {
		return err
	}
	if err := requireCatalogValue("state", req.State, viewGenerationStates); err != nil {
		return err
	}
	if req.State == ViewGenerationBuilding {
		return fmt.Errorf("%w: completing a build into state %q", ErrCatalogInvalidValue, req.State)
	}
	return c.execGuarded(ctx, fmt.Sprintf("ref view build %s", req.BuildID), `
UPDATE ref_view_builds SET state = ?, generation_id = ?, last_progress = ?, error = ?
 WHERE build_id = ? AND build_token = ? AND state = ?`,
		string(req.State), catalogNullInt(req.GenerationID), req.LastProgress, req.Error,
		req.BuildID, req.BuildToken, string(ViewGenerationBuilding))
}

// TouchRefViewBuild stamps progress on one attempt that is still running.
//
// Outside a local run, the liveness cutoff reads last_progress to distinguish
// a slow build from a dead one. Only the worker holding the claim stamps it,
// and only while it is still in the building state — re-stamping a
// finished or reclaimed attempt would resurrect a claim the coalescing index
// has already released.
func (c *Catalog) TouchRefViewBuild(ctx context.Context, buildID, buildToken string, lastProgress int64) error {
	if err := requireCatalogID("build_id", buildID); err != nil {
		return err
	}
	if err := requireCatalogID("build_token", buildToken); err != nil {
		return err
	}
	return c.execGuarded(ctx, fmt.Sprintf("ref view build %s", buildID), `
UPDATE ref_view_builds SET last_progress = ?
 WHERE build_id = ? AND build_token = ? AND state = ?`,
		lastProgress, buildID, buildToken, string(ViewGenerationBuilding))
}

// interruptedRefViewBuildError is the cause recorded for work that ended with its
// process.
const interruptedRefViewBuildError = "interrupted: the process that was building this view ended"

// FailInterruptedRefViewBuilds ends every build attempt still recorded as running,
// and every ref view that still says it is being built, and returns the attempts.
//
// It takes all of them, however fresh, so the caller must know that no build runs:
// it is the only process on this store and has not started one yet. last_progress
// stays, as the last sign of life. A view keeps what it serves.
func (c *Catalog) FailInterruptedRefViewBuilds(ctx context.Context) ([]RefViewBuild, error) {
	// The state is written out: the partial index on running builds answers only
	// a constant. Most starts find nothing and write nothing.
	var found bool
	if err := c.store.db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM ref_view_builds WHERE state = 'building')
    OR EXISTS(SELECT 1 FROM ref_views WHERE state = 'building')`).Scan(&found); err != nil || !found {
		return nil, err
	}
	var ended []RefViewBuild
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		ended = nil
		rows, err := tx.QueryContext(ctx, `
UPDATE ref_view_builds SET state = ?, error = ? WHERE state = 'building'
RETURNING build_id, `+refViewBuildColumns,
			string(ViewGenerationFailed), interruptedRefViewBuildError)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var build RefViewBuild
			if err := scanRefViewBuild(rows.Scan, &build); err != nil {
				return err
			}
			ended = append(ended, build)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE ref_views SET state = ?, last_error = ? WHERE state = 'building'`,
			string(RefViewFailed), interruptedRefViewBuildError)
		return err
	})
	if err != nil {
		return nil, err
	}
	return ended, nil
}

// ListRefViewBuilds returns every attempt recorded for one ref view, oldest
// first. A view's build history is otherwise reachable only through a build id
// somebody is still holding, which the process that claimed the attempt stops
// holding the moment it dies.
func (c *Catalog) ListRefViewBuilds(ctx context.Context, refViewID string) ([]RefViewBuild, error) {
	rows, err := c.store.db.QueryContext(ctx,
		`SELECT build_id, `+refViewBuildColumns+` FROM ref_view_builds
		  WHERE ref_view_id = ? ORDER BY created_at, build_id`, refViewID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefViewBuild
	for rows.Next() {
		var build RefViewBuild
		if err := scanRefViewBuild(rows.Scan, &build); err != nil {
			return nil, err
		}
		out = append(out, build)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// isSQLiteUniqueViolation reports whether err is SQLite refusing a write for a
// uniqueness reason. The two extended codes are the only ones a duplicate row
// can raise; every other constraint failure (a foreign key, a NOT NULL) is a
// different bug and must not be read as coalescing.
func isSQLiteUniqueViolation(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	switch sqliteErr.Code() {
	case sqliteConstraintUnique, sqliteConstraintPrimaryKey:
		return true
	default:
		return false
	}
}

// SQLite extended result codes for a duplicate row.
const (
	sqliteConstraintPrimaryKey = 1555
	sqliteConstraintUnique     = 2067
)

// scanRefViewBuild reads a "build_id, refViewBuildColumns" projection in order.
func scanRefViewBuild(scan func(...any) error, build *RefViewBuild) error {
	var (
		baseGeneration, generation sql.NullInt64
		state                      string
	)
	if err := scan(
		&build.BuildID, &build.RefViewID, &build.DesiredRef, &build.DesiredCommit,
		&build.DesiredTree, &baseGeneration, &build.EnrichmentProfile,
		&build.BuildFingerprint, &generation, &build.CapturedRouteEpoch, &state,
		&build.BuildToken, &build.CreatedAt, &build.LastProgress, &build.Error); err != nil {
		return err
	}
	build.BaseGenerationID = baseGeneration.Int64
	build.GenerationID = generation.Int64
	build.State = ViewGenerationState(state)
	return nil
}

// RefViewBuildKey names one coalescing slot: the four columns the partial
// unique index on the in-flight builds is keyed by.
type RefViewBuildKey struct {
	RefViewID        string
	DesiredTree      string
	BaseGenerationID int64
	BuildFingerprint string
}

// InFlightRefViewBuild returns the attempt holding one coalescing slot.
//
// It is the row ClaimRefViewBuild collides with, read instead of collided
// with, and it answers on the read pool. That is the whole of why it exists:
// a claim is an upsert on the writer, and while a build runs the writer is
// saturated by that build's own transactions, so a selection that wants
// nothing but the token to poll must not have to queue behind the build it is
// about to report.
//
// aliveAfter is the liveness cutoff ClaimRefViewBuild would apply. An attempt
// without recent progress or a local flight would be reclaimed, so don't
// hand back its token here either. A cutoff at or below zero disables this
// check, as it does on the claim.
func (c *Catalog) InFlightRefViewBuild(
	ctx context.Context,
	key RefViewBuildKey,
	aliveAfter int64,
) (RefViewBuild, bool, error) {
	var build RefViewBuild
	var row *sql.Row
	if key.BaseGenerationID > 0 && strings.HasPrefix(key.BuildFingerprint, RefPayloadPrefix) {
		row = c.store.db.QueryRowContext(ctx, sharedRefBuildSQL, key.DesiredTree,
			key.BaseGenerationID, key.BuildFingerprint, key.RefViewID)
	} else {
		row = c.store.db.QueryRowContext(ctx, selectorRefBuildSQL, key.RefViewID,
			key.DesiredTree, key.BaseGenerationID, key.BuildFingerprint)
	}
	err := scanRefViewBuild(row.Scan, &build)
	if errors.Is(err, sql.ErrNoRows) {
		return RefViewBuild{}, false, nil
	}
	if err != nil {
		return RefViewBuild{}, false, err
	}
	if c.store.refFlights.abandoned(build, aliveAfter) {
		return build, false, nil
	}
	return build, true, nil
}

// GetRefViewBuild returns one build attempt.
func (c *Catalog) GetRefViewBuild(ctx context.Context, buildID string) (RefViewBuild, bool, error) {
	var build RefViewBuild
	row := c.store.db.QueryRowContext(ctx,
		`SELECT build_id, `+refViewBuildColumns+` FROM ref_view_builds WHERE build_id = ?`, buildID)
	err := scanRefViewBuild(row.Scan, &build)
	if errors.Is(err, sql.ErrNoRows) {
		return RefViewBuild{}, false, nil
	}
	if err != nil {
		return RefViewBuild{}, false, err
	}
	return build, true, nil
}

// --- cleanup journal ----------------------------------------------------

// UpsertCleanupEntry writes one deferred-deletion record. The journal has no
// foreign keys, so an entry outlives the rows it names.
func (c *Catalog) UpsertCleanupEntry(ctx context.Context, entry CleanupEntry) error {
	if err := entry.validate(); err != nil {
		return err
	}
	_, err := c.exec(ctx, `
INSERT INTO cleanup_journal
  (cleanup_id, opaque_target_ids, reason, phase, grace_deadline, primary_epoch, last_progress, last_error)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(cleanup_id) DO UPDATE SET
  opaque_target_ids = excluded.opaque_target_ids,
  reason            = excluded.reason,
  phase             = excluded.phase,
  grace_deadline    = excluded.grace_deadline,
  primary_epoch     = excluded.primary_epoch,
  last_progress     = excluded.last_progress,
  last_error        = excluded.last_error`,
		entry.CleanupID, entry.OpaqueTargetIDs, entry.Reason, string(entry.Phase),
		entry.GraceDeadline, entry.PrimaryEpoch, entry.LastProgress, entry.LastError)
	return err
}

// GetCleanupEntry returns one deferred-deletion record.
func (c *Catalog) GetCleanupEntry(ctx context.Context, cleanupID string) (CleanupEntry, bool, error) {
	entry := CleanupEntry{CleanupID: cleanupID}
	var phase string
	err := c.store.db.QueryRowContext(ctx, `
SELECT opaque_target_ids, reason, phase, grace_deadline, primary_epoch, last_progress, last_error
  FROM cleanup_journal WHERE cleanup_id = ?`, cleanupID).Scan(
		&entry.OpaqueTargetIDs, &entry.Reason, &phase, &entry.GraceDeadline,
		&entry.PrimaryEpoch, &entry.LastProgress, &entry.LastError)
	if err == sql.ErrNoRows {
		return CleanupEntry{}, false, nil
	}
	if err != nil {
		return CleanupEntry{}, false, err
	}
	entry.Phase = CleanupPhase(phase)
	return entry, true, nil
}

// ListCleanupEntries returns the whole journal, ordered by cleanup id. It is
// the recovery read: after a restart nobody knows which deletions were left
// half-done, so the resume pass enumerates the journal rather than addressing
// entries it would have to remember the ids of.
func (c *Catalog) ListCleanupEntries(ctx context.Context) ([]CleanupEntry, error) {
	rows, err := c.store.db.QueryContext(ctx, `
SELECT cleanup_id, opaque_target_ids, reason, phase, grace_deadline, primary_epoch,
       last_progress, last_error
  FROM cleanup_journal ORDER BY cleanup_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CleanupEntry
	for rows.Next() {
		var (
			entry CleanupEntry
			phase string
		)
		if err := rows.Scan(&entry.CleanupID, &entry.OpaqueTargetIDs, &entry.Reason, &phase,
			&entry.GraceDeadline, &entry.PrimaryEpoch, &entry.LastProgress, &entry.LastError); err != nil {
			return nil, err
		}
		entry.Phase = CleanupPhase(phase)
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteCleanupEntry removes one journal row. A cleanup deletes its own entry
// last, so the entry's absence is the record that the work finished.
func (c *Catalog) DeleteCleanupEntry(ctx context.Context, cleanupID string) error {
	if err := requireCatalogID("cleanup_id", cleanupID); err != nil {
		return err
	}
	return c.deleteOne(ctx, fmt.Sprintf("cleanup entry %s", cleanupID),
		`DELETE FROM cleanup_journal WHERE cleanup_id = ?`, cleanupID)
}
