// Package reconcile is the checkout lifecycle core.
//
// It answers one question repeatedly: given what git and the filesystem say
// about a checkout family right now, and what the catalog remembers about it,
// what should the catalog say next? The answer is deliberately conservative.
// Anything the daemon cannot positively prove is treated as a checkout that is
// temporarily unreachable, never as one that is gone, because the two look
// identical from a single failed stat and only one of them is recoverable.
//
// Three ideas carry the whole package:
//
//   - Identity is (family_id, admin_name). A path that goes away and comes
//     back is the same checkout as long as git administers it under the same
//     name, so its id and incarnation survive the outage.
//   - Availability and removal are separate clocks. Being unreachable for an
//     hour does not bring a checkout any closer to being forgotten; only
//     evidence of removal starts the removal clock, and it starts from zero.
//   - Deletion happens through journalled sagas, never inline. Every phase is
//     idempotent and its position is durable, so a crash resumes instead of
//     re-running side effects or leaving half-deleted rows.
//
// Everything here is catalog-level. Building routes and layers, promoting a
// checkout to its own graph, watching the filesystem and wiring any of this
// into the daemon are other packages' work.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"
	"uuid"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// ErrInvalidConfig reports a Reconciler that cannot be built: a missing
// dependency, or a grace window that is not a positive duration.
var ErrInvalidConfig = errors.New("reconcile: invalid configuration")

// Config holds the two grace windows the lifecycle waits out.
type Config struct {
	// AvailabilityGrace is how long an unreachable checkout keeps its served
	// layers before they are purged. It absorbs a laptop sleeping, a network
	// mount flapping, or a volume being remounted.
	AvailabilityGrace time.Duration
	// RemovalGrace is how long an evidenced removal waits before the checkout
	// is forgotten. It absorbs the window in which someone deletes a worktree
	// and immediately recreates it.
	RemovalGrace time.Duration
}

// Default returns the shipped grace windows.
func Default() Config {
	return Config{
		AvailabilityGrace: 30 * time.Second,
		RemovalGrace:      30 * time.Second,
	}
}

// Validate rejects a config the lifecycle cannot run on. A zero or negative
// window is refused rather than silently treated as "expire immediately":
// both clocks exist to stop a transient observation from destroying state, and
// a window of zero would delete on the first bad stat.
func (c Config) Validate() error {
	if c.AvailabilityGrace <= 0 {
		return fmt.Errorf("%w: availability grace must be positive, got %s", ErrInvalidConfig, c.AvailabilityGrace)
	}
	if c.RemovalGrace <= 0 {
		return fmt.Errorf("%w: removal grace must be positive, got %s", ErrInvalidConfig, c.RemovalGrace)
	}
	return nil
}

// CleanupHooks is the work a cleanup saga has to do outside the catalog.
//
// The catalog knows which rows describe a checkout; it does not know where its
// built layers live or what holds a graph open. Those belong to the layer and
// graph owners, so the sagas call out at the two phases that need them and
// stay ignorant of the rest.
//
// Both methods must be idempotent. A saga resumes from its last durable phase,
// which can re-enter the phase that was already running when the process died.
type CleanupHooks interface {
	// PurgeCheckoutLayers drops everything built for one incarnation of a
	// checkout. It is called when an unreachable checkout's availability
	// grace expires, and again as a phase of forgetting it.
	PurgeCheckoutLayers(ctx context.Context, checkoutID, incarnation string) error
	// ReleaseGraph gives up whatever holds a dedicated graph open, so its
	// catalog row can be deleted. Hooks that can defer a release, because a
	// reader still holds the graph and they resume the saga once it drains,
	// also implement CleanupDeferred(error) bool to tell that error apart from
	// a failure.
	ReleaseGraph(ctx context.Context, graphID, cause string) error
}

// InventoryFunc enumerates a checkout family. It has gitstate.Inventory's
// signature so the real reader is the zero-configuration default.
type InventoryFunc func(ctx context.Context, dir string) (*gitstate.FamilyInventory, error)

// PathSamplerFunc samples filesystem evidence about one checkout root, with
// gitstate.SamplePathEvidence's signature.
type PathSamplerFunc func(root string) gitstate.PathEvidence

// HEADSamplerFunc samples what HEAD points at in one working tree, with
// gitstate.SampleHEAD's signature.
type HEADSamplerFunc func(ctx context.Context, dir string) (gitstate.HEADState, error)

// LinkVerifierFunc checks that a folder is the linked worktree of one
// administrative directory, with gitstate.VerifyWorktreeLink's signature.
type LinkVerifierFunc func(root, adminDir string) error

// Option overrides a Reconciler dependency.
type Option func(*Reconciler)

// WithClock replaces the clock. Every timestamp and deadline a pass writes
// comes from it, so a test can put the lifecycle anywhere in time.
func WithClock(now func() time.Time) Option {
	return func(r *Reconciler) {
		if now != nil {
			r.now = now
		}
	}
}

// WithInventory replaces the family enumerator, so a test can drive an exact
// set of records — including ones no real git would produce twice in a row.
func WithInventory(fn InventoryFunc) Option {
	return func(r *Reconciler) {
		if fn != nil {
			r.inventory = fn
		}
	}
}

// WithPathSampler replaces the filesystem sampler.
func WithPathSampler(fn PathSamplerFunc) Option {
	return func(r *Reconciler) {
		if fn != nil {
			r.samplePath = fn
		}
	}
}

// WithHEADSampler replaces the HEAD sampler. It decides HEAD in both modes:
// a live sample of the working copy, and the from-listing sample a partial
// inventory uses.
func WithHEADSampler(fn HEADSamplerFunc) Option {
	return func(r *Reconciler) {
		if fn != nil {
			r.sampleHEAD = fn
			r.sampleListedHEAD = func(ctx context.Context, dir string, _ gitstate.WorktreeRecord) (gitstate.HEADState, error) {
				return fn(ctx, dir)
			}
		}
	}
}

