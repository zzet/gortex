package indexer

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Idle checkouts give back what they hold, in two steps.
//
// Park (checkout_park.go): an automatic checkout that no session has used and
// no edit has touched for the park interval loses its build loop and watcher,
// and keeps its route, its reuse caches and its language servers, so the next
// use resumes it without a rebuild.
//
// Release: one idle for the release interval keeps its registration and its
// route record, but not its layers: its coordinator (or parked record) is
// given up, the route is set pending with both slots cleared (one guarded
// flip, so a cycle that moved the route first wins), and the generations it
// served are owed to the deferred sweep. The sweep retires them under its own
// rules — smallest first, a generation over its size bound only after its idle
// interval, nothing a lease, a route or a layer above still references — so
// the order is forced by references: the checkout's working-tree layers first,
// then its commit layer, and a dedicated base (a root other checkouts' commit
// layers stood on) only once the last layer standing on it is gone and no route
// names it.
//
// A checkout with no coordinator whose layers stand on a replaced base past the
// retention window is released much sooner (checkout_stale_base_release.go).
//
// Opening a released checkout again is the dormant-checkout path that exists
// already: the request finds the route pending, gets the labelled base
// fallback (an explicit selector gets view_building) and activates the
// coordinator, whose first cycle rebuilds the commit layer — a copy or reuse of
// a published commit layer when one matches the checkout's tree, a build
// otherwise — and then the working-tree layer. No request is ever answered
// from the released layers: they are no longer routed from the moment of the
// flip, and a reader holding a lease on them keeps its snapshot until it ends.
//
// Never parked or released: the primary checkout (the owner of a dedicated
// graph), a checkout that is not automatic, a busy checkout (activating, a fold
// in flight, a track or promotion converging, a park in progress), and a
// checkout with an uncommitted file modified within the interval (the edit may
// be the user's, made with no session open).
//
// Last use is durable (checkout_use, written at most once per checkout per
// minute, and up to checkoutUseMaxDelay later while the store is busy) and is
// the newest of that record, this process's own record of selections, and the
// checkout's newest generation. Nothing is parked or released in a short grace
// after the process starts.
//
// The scan asks git only when there is something to give back and the
// checkout is idle by use: a pending or never-built route with no coordinator
// and no parked record costs no git process at all.

const (
	// defaultIdleCheckoutDays is the release interval when none is configured:
	// a week, so a checkout used on any working day of the week keeps its
	// layers.
	defaultIdleCheckoutDays = 7
	// defaultIdleCoordinatorMinutes is the park interval when none is
	// configured.
	defaultIdleCoordinatorMinutes = 120
	// The scan runs every half of the shortest enabled interval, within these
	// bounds.
	idleCheckoutScanMin = 30 * time.Second
	idleCheckoutScanMax = time.Hour
	// idleStartGraceMax is the longest grace after a start during which
	// nothing is parked or released: sessions reconnect, and the last use before
	// a restart may not have been persisted (checkoutUseMaxDelay). A shorter
	// configured interval shortens it.
	idleStartGraceMax = 10 * time.Minute
	// idleScanBudget bounds one scan pass; the next pass starts where it
	// stopped.
	idleScanBudget = 5 * time.Second
	// checkoutUseWriteEvery is the least time between two persisted last-use
	// writes of one checkout.
	checkoutUseWriteEvery = time.Minute
	// checkoutUseMaxDelay is how long due last-use writes give way to other
	// writers of the store before they queue for their turn.
	checkoutUseMaxDelay = 10 * time.Minute
	// idleCheckoutFinalFlush bounds the last-use flush Close runs.
	idleCheckoutFinalFlush = 2 * time.Second
)

// IdleCheckoutConfig is the idle work's configuration, from the views block.
type IdleCheckoutConfig struct {
	// Enabled runs the park loop. The zero value leaves it off (embedded and
	// test lifecycles); the daemon's stack turns it on.
	Enabled bool
	// CoordinatorMinutes is the park interval in minutes; nil takes the
	// default, 0 disables parking.
	CoordinatorMinutes *int
	// CheckoutDays is the release interval in days; nil takes the default, 0
	// disables the release. GORTEX_IDLE_CHECKOUT_MINUTES and then
	// GORTEX_IDLE_CHECKOUT_DAYS override it.
	CheckoutDays *int
}