// WithLinkVerifier replaces the check that a listed folder belongs to its
// worktree entry, so a test can drive records without folders on disk.
func WithLinkVerifier(fn LinkVerifierFunc) Option {
	return func(r *Reconciler) {
		if fn != nil {
			r.verifyLink = fn
		}
	}
}

// WithRootRefusal installs the rule for folders that are too broad to serve as
// a discovered worktree. It returns the reason, or "" for a folder that may be
// served.
func WithRootRefusal(fn func(root string) string) Option {
	return func(r *Reconciler) {
		if fn != nil {
			r.refuseRoot = fn
		}
	}
}

// WithLogger installs the logger the pass records its classifications on. A
// nil logger — the default — silences them; nothing about a decision depends
// on it.
func WithLogger(logger *zap.Logger) Option {
	return func(r *Reconciler) {
		if logger != nil {
			r.logger = logger
		}
	}
}

// Reconciler drives the checkout lifecycle against one catalog.
//
// It holds no state of its own: everything durable lives in catalog rows, so
// two Reconcilers over the same store are two actors racing through the same
// incarnation guards rather than two divergent caches.
type Reconciler struct {
	catalog *store_sqlite.Catalog
	hooks   CleanupHooks
	cfg     Config

	now        func() time.Time
	inventory  InventoryFunc
	samplePath PathSamplerFunc
	sampleHEAD HEADSamplerFunc
	verifyLink LinkVerifierFunc
	refuseRoot func(root string) string
	// sampleListedHEAD pairs a listed record's commit with its tree.
	sampleListedHEAD func(ctx context.Context, dir string, record gitstate.WorktreeRecord) (gitstate.HEADState, error)
	logger           *zap.Logger
}

// New builds a Reconciler over a catalog handle.
func New(catalog *store_sqlite.Catalog, hooks CleanupHooks, cfg Config, opts ...Option) (*Reconciler, error) {
	if catalog == nil {
		return nil, fmt.Errorf("%w: nil catalog", ErrInvalidConfig)
	}
	if hooks == nil {
		return nil, fmt.Errorf("%w: nil cleanup hooks", ErrInvalidConfig)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	r := &Reconciler{
		catalog:    catalog,
		hooks:      hooks,
		cfg:        cfg,
		now:        time.Now,
		inventory:  gitstate.Inventory,
		samplePath: gitstate.SamplePathEvidence,
		sampleHEAD: gitstate.SampleHEAD,
		verifyLink: gitstate.VerifyWorktreeLink,
		refuseRoot: func(string) string { return "" },
		logger:     zap.NewNop(),

		sampleListedHEAD: gitstate.SampleListedHEAD,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r, nil
}

// familyPass is one ReconcileFamily call's shared context. The clock is read
// once for the whole pass so every deadline it writes is measured from the
// same instant — two checkouts reconciled together get the same "now", not
// two microseconds apart.
type familyPass struct {
	family         store_sqlite.RepositoryFamily
	inventory      *gitstate.FamilyInventory
	inventoryErr   error
	primaryGraphID string
	now            time.Time
	beforeAllocate func() error
	commonFresh    PathEvidence
}

// ReconcileFamily brings one family's catalog rows in line with what git and
// the filesystem say right now.
//
// probeDir is any directory inside the family; the inventory is taken from it
// and then validated against the family's recorded common-dir identity, so an
// inventory of some other repository can never be read as this family's.
//
// Only automatic checkouts may expire through a pass. An intended checkout
// keeps its identity and configuration when its layers become unavailable;
// removing tracking configuration requires an authorized cleanup cause.
func (r *Reconciler) ReconcileFamily(ctx context.Context, familyID, probeDir string) (FamilyReport, error) {
	return r.ReconcileFamilyCandidates(ctx, familyID, probeDir)
}

// ReconcileFamilyCandidates tries ordered probes without letting one damaged
// checkout stand in for the availability of every checkout in its family.
func (r *Reconciler) ReconcileFamilyCandidates(ctx context.Context, familyID string, probeDirs ...string) (FamilyReport, error) {
	family, ok, err := r.catalog.GetRepositoryFamily(ctx, familyID)
	if err != nil {
		return FamilyReport{}, err
	}
	if !ok {
		return FamilyReport{}, fmt.Errorf("%w: family %s", store_sqlite.ErrCatalogNotFound, familyID)
	}

	started := time.Now()
	var inv *gitstate.FamilyInventory
	invErr := gitstate.ErrInventoryUnavailable
	for _, probeDir := range probeDirs {
		if ctx.Err() != nil {
			invErr = ctx.Err()
			break
		}
		inv, invErr = r.inventory(ctx, probeDir)
		if err := refusePartialInventory(inv); err != nil {
			// A partial inventory annotates one record; every other one would
			// read as removed. Refuse the pass before it reads or writes any
			// checkout, so no LastSeen, clock or evidence row moves.
			return FamilyReport{}, err
		}
		invErr = ValidateInventory(inv, invErr, family.CommonDirIdentity)
		if invErr == nil {
			break
		}
	}
	elapsed := time.Since(started)
	pass := &familyPass{
		family:       family,
		inventory:    inv,
		inventoryErr: ValidateInventory(inv, invErr, family.CommonDirIdentity),
		now:          r.now(),
		commonFresh:  SampledPathEvidence(r.samplePath(family.CommonDirIdentity)),
	}
	// The inventory is the pass's one unbounded cost — a git plumbing call
	// against a directory that may be on a sleeping volume — so it is timed
	// separately from everything the pass then decides.
	inventoryOutcome := viewmetrics.OutcomeOK
	if pass.inventoryErr != nil {
		inventoryOutcome = viewmetrics.OutcomeError
	}
	viewmetrics.Observe(viewmetrics.FamilyInventorySeconds, elapsed, inventoryOutcome)

	report := FamilyReport{
		FamilyID:        familyID,
		CommonDir:       family.CommonDirIdentity,
		InventoryUsable: pass.inventoryErr == nil,
	}

	// A record with no administrative name cannot be keyed to an identity at
	// all, so it is left out of the match index and observed on its own below.
	records := map[string]*gitstate.WorktreeRecord{}
	if pass.inventoryErr == nil {
		for i := range inv.Records {
			record := &inv.Records[i]
			if record.AdminName != "" {
				records[record.AdminName] = record
			}
		}
	}

	known, err := r.catalog.ListCheckouts(ctx, familyID)
	if err != nil {
		return FamilyReport{}, err
	}
	matched := map[string]bool{}
	for _, existing := range known {
		matched[existing.AdminName] = true
		entry, err := r.reconcileKnown(ctx, pass, existing, records[existing.AdminName])
		if err != nil {
			return report, err
		}
		report.Checkouts = append(report.Checkouts, entry)
	}

	// Read after the known checkouts, since retiring one of them may have
	// retired the primary.
	pass.primaryGraphID, err = r.servingPrimary(ctx, familyID)
	if err != nil {
		return report, err
	}
	report.PrimaryGraphID = pass.primaryGraphID
	if pass.primaryGraphID == "" {
		report.Code = graphview.CodeNoPrimary
	}

	if pass.inventoryErr == nil {
		for i := range inv.Records {
			record := &inv.Records[i]
			if record.AdminName != "" && matched[record.AdminName] {
				continue
			}
			entry, err := r.observeNew(ctx, pass, record)
			if err != nil {
				return report, err
			}
			report.Checkouts = append(report.Checkouts, entry)
		}
	}
	return report, nil
}

// reconcileKnown advances one identity the catalog already holds.
func (r *Reconciler) reconcileKnown(
	ctx context.Context,
	pass *familyPass,
	existing store_sqlite.Checkout,
	record *gitstate.WorktreeRecord,
) (CheckoutReport, error) {
	// This is the one writer of LastSeen and both absence clocks; it must
	// never act on a partial inventory, whoever built the pass.
	if err := refusePartialInventory(pass.inventory); err != nil {
		return CheckoutReport{}, err
	}
	root := existing.RootPath
	if record != nil {
		root = record.Path
	}

	storedRow, _, err := r.catalog.GetCheckoutPathEvidence(ctx, existing.CheckoutID)
	if err != nil {
		return CheckoutReport{}, err
	}
	fresh := SampledPathEvidence(r.samplePath(root))
	class := Classify(pass.inventoryErr, record, StoredPathEvidence(storedRow), fresh)
	if pass.inventoryErr != nil && pass.commonFresh.RootMissing && pass.commonFresh.ancestorVolumeUsable() && storedRow.CommonDirVolumeKind == pass.commonFresh.AncestorVolumeKind && storedRow.CommonDirVolumeToken != "" && storedRow.CommonDirVolumeToken == pass.commonFresh.AncestorVolumeToken {
		class = Classification{Disposition: DispositionRemoved, Evidence: EvidencePrunableConfirmed, Detail: "family common directory absent on its still-mounted volume"}
	}
	refusal := ""
	// The user tracks the folder of a dedicated checkout; only another folder
	// under the same entry has to prove itself.
	if class.Disposition == DispositionPresent && (existing.EffectiveMode != store_sqlite.CheckoutModeDedicated ||
		!pathkey.EqualPaths(root, existing.RootPath)) {
		gitDir := existing.GitDir
		if record != nil {
			gitDir = pass.gitDirFor(record)
		}
		if err := r.worktreeRefusal(existing.AdminName, root, gitDir); err != nil {
			refusal = err.Error()
			class = refusedClassification(err)
		}
	}
	r.recordClassification(pass, existing, record, fresh, class)

	entry := CheckoutReport{
		AdminName:      existing.AdminName,
		RootPath:       root,
		Main:           existing.AdminName == gitstate.MainAdminName,
		CheckoutID:     existing.CheckoutID,
		Incarnation:    existing.Incarnation,
		Durable:        true,
		State:          existing.State,
		Classification: class,
		Detail:         refusal,
	}

	// The request starts as a copy of what is stored, so any axis a branch
	// below does not touch is written back unchanged. That is what keeps the
	// removal clock from disturbing the availability clock and vice versa.
	req := observationFrom(existing)
	req.LastSeen = pass.now.Unix()
	observeDiscoveryLag(pass.now, existing.LastSeen)

	switch class.Disposition {
	case DispositionUnknown:
		entry.Action = ActionInventoryUnknown
		req.LastError = class.Code + ": " + class.Detail
	case DispositionPresent:
		if record == nil {
			// A fresh local marker proves this checkout is reachable, not that the
			// failed family inventory is evidence about any other checkout or clock.
			req.State = store_sqlite.CheckoutStateReady
			req.LastError = ""
			entry.Action = ActionReadyConfirmed
			if existing.State != store_sqlite.CheckoutStateReady {
				req.State = store_sqlite.CheckoutStateReconciling
				entry.Action = ActionAvailabilityRecovered
			}
		} else {
			entry.Action = r.applyPresent(ctx, pass, existing, record, &req)
		}
	case DispositionInaccessible:
		action, gone, err := r.applyInaccessible(ctx, pass, existing, &req)
		if err != nil {
			return entry, err
		}
		entry.Action = action
		if action == ActionGuardLost {
			return entry, nil
		}
		if gone {
			entry.State = ""
			recordTransition(existing.State, "", class)
			return entry, nil
		}
	case DispositionRemoved:
		action, gone, err := r.applyRemoved(ctx, pass, existing, class, &req)
		if err != nil {
			return entry, err
		}
		entry.Action = action
		if action == ActionGuardLost {
			// Another actor owns this teardown. Its rows are the ones that
			// count, and the rest of the family still has to be reconciled.
			return entry, nil
		}
		if gone {
			// The rows are gone; there is nothing left to write to.
			entry.State = ""
			recordTransition(existing.State, "", class)
			return entry, nil
		}
	}

	switch entry.Action {
	case ActionAvailabilityGraceStarted, ActionAvailabilityHeld:
		entry.RetryAt = req.AvailabilityDeadline
	case ActionRemovalGraceStarted, ActionRemovalHeld:
		entry.RetryAt = req.RemovalDeadline
	case ActionMarkedUnavailable, ActionPrimaryRetirementRefused:
		entry.RetryAt = pass.now.Add(r.cfg.AvailabilityGrace).Unix()
	}
	if refusal != "" {
		req.LastError = class.Code + ": " + refusal
		if entry.RetryAt == 0 {
			entry.RetryAt = pass.now.Add(r.cfg.AvailabilityGrace).Unix()
		}
	}

	if err := r.catalog.UpdateCheckoutObservation(ctx, req); err != nil {
		if errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
			// Another actor moved this row first. Its write is the one that
			// counts; re-reading and overwriting would undo it.
			entry.Action = ActionGuardLost
			entry.State = existing.State
			return entry, nil
		}
		return entry, err
	}
	entry.State = req.State
	recordTransition(existing.State, req.State, class)

	if class.Disposition == DispositionPresent || pass.inventoryErr == nil {
		row := storedRow
		if class.Disposition == DispositionPresent {
			row = fresh.CatalogRow(existing.CheckoutID, pass.now.Unix(), storedRow.SampleGeneration+1)
		}
		row.CheckoutID = existing.CheckoutID
		row.CommonDirVolumeKind, row.CommonDirVolumeToken = storedRow.CommonDirVolumeKind, storedRow.CommonDirVolumeToken
		if pass.inventoryErr == nil {
			row.CommonDirVolumeKind = pass.commonFresh.RootVolumeKind
			row.CommonDirVolumeToken = pass.commonFresh.RootVolumeToken
		}
		if err := r.catalog.UpsertCheckoutPathEvidence(ctx, row); err != nil {
			return entry, err
		}
	}
	return entry, nil
}

// applyPresent puts a reachable checkout back in the ready state and clears
// both clocks. Clearing the removal clock here is what "the same incarnation
// came back" means: the row was matched by (family, admin name) and its
// incarnation never changed, so whatever the pass thought was removed is the
// very thing that just answered.
//
// The head tree is the one observed fact this pass will not state unless it
// actually learned it. Ref and commit come from the inventory that listed the
// worktree, so the pass has them either way; the tree comes only from a live
// `git` sample of the working copy. Since the committed-base publisher advances
// the same column when it adopts, a pass that wrote "" for a sample it could
// not take would be demolishing a published base identity rather than observing
// one — so an unsampled pass leaves the recorded tree exactly as it found it
// (observationFrom has already seeded it) and the next pass states it.
func (r *Reconciler) applyPresent(
	ctx context.Context,
	pass *familyPass,
	existing store_sqlite.Checkout,
	record *gitstate.WorktreeRecord,
	req *store_sqlite.UpdateCheckoutObservationRequest,
) CheckoutAction {
	req.State = store_sqlite.CheckoutStateReady
	req.LastAccessible = pass.now.Unix()
	req.UnavailableSince = 0
	req.AvailabilityDeadline = 0
	req.RemovalDetectedAt = 0
	req.RemovalDeadline = 0
	req.RemovalEvidence = ""
	req.RootPath = record.Path
	req.GitDir = pass.gitDirFor(record)
	req.Locked = record.Locked
	req.Prunable = record.Prunable
	ref, commit, tree, sampled := r.headFor(ctx, record)
	req.HeadRef, req.HeadCommit = ref, commit
	if sampled {
		req.HeadTree = tree
	}
	req.LastError = ""

	switch {
	case existing.RemovalDetectedAt != 0:
		req.State = store_sqlite.CheckoutStateReconciling
		return ActionRemovalCancelled
	case existing.State != store_sqlite.CheckoutStateReady:
		req.State = store_sqlite.CheckoutStateReconciling
		return ActionAvailabilityRecovered
	}
	return ActionReadyConfirmed
}

// applyInaccessible advances the availability clock without starting a second
// removal grace. Expiry purges an intended checkout's layers and keeps its
// tracking identity; automatic checkouts retain their ordinary retirement.
func (r *Reconciler) applyInaccessible(
	ctx context.Context,
	pass *familyPass,
	existing store_sqlite.Checkout,
	req *store_sqlite.UpdateCheckoutObservationRequest,
) (CheckoutAction, bool, error) {
	now := pass.now.Unix()
	if existing.UnavailableSince == 0 {
		req.State = store_sqlite.CheckoutStateAvailabilityGrace
		req.UnavailableSince = now
		req.AvailabilityDeadline = pass.now.Add(r.cfg.AvailabilityGrace).Unix()
		return ActionAvailabilityGraceStarted, false, nil
	}
	if existing.AvailabilityDeadline == 0 || now < existing.AvailabilityDeadline {
		return ActionAvailabilityHeld, false, nil
	}
	if action, retained, err := r.retainIntended(ctx, pass, existing, req); retained || err != nil {
		return action, false, err
	}
	return r.retireCheckout(context.WithoutCancel(ctx), pass, existing, CauseReconcileAvailability)
}

// applyRemoved advances the removal clock only, and runs the right teardown
// saga once it expires. The bool reports that the checkout's rows are gone, so
// the caller must not try to write to them.
//
// A saga entry point refused by a guard is not a pass failure. It means
// another actor is already acting on this identity — it re-keyed the row, or
// moved the family's primary out from under the epoch this pass read — and
// the rule for a lost guard is to report the loss and leave the winner alone.
func (r *Reconciler) applyRemoved(
	ctx context.Context,
	pass *familyPass,
	existing store_sqlite.Checkout,
	class Classification,
	req *store_sqlite.UpdateCheckoutObservationRequest,
) (CheckoutAction, bool, error) {
	// Removal grace is a serving state as well as a clock: once Git has
	// authoritatively omitted this checkout, new readers must stop pinning its
	// stale route and use the labeled, read-only family fallback immediately.
	req.State = store_sqlite.CheckoutStateRemovalGrace
	now := pass.now.Unix()
	if existing.RemovalDetectedAt == 0 {
		req.RemovalDetectedAt = now
		req.RemovalDeadline = pass.now.Add(r.cfg.RemovalGrace).Unix()
		req.RemovalEvidence = string(class.Evidence)
		return ActionRemovalGraceStarted, false, nil
	}
	if now < existing.RemovalDeadline {
		return ActionRemovalHeld, false, nil
	}

	if action, retained, err := r.retainIntended(ctx, pass, existing, req); retained || err != nil {
		return action, false, err
	}
	return r.retireCheckout(context.WithoutCancel(ctx), pass, existing, CauseReconcileRemoval)
}

// retainIntended expires serving layers without revoking the user's tracking
// intent or deleting its graph/config identity. The purge journal is idempotent
// and is cleared by recovery, so a later outage can purge rebuilt layers again.
func (r *Reconciler) retainIntended(ctx context.Context, pass *familyPass, existing store_sqlite.Checkout, req *store_sqlite.UpdateCheckoutObservationRequest) (CheckoutAction, bool, error) {
	owned, err := r.ownedGraph(ctx, existing.FamilyID, existing.CheckoutID)
	if err != nil {
		return "", false, err
	}
	// A user-authorized cleanup already owns this identity. Observations must
	// not turn its withdrawn checkout back into ordinary unavailable state.
	ids := []string{sagaTarget{Kind: sagaForgetCheckout, CheckoutID: existing.CheckoutID, Incarnation: existing.Incarnation}.cleanupID()}
	if owned != nil && owned.IsPrimaryBase {
		ids = append([]string{sagaTarget{Kind: sagaRetirePrimaryClosure, GraphID: owned.GraphID}.cleanupID()}, ids...)
	}
	for _, id := range ids {
		target, found, err := r.loadSagaTarget(ctx, id)
		if err != nil {
			return "", false, err
		}
		if !found {
			continue
		}
		cause, err := r.inferCleanupCause(ctx, target)
		if err != nil {
			return "", false, err
		}
		if !ConfigRemovalAllowed(cause) {
			continue
		}
		err = r.runSaga(context.WithoutCancel(ctx), target)
		if err != nil && !r.cleanupDeferred(err) {
			return "", true, err
		}
		return ActionGuardLost, true, nil
	}
	intended := owned != nil
	if !intended {
		intents, err := r.catalog.ListTrackingIntents(ctx, existing.CheckoutID)
		if err != nil {
			return "", false, err
		}
		for _, intent := range intents {
			if intent.Active && string(intent.SourceKind) != "implicit" {
				intended = true
				break
			}
		}
	}
	if !intended {
		return "", false, nil
	}
	cause := CauseReconcileAvailability
	if existing.RemovalDetectedAt != 0 {
		cause = CauseReconcileRemoval
	}
	action := ActionMarkedUnavailable
	if owned != nil && owned.IsPrimaryBase {
		action = ActionPrimaryRetirementRefused
		if existing.State != store_sqlite.CheckoutStateUnavailable && r.logger != nil {
			r.logger.Warn("primary_retirement_refused", zap.String("family", existing.FamilyID), zap.String("checkout", existing.CheckoutID), zap.String("root", existing.RootPath), zap.String("cause", cause))
		}
	}
	if err := r.purgeLayersOnce(context.WithoutCancel(ctx), existing, cause); err != nil {
		return "", true, err
	}
	req.State = store_sqlite.CheckoutStateUnavailable
	return action, true, nil
}

// retireCheckout runs the guarded teardown shared by authoritative removal and
// expired inaccessibility. The caller supplies a detached context after all
// classification and identity guards have passed, so a request timeout cannot
// strand a half-finished cleanup saga.
//
// A teardown the hooks deferred counts as done. Its saga has withdrawn the
// checkout and journaled the phase it stopped at, and the hooks' owner resumes
// it once whatever still holds the graph lets go; until then the saga owns the
// rows, so the caller must not write to them either way. The attempt that
// first deferred it is the one that reports it: a later one that drives the
// same saga, to completion or to another deferral, reports guard_lost.
func (r *Reconciler) retireCheckout(
	ctx context.Context,
	pass *familyPass,
	existing store_sqlite.Checkout,
	cause string,
) (CheckoutAction, bool, error) {
	owned, err := r.ownedGraph(ctx, existing.FamilyID, existing.CheckoutID)
	if err != nil {
		return "", false, err
	}
	action := ActionForgotten
	target := sagaTarget{Kind: sagaForgetCheckout, CheckoutID: existing.CheckoutID, Incarnation: existing.Incarnation}
	retire := func() error { return r.forgetCheckout(ctx, existing.CheckoutID, existing.Incarnation, cause) }
	if owned != nil && owned.IsPrimaryBase {
		action = ActionPrimaryClosureRetired
		target = sagaTarget{Kind: sagaRetirePrimaryClosure, GraphID: owned.GraphID}
		retire = func() error { return r.retirePrimaryClosure(ctx, owned.GraphID, pass.family.PrimaryEpoch, cause) }
	}
	prior, journaled, err := r.loadSagaTarget(ctx, target.cleanupID())
	if err != nil {
		return "", false, err
	}
	err = retire()
	switch {
	case errors.Is(err, store_sqlite.ErrCatalogStaleGuard):
		return ActionGuardLost, false, nil
	case err != nil && !r.cleanupDeferred(err):
		return "", false, err
	case journaled && prior.Deferred:
		return ActionGuardLost, false, nil
	}
	if err == nil {
		// A late tracking intent can turn an automatic attempt into a retained
		// unavailable checkout. Never report its identity as retired in that case.
		if _, stillPresent, readErr := r.catalog.GetCheckout(ctx, existing.CheckoutID); readErr != nil {
			return "", false, readErr
		} else if stillPresent {
			return ActionGuardLost, false, nil
		}
	}
	return action, true, nil
}

// servingPrimary returns the family's primary dedicated graph, or "" when it
// has none or its closure is journaled. A closure waiting on a reader has
// already forgotten the checkouts that existed only because of the primary,
// so nothing may be minted under it again.
func (r *Reconciler) servingPrimary(ctx context.Context, familyID string) (string, error) {
	graphs, err := r.catalog.ListDedicatedGraphs(ctx, familyID)
	if err != nil {
		return "", err
	}
	for _, graph := range graphs {
		if !graph.IsPrimaryBase {
			continue
		}
		closure := sagaTarget{Kind: sagaRetirePrimaryClosure, GraphID: graph.GraphID}
		_, retiring, err := r.loadSagaTarget(ctx, closure.cleanupID())
		if err != nil || retiring {
			return "", err
		}
		return graph.GraphID, nil
	}
	return "", nil
}

// cleanupDeferred reports whether a teardown stopped only because the hooks
// deferred it, rather than failed. Hooks that never defer need not say.
func (r *Reconciler) cleanupDeferred(err error) bool {
	hooks, ok := r.hooks.(interface{ CleanupDeferred(error) bool })
	return ok && hooks.CleanupDeferred(err)
}

// observeNew decides what to do with a worktree no identity matched.
//
// Durable identity is expensive: it is what later rounds hang graphs, routes
// and layers off. It is only minted for a checkout that is actually usable and
// for a family that already has somewhere to serve it from, so everything else
// is reported and forgotten at the end of the pass.
//
// Minting goes through the catalog's guarded allocation rather than a plain
// insert. The listing this pass matched against is a read that has already
// happened, so it cannot rule out a second reconciler minting the same
// administrative name in between; the guard on the insert can, and the loser
// reports the loss instead of leaving the family with two identities for one
// working copy.
func (r *Reconciler) observeNew(
	ctx context.Context,
	pass *familyPass,
	record *gitstate.WorktreeRecord,
) (CheckoutReport, error) {
	fresh := SampledPathEvidence(r.samplePath(record.Path))
	entry := CheckoutReport{
		AdminName:      record.AdminName,
		RootPath:       record.Path,
		Main:           record.IsMain,
		Action:         ActionObserved,
		Classification: Classify(nil, record, PathEvidence{}, fresh),
	}

	switch {
	case record.AdminName == "":
		entry.Detail = "no administrative name to key an identity on"
		return entry, nil
	case record.Prunable:
		entry.Detail = "git already considers this worktree prunable"
		return entry, nil
	case !record.RootAccessible:
		entry.Detail = "root has never been reachable"
		return entry, nil
	case pass.primaryGraphID == "":
		entry.Detail = "family has no primary dedicated graph to serve from"
		entry.Classification.Code = graphview.CodeNoPrimary
		return entry, nil
	}
	if err := r.worktreeRefusal(record.AdminName, record.Path, pass.gitDirFor(record)); err != nil {
		entry.Detail = err.Error()
		entry.Classification = refusedClassification(err)
		return entry, nil
	}

	checkout := store_sqlite.Checkout{
		CheckoutID:     uuid.NewV7().String(),
		Incarnation:    uuid.NewV7().String(),
		FamilyID:       pass.family.FamilyID,
		RootPath:       record.Path,
		GitDir:         pass.gitDirFor(record),
		AdminName:      record.AdminName,
		State:          store_sqlite.CheckoutStateReady,
		DesiredMode:    store_sqlite.CheckoutModeAutomatic,
		EffectiveMode:  store_sqlite.CheckoutModeAutomatic,
		Locked:         record.Locked,
		Prunable:       record.Prunable,
		LastAccessible: pass.now.Unix(),
		LastSeen:       pass.now.Unix(),
	}
	if pass.inventory != nil && pass.inventory.Partial {
		checkout.HeadRef, checkout.HeadCommit, checkout.HeadTree, _ = r.listedHeadFor(ctx, record)
	} else {
		checkout.HeadRef, checkout.HeadCommit, checkout.HeadTree, _ = r.headFor(ctx, record)
	}
	if pass.beforeAllocate != nil {
		if err := pass.beforeAllocate(); err != nil {
			return entry, err
		}
	}
	if err := r.catalog.AllocateCheckout(ctx, checkout); err != nil {
		if errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
			// Another actor allocated this administrative name between this
			// pass's listing and its insert. Its identity is the one that
			// counts; the next pass matches the record to that row instead of
			// leaving the family with two identities for one working copy.
			entry.Action = ActionGuardLost
			entry.Detail = "another actor allocated this administrative name first"
			return entry, nil
		}
		return entry, err
	}
	row := fresh.CatalogRow(checkout.CheckoutID, pass.now.Unix(), 1)
	row.CommonDirVolumeKind = pass.commonFresh.RootVolumeKind
	row.CommonDirVolumeToken = pass.commonFresh.RootVolumeToken
	if err := r.catalog.UpsertCheckoutPathEvidence(ctx, row); err != nil {
		return entry, err
	}

	entry.CheckoutID = checkout.CheckoutID
	entry.Incarnation = checkout.Incarnation
	entry.Durable = true
	entry.Action = ActionIdentityAllocated
	entry.State = checkout.State
	entry.Detail = "first sighting in a family that has a primary dedicated graph"
	recordTransition("", checkout.State, entry.Classification)
	return entry, nil
}