// idleSettings are the resolved intervals; zero disables a step.
type idleSettings struct {
	parkAfter, releaseAfter   time.Duration
	parkSource, releaseSource string
}

// resolveIdleSettings applies the precedence: for release,
// GORTEX_IDLE_CHECKOUT_MINUTES, then GORTEX_IDLE_CHECKOUT_DAYS, then the
// config, then the default; for parking, the config, then the default.
// Unparseable or negative input is ignored.
func resolveIdleSettings(cfg IdleCheckoutConfig, getenv func(string) string) idleSettings {
	s := idleSettings{
		parkAfter:     defaultIdleCoordinatorMinutes * time.Minute,
		releaseAfter:  defaultIdleCheckoutDays * 24 * time.Hour,
		parkSource:    "default",
		releaseSource: "default",
	}
	if n := cfg.CoordinatorMinutes; n != nil && *n >= 0 {
		s.parkAfter, s.parkSource = time.Duration(*n)*time.Minute, "config"
	}
	if n := cfg.CheckoutDays; n != nil && *n >= 0 {
		s.releaseAfter, s.releaseSource = time.Duration(*n)*24*time.Hour, "config"
	}
	if n, ok := nonNegativeEnvInt(getenv, "GORTEX_IDLE_CHECKOUT_DAYS"); ok {
		s.releaseAfter, s.releaseSource = time.Duration(n)*24*time.Hour, "GORTEX_IDLE_CHECKOUT_DAYS"
	}
	if n, ok := nonNegativeEnvInt(getenv, "GORTEX_IDLE_CHECKOUT_MINUTES"); ok {
		s.releaseAfter, s.releaseSource = time.Duration(n)*time.Minute, "GORTEX_IDLE_CHECKOUT_MINUTES"
	}
	return s
}

func nonNegativeEnvInt(getenv func(string) string, name string) (int, bool) {
	if getenv == nil {
		return 0, false
	}
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// shortest is the shortest enabled interval, zero when both are disabled.
func (s idleSettings) shortest() time.Duration {
	switch {
	case s.parkAfter <= 0:
		return max(s.releaseAfter, 0)
	case s.releaseAfter <= 0:
		return s.parkAfter
	default:
		return min(s.parkAfter, s.releaseAfter)
	}
}

// Both a stale worktree base and an unused graph use the shorter idle
// interval. A zero releaseAfter disables both.
func (s idleSettings) baseReleaseAfter() time.Duration {
	return min(s.releaseAfter, staleBaseReleaseAfter)
}

// scanEvery is how often the idle scan runs.
func (s idleSettings) scanEvery() time.Duration {
	shortest := s.shortest()
	if shortest <= 0 {
		return idleCheckoutScanMax
	}
	every := min(max(shortest/2, idleCheckoutScanMin), idleCheckoutScanMax)
	if s.releaseAfter > 0 {
		every = min(every, staleBaseReleaseAfter)
	}
	return every
}

// grace is how long after a start nothing is parked or released.
func (s idleSettings) grace() time.Duration {
	shortest := s.shortest()
	if shortest <= 0 {
		return idleStartGraceMax
	}
	return min(idleStartGraceMax, shortest)
}

// idleSettings resolves the lifecycle's intervals; the env is read each time,
// so a test can set it.
func (l *CheckoutLifecycle) idleSettings() idleSettings {
	return resolveIdleSettings(l.idleCfg, os.Getenv)
}

// logIdleSettings records the effective intervals once at start.
func (l *CheckoutLifecycle) logIdleSettings() {
	s := l.idleSettings()
	l.logger.Info("checkout lifecycle: idle settings",
		zap.Duration("park_after", s.parkAfter), zap.String("park_source", s.parkSource),
		zap.Duration("release_after", s.releaseAfter), zap.String("release_source", s.releaseSource),
		zap.Duration("grace", s.grace()), zap.Duration("scan_every", s.scanEvery()))
}

// idleCheckoutState is the lifecycle's record of checkout use. Request paths
// only touch memory under mu; the scan persists what changed, at most once
// per checkout per checkoutUseWriteEvery.
type idleCheckoutState struct {
	mu sync.Mutex
	// lastUse is this process's newest selection or activation per checkout.
	lastUse map[string]time.Time
	// scanned is when the last scan pass ran.
	scanned time.Time
	// persisted is the newest last use known to be in the store.
	persisted map[string]time.Time
	// pending names the checkouts whose lastUse is due to be written.
	pending map[string]struct{}
	// delayedSince is when the due writes first gave way to another writer;
	// zero when they did not.
	delayedSince time.Time
	// cursor is where the next scan pass starts in the sorted checkout list.
	cursor int
}

func (s *idleCheckoutState) noteUse(checkoutID string, at time.Time) {
	if checkoutID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastUse == nil {
		s.lastUse = map[string]time.Time{}
	}
	if at.After(s.lastUse[checkoutID]) {
		s.lastUse[checkoutID] = at
	}
	if s.lastUse[checkoutID].Sub(s.persisted[checkoutID]) >= checkoutUseWriteEvery {
		if s.pending == nil {
			s.pending = map[string]struct{}{}
		}
		s.pending[checkoutID] = struct{}{}
	}
}

func (s *idleCheckoutState) used(checkoutID string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastUse[checkoutID]
}

// notePersisted records a last use the store holds.
func (s *idleCheckoutState) notePersisted(checkoutID string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persisted == nil {
		s.persisted = map[string]time.Time{}
	}
	if at.After(s.persisted[checkoutID]) {
		s.persisted[checkoutID] = at
	}
}

func (s *idleCheckoutState) persistedAt(checkoutID string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persisted[checkoutID]
}

// takePending hands the due writes to the one writer and clears them.
func (s *idleCheckoutState) takePending() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return nil
	}
	batch := make(map[string]int64, len(s.pending))
	for checkoutID := range s.pending {
		batch[checkoutID] = s.lastUse[checkoutID].Unix()
	}
	s.pending = nil
	return batch
}