// ErrRootRefused reports a linked worktree whose folder is too broad to serve.
var ErrRootRefused = errors.New("reconcile: the worktree folder is too broad to serve")

// worktreeRefusal states why a listed folder may not be served as the linked
// worktree adminName, or nil. Git lists the path an entry records without
// looking at the folder, so the folder has to name the entry itself. The main
// checkout has no entry and is not checked.
func (r *Reconciler) worktreeRefusal(adminName, root, adminDir string) error {
	if adminName == gitstate.MainAdminName {
		return nil
	}
	if err := r.verifyLink(root, adminDir); err != nil {
		return err
	}
	if reason := r.refuseRoot(root); reason != "" {
		return fmt.Errorf("%w: %s", ErrRootRefused, reason)
	}
	return nil
}

// refusedClassification is the verdict on a reachable folder that may not be
// served. A folder that belongs to something else is unavailable as this
// checkout and runs the availability clock. A check that could not be made
// proves nothing, so it leaves the checkout and its clocks alone.
func refusedClassification(err error) Classification {
	class := Classification{
		Disposition: DispositionUnknown,
		Evidence:    EvidenceNone,
		Code:        graphview.CodeCheckoutInaccessible,
		Detail:      "worktree folder refused: " + err.Error(),
	}
	if errors.Is(err, gitstate.ErrWorktreeNotLinked) || errors.Is(err, ErrRootRefused) {
		class.Disposition = DispositionInaccessible
	}
	return class
}