// restorePending puts back writes that failed, for the next pass.
func (s *idleCheckoutState) restorePending(batch map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = map[string]struct{}{}
	}
	for checkoutID := range batch {
		s.pending[checkoutID] = struct{}{}
	}
}

// delay notes that the due writes gave way to another writer.
func (s *idleCheckoutState) delay(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delayedSince.IsZero() {
		s.delayedSince = now
	}
}

// mayDelay reports whether the due writes may still give way to other writers.
func (s *idleCheckoutState) mayDelay(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delayedSince.IsZero() || now.Sub(s.delayedSince) < checkoutUseMaxDelay
}

// flushCheckoutUseWhenFree is flushCheckoutUse for the periodic pass: while
// another write holds the store the last-use writes stay due, for at most
// checkoutUseMaxDelay. The running process decides by its own record of
// selections, so the delay matters only to the next start.
func (l *CheckoutLifecycle) flushCheckoutUseWhenFree(ctx context.Context) error {
	now := l.clock()
	if !l.idle.mayDelay(now) {
		return l.flushCheckoutUse(ctx)
	}
	err := l.writeCheckoutUse(ctx, l.catalog.RecordCheckoutUseUnlessBusy)
	if errors.Is(err, store_sqlite.ErrWriterBusy) {
		l.idle.delay(now)
		return nil
	}
	return err
}

// flushCheckoutUse persists the due last-use writes in one transaction. A
// failure keeps them due; no request waits on it.
func (l *CheckoutLifecycle) flushCheckoutUse(ctx context.Context) error {
	if l == nil || l.catalog == nil {
		return nil
	}
	return l.writeCheckoutUse(ctx, l.catalog.RecordCheckoutUse)
}

func (l *CheckoutLifecycle) writeCheckoutUse(ctx context.Context, record func(context.Context, map[string]int64) (int, error)) error {
	batch := l.idle.takePending()
	if len(batch) == 0 {
		return nil
	}
	written, err := record(ctx, batch)
	if err != nil {
		l.idle.restorePending(batch)
		return err
	}
	l.idle.mu.Lock()
	l.idle.delayedSince = time.Time{}
	l.idle.mu.Unlock()
	for checkoutID, at := range batch {
		l.idle.notePersisted(checkoutID, time.Unix(at, 0))
	}
	if written > 0 {
		viewmetrics.Add(viewmetrics.CheckoutUseWritesTotal, int64(written))
	}
	return nil
}

// idleCheckoutInput is what the release decision reads about one checkout.
type idleCheckoutInput struct {
	Checkout store_sqlite.Checkout
	Primary  bool
	Busy     bool // activating, a fold of its chain in flight, converging, parking
	// LastUse is the newest of its persisted last use, this process's last
	// selection and its newest generation's creation (its last edit or head
	// move).
	LastUse time.Time
	// NewestUncommitted is the newest modification time of a file that
	// differs from HEAD; zero when the checkout is clean.
	NewestUncommitted time.Time
}