// observeDiscoveryLag records how stale the daemon's knowledge of one checkout
// was when this pass reached it: the gap between the last observation written
// for it and the one being written now.
//
// It is the answer to "how long can a worktree move before anything notices",
// which is the same window a checkout is created in and the same window a view
// can be stale for. A checkout with no prior observation contributes nothing —
// there is no gap to measure against a first sighting.
func observeDiscoveryLag(now time.Time, lastSeen int64) {
	if lastSeen <= 0 {
		return
	}
	viewmetrics.Observe(viewmetrics.FamilyDiscoveryLagSeconds, now.Sub(time.Unix(lastSeen, 0)))
}

// recordTransition counts one checkout's move between lifecycle states.
//
// Only a real move is counted: a pass that confirms a ready checkout is still
// ready is the common case and would drown the series it shares with the rare
// moves that matter. The empty state on either side is a checkout that did not
// exist yet or no longer does, and is recorded under its own bounded name
// rather than as an empty label.
func recordTransition(from, to store_sqlite.CheckoutState, class Classification) {
	if from == to {
		return
	}
	viewmetrics.Count(viewmetrics.CheckoutTransitionTotal,
		transitionState(from), transitionState(to), evidenceClass(class))
}

// transitionState renders a lifecycle state as a metric label.
func transitionState(state store_sqlite.CheckoutState) string {
	if state == "" {
		return viewmetrics.StateNone
	}
	return string(state)
}

// evidenceClass renders a classification as the bounded evidence label: which
// of the classifier's five verdicts decided this checkout.
func evidenceClass(class Classification) string {
	switch class.Disposition {
	case DispositionPresent:
		return viewmetrics.EvidencePresent
	case DispositionInaccessible:
		return viewmetrics.EvidenceInaccessible
	case DispositionRemoved:
		switch class.Evidence {
		case EvidenceAuthoritativeOmission:
			return viewmetrics.EvidenceAuthoritativeOmission
		case EvidencePrunableConfirmed:
			return viewmetrics.EvidencePrunableConfirmed
		}
	}
	return viewmetrics.EvidenceNone
}

// recordClassification logs which evidence decided one checkout, with the
// probe results the verdict was read off.
//
// The counter beside it carries the class alone; this carries the identity and
// the raw observations — what git said about the record, whether the root
// answered a fresh stat, and whether the ancestor's volume token still matches
// the one recorded while the root existed. That triple is the whole of the
// prunable-confirmed proof, so a removal that surprises someone can be argued
// with from the log rather than guessed at.
//
// Non-present verdicts are Info lines so an intended checkout's availability
// can be reconstructed from ordinary logs. Healthy confirmations remain Debug.
func (r *Reconciler) recordClassification(
	pass *familyPass,
	existing store_sqlite.Checkout,
	record *gitstate.WorktreeRecord,
	fresh PathEvidence,
	class Classification,
) {
	if r.logger == nil {
		return
	}
	fields := []zap.Field{
		zap.String("family", pass.family.FamilyID),
		zap.String("checkout", existing.CheckoutID),
		zap.String("admin_name", existing.AdminName),
		zap.String("root", existing.RootPath),
		zap.String("state", string(existing.State)),
		zap.String("disposition", string(class.Disposition)),
		zap.String("evidence", evidenceClass(class)),
		zap.String("detail", class.Detail),
		zap.Bool("probe_root_exists", fresh.RootExists),
		zap.Bool("probe_ancestor_volume_usable", fresh.ancestorVolumeUsable()),
		zap.Bool("listed_by_git", record != nil),
	}
	if record != nil {
		fields = append(fields,
			zap.Bool("git_root_accessible", record.RootAccessible),
			zap.Bool("git_prunable", record.Prunable))
	}
	if class.Disposition != DispositionPresent {
		r.logger.Info("checkout reconcile: classified", append(fields, zap.String("cause", func() string {
			if class.Disposition == DispositionRemoved {
				return CauseReconcileRemoval
			}
			return CauseReconcileAvailability
		}()))...)
	} else {
		r.logger.Debug("checkout reconcile: classified", fields...)
	}
}