// Reasons of the release decision.
const (
	idleKeepDisabled     = "disabled"
	idleKeepPrimary      = "primary"
	idleKeepNotAutomatic = "not_automatic"
	idleKeepBusy         = "busy"
	idleKeepRecentEdits  = "recent_uncommitted_edits"
	idleKeepInUse        = "in_use"
	idleReleaseIdle      = "idle"
	idleKeepNothingHeld  = "nothing_held"
	idleKeepStartGrace   = "start_grace"
)

// decideIdleCheckout decides whether one checkout is idle past after: the
// release decision, and the park decision with the park interval.
func decideIdleCheckout(in idleCheckoutInput, after time.Duration, now time.Time) (release bool, reason string) {
	switch {
	case after <= 0:
		return false, idleKeepDisabled
	case in.Primary:
		return false, idleKeepPrimary
	case in.Checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic:
		return false, idleKeepNotAutomatic
	case in.Busy:
		return false, idleKeepBusy
	case !in.NewestUncommitted.IsZero() && now.Sub(in.NewestUncommitted) < after:
		return false, idleKeepRecentEdits
	case now.Sub(in.LastUse) < after:
		return false, idleKeepInUse
	}
	return true, idleReleaseIdle
}

// idleHoldings is what a checkout holds that idleness could give back.
type idleHoldings struct {
	coordinator *CheckoutCoordinator // registered build loop, parkable
	parked      bool                 // a parked record
	routed      bool                 // an active route naming a generation
}

func (h idleHoldings) any() bool { return h.coordinator != nil || h.parked || h.routed }

type idleAction int

const (
	idleKeep idleAction = iota
	idlePark
	idleRelease
)

// decideIdleAction is the whole idle decision for one checkout: release when
// it is idle past the release interval and holds anything, else park a live
// coordinator idle past the park interval, else keep.
func decideIdleAction(in idleCheckoutInput, held idleHoldings, s idleSettings, sinceStart time.Duration, now time.Time) (idleAction, string) {
	if !held.any() {
		return idleKeep, idleKeepNothingHeld
	}
	if sinceStart < s.grace() {
		return idleKeep, idleKeepStartGrace
	}
	release, reason := decideIdleCheckout(in, s.releaseAfter, now)
	if release {
		return idleRelease, reason
	}
	if held.coordinator == nil {
		return idleKeep, reason
	}
	park, parkReason := decideIdleCheckout(in, s.parkAfter, now)
	if park {
		return idlePark, parkReason
	}
	if reason == idleKeepDisabled {
		reason = parkReason
	}
	return idleKeep, reason
}

// ReleaseIdleCheckouts runs one idle pass: it flushes due last-use writes
// unless the store is busy, then (at most once per scan interval) parks idle
// coordinators and releases idle checkouts, within one pass budget. It returns
// the checkouts it released.
func (l *CheckoutLifecycle) ReleaseIdleCheckouts(ctx context.Context) ([]string, error) {
	if l == nil || l.catalog == nil {
		return nil, nil
	}
	if err := l.flushCheckoutUseWhenFree(ctx); err != nil {
		l.logger.Debug("checkout lifecycle: last-use flush failed", zap.Error(err))
	}
	settings := l.idleSettings()
	now := l.clock()
	l.idle.mu.Lock()
	due := l.idle.scanned.IsZero() || now.Sub(l.idle.scanned) >= settings.scanEvery()
	if due {
		l.idle.scanned = now
	}
	l.idle.mu.Unlock()
	if !due || (settings.parkAfter <= 0 && settings.releaseAfter <= 0) {
		return nil, nil
	}
	viewmetrics.Count(viewmetrics.IdleScanRunsTotal)
	families, err := l.catalog.ListRepositoryFamilies(ctx)
	if err != nil {
		l.logger.Debug("checkout lifecycle: idle scan failed", zap.Error(err))
		return nil, err
	}
	var checkouts []store_sqlite.Checkout
	for _, family := range families {
		members, err := l.catalog.ListCheckouts(ctx, family.FamilyID)
		if err != nil {
			return nil, err
		}
		checkouts = append(checkouts, members...)
	}
	if len(checkouts) == 0 {
		return nil, nil
	}
	uses, err := l.catalog.ListCheckoutUse(ctx)
	if err != nil {
		// Without the durable record a checkout would look idler than it is.
		return nil, err
	}
	for checkoutID, use := range uses {
		l.idle.notePersisted(checkoutID, time.Unix(use.LastUsedAt, 0))
	}
	sort.Slice(checkouts, func(i, j int) bool { return checkouts[i].CheckoutID < checkouts[j].CheckoutID })

	budget := l.idleScanBudget
	if budget <= 0 {
		budget = idleScanBudget
	}
	passCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	l.idle.mu.Lock()
	start := l.idle.cursor % len(checkouts)
	l.idle.mu.Unlock()
	sinceStart := now.Sub(time.Unix(l.buildingRecoveryCutoff, 0))
	stale := &staleBaseScan{l: l}
	var released []string
	visited := 0
	for ; visited < len(checkouts); visited++ {
		if passCtx.Err() != nil {
			break
		}
		checkout := checkouts[(start+visited)%len(checkouts)]
		action, in, held := l.idleDecision(passCtx, checkout, uses[checkout.CheckoutID], settings, stale, sinceStart, now)
		switch action {
		case idleRelease:
			if l.releaseIdleCheckout(passCtx, checkout, now.Sub(in.LastUse), held) {
				released = append(released, checkout.CheckoutID)
			}
		case idlePark:
			l.parkCoordinator(passCtx, checkout.CheckoutID, held.coordinator, viewmetrics.ParkReasonIdle)
		}
	}
	l.idle.mu.Lock()
	l.idle.cursor = (start + visited) % len(checkouts)
	l.idle.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return released, err
	}
	return released, nil
}