// headFor reads HEAD out of a reachable working tree, falling back to what the
// inventory already reported. The inventory carries a ref and a commit but no
// tree, so a successful sample is the only way the tree oid gets filled in;
// a failed one is not worth failing the pass over.
//
// sampled separates the two ways the tree comes back empty. A working copy that
// answered and has no tree is an unborn branch — a fact, and one worth writing.
// A root that could not be reached, or a sample that failed, said nothing at
// all, and the tree it did not report is not evidence that the checkout has
// none. The caller needs the difference because the committed base publisher
// now writes the same column (AdoptDedicatedBaseGeneration): a pass that
// answered "" for want of a successful `git` call would otherwise erase a base
// identity the publisher had just recorded, and every dependent worktree in the
// family keys its layers on that column.
func (r *Reconciler) headFor(ctx context.Context, record *gitstate.WorktreeRecord) (ref, commit, tree string, sampled bool) {
	ref, commit = record.HEADRef, record.HEADOID
	if !record.RootAccessible {
		return ref, commit, "", false
	}
	state, err := r.sampleHEAD(ctx, record.Path)
	if err != nil {
		return ref, commit, "", false
	}
	if state.Ref != "" {
		ref = state.Ref
	}
	if state.CommitOID != "" {
		commit = state.CommitOID
	}
	return ref, commit, state.TreeOID, true
}