// idleDecision gathers one checkout's input in the order that keeps the scan
// cheap — state the lifecycle already holds first, catalog reads next, the
// working tree last and only for a checkout idle by use — and decides.
func (l *CheckoutLifecycle) idleDecision(
	ctx context.Context, checkout store_sqlite.Checkout, use store_sqlite.CheckoutUse,
	settings idleSettings, stale *staleBaseScan, sinceStart time.Duration, now time.Time,
) (idleAction, idleCheckoutInput, idleHoldings) {
	in := idleCheckoutInput{Checkout: checkout}
	var held idleHoldings
	if checkout.EffectiveMode != store_sqlite.CheckoutModeAutomatic {
		return idleKeep, in, held
	}
	l.coordMu.Lock()
	held.coordinator = l.coordinators[checkout.CheckoutID]
	_, held.parked = l.parked[checkout.CheckoutID]
	_, activating := l.coordinatorActivating[checkout.CheckoutID]
	_, parking := l.parking[checkout.CheckoutID]
	l.coordMu.Unlock()
	in.Busy = activating || parking || checkout.ActiveIntentTransitionID != "" ||
		(held.coordinator != nil && held.coordinator.compactionInFlight())
	var route store_sqlite.CheckoutRoute
	if held.coordinator == nil {
		var found bool
		var err error
		route, found, err = l.catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
		if err != nil {
			return idleKeep, in, held
		}
		held.routed = found && route.State == store_sqlite.RouteActive &&
			(route.CommitGenerationID > 0 || route.DirtyGenerationID > 0)
	}
	if !held.any() {
		return idleKeep, in, held
	}
	owned, primary, err := l.familyGraphsFor(ctx, checkout)
	if err != nil {
		return idleKeep, in, held
	}
	// The owner of any dedicated graph, and the primary base's owner above all.
	in.Primary = owned != nil || (primary != nil && primary.OwnerCheckoutID == checkout.CheckoutID)
	in.LastUse = l.idle.persistedAt(checkout.CheckoutID)
	if used := l.idle.used(checkout.CheckoutID); used.After(in.LastUse) {
		in.LastUse = used
	}
	rows, err := l.catalog.ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{CheckoutID: checkout.CheckoutID, Limit: 64})
	if err != nil {
		return idleKeep, in, held
	}
	for _, row := range rows {
		if created := time.Unix(row.CreatedAt, 0); created.After(in.LastUse) {
			in.LastUse = created
		}
	}
	if after := settings.baseReleaseAfter(); held.routed && settings.releaseAfter > after && now.Sub(in.LastUse) >= after &&
		stale.holds(ctx, route.GraphID, route.CommitGenerationID) {
		settings.releaseAfter = after
	}
	action, reason := decideIdleAction(in, held, settings, sinceStart, now)
	if action == idleKeep {
		l.logIdleKeep(checkout.CheckoutID, reason)
		return idleKeep, in, held
	}
	// Idle by use: only now is the working tree consulted.
	after := settings.parkAfter
	if action == idleRelease {
		after = settings.releaseAfter
	}
	newest, err := l.idleUncommittedEvidence(ctx, checkout, held.coordinator, use, after, now)
	if err != nil {
		// A working tree that cannot be sampled is kept: its edits are
		// unknown.
		l.logIdleKeep(checkout.CheckoutID, "working_tree_unknown")
		return idleKeep, in, held
	}
	in.NewestUncommitted = newest
	action, reason = decideIdleAction(in, held, settings, sinceStart, now)
	if action == idleKeep {
		l.logIdleKeep(checkout.CheckoutID, reason)
	}
	return action, in, held
}