// listedHeadFor is headFor for a record from a partial inventory: ref and
// commit are the listing's, and the tree is that commit's, sampled in one
// Git call, so the three always describe one moment.
func (r *Reconciler) listedHeadFor(ctx context.Context, record *gitstate.WorktreeRecord) (ref, commit, tree string, sampled bool) {
	ref, commit = record.HEADRef, record.HEADOID
	if !record.RootAccessible {
		return ref, commit, "", false
	}
	state, err := r.sampleListedHEAD(ctx, record.Path, *record)
	if err != nil {
		return ref, commit, "", false
	}
	if state.Ref != "" {
		ref = state.Ref
	}
	if state.CommitOID != "" {
		commit = state.CommitOID
	}
	return ref, commit, state.TreeOID, true
}

// refusePartialInventory refuses an inventory that annotates only a selected
// record wherever a whole-family inventory is required.
func refusePartialInventory(inv *gitstate.FamilyInventory) error {
	if inv != nil && inv.Partial {
		return fmt.Errorf("reconcile: %w", gitstate.ErrPartialInventory)
	}
	return nil
}

// gitDirFor spells out a record's own git directory. The main worktree reads
// the shared directory directly; every linked worktree has an administrative
// directory named after it underneath.
func (p *familyPass) gitDirFor(record *gitstate.WorktreeRecord) string {
	if record == nil || p.inventory == nil {
		return ""
	}
	if record.IsMain || record.AdminName == gitstate.MainAdminName {
		return p.inventory.CommonDir
	}
	if record.AdminName == "" {
		return ""
	}
	return filepath.Join(p.inventory.CommonDir, "worktrees", record.AdminName)
}

// observationFrom seeds a guarded write with everything the stored row already
// says, so a branch only has to state what it changes. The mode axis is not
// part of it: a pass observes how a checkout looks, never how it is served.
func observationFrom(c store_sqlite.Checkout) store_sqlite.UpdateCheckoutObservationRequest {
	return store_sqlite.UpdateCheckoutObservationRequest{
		CheckoutID:           c.CheckoutID,
		Incarnation:          c.Incarnation,
		State:                c.State,
		RootPath:             c.RootPath,
		GitDir:               c.GitDir,
		Locked:               c.Locked,
		Prunable:             c.Prunable,
		HeadRef:              c.HeadRef,
		HeadCommit:           c.HeadCommit,
		HeadTree:             c.HeadTree,
		LastAccessible:       c.LastAccessible,
		UnavailableSince:     c.UnavailableSince,
		AvailabilityDeadline: c.AvailabilityDeadline,
		RemovalDetectedAt:    c.RemovalDetectedAt,
		RemovalDeadline:      c.RemovalDeadline,
		RemovalEvidence:      c.RemovalEvidence,
		LastSeen:             c.LastSeen,
		LastError:            c.LastError,
	}
}

// ownedGraph returns the dedicated graph a checkout owns, or nil. A checkout
// owns at most one, which the catalog enforces.
func (r *Reconciler) ownedGraph(ctx context.Context, familyID, checkoutID string) (*store_sqlite.DedicatedGraph, error) {
	if familyID == "" || checkoutID == "" {
		return nil, nil
	}
	graphs, err := r.catalog.ListDedicatedGraphs(ctx, familyID)
	if err != nil {
		return nil, err
	}
	for i := range graphs {
		if graphs[i].OwnerCheckoutID == checkoutID {
			return &graphs[i], nil
		}
	}
	return nil, nil
}