func (l *CheckoutLifecycle) logIdleKeep(checkoutID, reason string) {
	l.logger.Debug("checkout lifecycle: idle scan kept a checkout",
		zap.String("checkout", checkoutID), zap.String("reason", reason))
}

// idleUncommittedEvidence is the newest time the checkout's uncommitted state
// changed, as cheaply as it can be known: a live coordinator's watcher and
// last sample cost nothing; a recent persisted sighting of the dirty state
// costs nothing; only otherwise is the working tree sampled.
func (l *CheckoutLifecycle) idleUncommittedEvidence(
	ctx context.Context, checkout store_sqlite.Checkout, coordinator *CheckoutCoordinator,
	use store_sqlite.CheckoutUse, after time.Duration, now time.Time,
) (time.Time, error) {
	var snap gitstate.DirtySnapshot
	if coordinator != nil {
		coordinator.motion.mu.Lock()
		lastEvent := coordinator.motion.lastEvent
		coordinator.motion.mu.Unlock()
		if !lastEvent.IsZero() && now.Sub(lastEvent) < after {
			return lastEvent, nil
		}
		// The coordinator's own polls keep its sampler's last sample fresh;
		// sharing it spawns nothing when one exists.
		shared, err := coordinator.sampler.SampleSince(ctx, time.Time{})
		if err != nil {
			return time.Time{}, err
		}
		snap = shared
	} else {
		if seen := time.Unix(use.LastDirtySeenAt, 0); use.LastDirtySeenAt > 0 && now.Sub(seen) < after {
			return seen, nil
		}
		sampled, err := l.idleSampleCheckout(ctx, checkout)
		if err != nil {
			return time.Time{}, err
		}
		viewmetrics.Count(viewmetrics.IdleScanSamplesTotal)
		snap = sampled
		if snap.Fingerprint != "" && snap.Fingerprint != use.DirtyFingerprint {
			if err := l.catalog.RecordCheckoutDirtySeen(ctx, checkout.CheckoutID, snap.Fingerprint, now.Unix()); err != nil {
				l.logger.Debug("checkout lifecycle: recording a dirty sighting failed",
					zap.String("checkout", checkout.CheckoutID), zap.Error(err))
			}
		}
	}
	var seen time.Time
	if use.DirtyFingerprint != "" && use.DirtyFingerprint == snap.Fingerprint && use.LastDirtySeenAt > 0 {
		seen = time.Unix(use.LastDirtySeenAt, 0)
	}
	index := ""
	if checkout.GitDir != "" {
		index = filepath.Join(checkout.GitDir, "index")
	}
	return newestUncommittedChange(checkout.RootPath, index, snap, seen)
}

// idleSampleCheckout samples a checkout with no coordinator.
func (l *CheckoutLifecycle) idleSampleCheckout(ctx context.Context, checkout store_sqlite.Checkout) (gitstate.DirtySnapshot, error) {
	if sample := l.idleSample; sample != nil {
		return sample(ctx, checkout)
	}
	sampler, err := gitstate.NewDirtySampler(checkout.RootPath, checkout.HeadCommit, checkout.HeadTree)
	if err != nil {
		return gitstate.DirtySnapshot{}, err
	}
	return sampler.Sample(ctx)
}

// newestUncommittedChange is the newest modification time among the files a
// sample reports as differing from HEAD.
//
// A deleted file has no modification time of its own. Its deletion is dated
// by the newest of: its nearest existing ancestor directory's modification
// time (removing an entry touches the directory that held it), the git index's
// modification time, and seen — when the same uncommitted state was sighted
// before, the time it was first sighted. It is never dated now: a deletion an
// idle scan finds days later is days old.
func newestUncommittedChange(root, index string, snap gitstate.DirtySnapshot, seen time.Time) (time.Time, error) {
	var newest time.Time
	for _, content := range snap.Contents {
		if content.HeadEqual {
			continue
		}
		at, err := uncommittedPathTime(root, index, content.Path, seen)
		if err != nil {
			return time.Time{}, err
		}
		if at.After(newest) {
			newest = at
		}
	}
	return newest, nil
}

func uncommittedPathTime(root, index, rel string, seen time.Time) (time.Time, error) {
	info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	if err == nil {
		return info.ModTime(), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, err
	}
	at := seen
	for dir := path.Dir(rel); ; dir = path.Dir(dir) {
		parent := root
		if dir != "." && dir != "/" {
			parent = filepath.Join(root, filepath.FromSlash(dir))
		}
		info, err := os.Lstat(parent)
		if err == nil {
			if info.ModTime().After(at) {
				at = info.ModTime()
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || parent == root {
			return time.Time{}, err
		}
	}
	if index != "" {
		if info, err := os.Lstat(index); err == nil && info.ModTime().After(at) {
			at = info.ModTime()
		}
	}
	return at, nil
}

// releaseIdleCheckout gives up what the checkout holds, sets its route pending
// with both slots cleared, and owes the generations the route named to the
// sweep. It reports whether the route was released.
//
// A live coordinator is stopped first: it would rebuild the cleared route on
// its next cycle. A parked record is drained only after the flip succeeds, so
// a refused flip leaves it parked.
//
// A use that resumed the checkout while its working tree was being sampled
// wins: its coordinator serves the route being given up.
func (l *CheckoutLifecycle) releaseIdleCheckout(ctx context.Context, checkout store_sqlite.Checkout, idleFor time.Duration, held idleHoldings) bool {
	route, found, err := l.catalog.GetCheckoutRoute(ctx, checkout.CheckoutID)
	if err != nil {
		return false
	}
	if !found || route.State != store_sqlite.RouteActive ||
		(route.CommitGenerationID <= 0 && route.DirtyGenerationID <= 0) {
		// Nothing routed to release, but a loop or parked caches idle past
		// the release interval are still given back.
		if held.coordinator != nil || held.parked {
			l.stopCoordinator(checkout.CheckoutID, checkout.Incarnation, false)
		}
		return false
	}
	live := held.coordinator != nil
	if !live && l.checkoutInUseAgain(checkout.CheckoutID) {
		return false
	}
	if live {
		// Its owed retirements move to the lifecycle.
		l.stopCoordinator(checkout.CheckoutID, checkout.Incarnation, false)
	}
	err = l.catalog.FlipCheckoutRoute(ctx, store_sqlite.FlipCheckoutRouteRequest{
		CheckoutID: checkout.CheckoutID, GraphID: route.GraphID,
		CommitGenerationID: 0, DirtyGenerationID: 0,
		State: store_sqlite.RoutePending, ExpectedRouteEpoch: route.RouteEpoch,
	})
	if err != nil {
		// A cycle moved the route first (it was not idle after all), or the
		// catalog refused: nothing was released.
		l.logger.Info("checkout lifecycle: idle release of a checkout refused",
			zap.String("checkout", checkout.CheckoutID), zap.Error(err))
		return false
	}
	if !live {
		// Drains a parked record and revokes its searcher slot.
		l.stopCoordinator(checkout.CheckoutID, checkout.Incarnation, false)
	}
	owed := []int64{route.CommitGenerationID}
	if route.DirtyGenerationID > 0 && route.DirtyGenerationID != route.CommitGenerationID {
		owed = append(owed, route.DirtyGenerationID)
	}
	l.oweRetirement(owed...)
	l.logger.Info("checkout lifecycle: idle checkout's layers released",
		zap.String("checkout", checkout.CheckoutID), zap.Duration("idle", idleFor),
		zap.Int64("commit_generation", route.CommitGenerationID), zap.Int64("dirty_generation", route.DirtyGenerationID))
	return true
}

// checkoutInUseAgain reports a coordinator registered or being built for a
// checkout.
func (l *CheckoutLifecycle) checkoutInUseAgain(checkoutID string) bool {
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	if l.coordinators[checkoutID] != nil {
		return true
	}
	_, activating := l.coordinatorActivating[checkoutID]
	return activating
}
