//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// The restart case the in-memory record got wrong: a checkout whose persisted
// last use is eight days old is released after the start grace, and kept
// inside it; a persisted recent use keeps it even when its generations are old.
func TestIdleReleaseUsesPersistedLastUse(t *testing.T) {
	ctx := context.Background()
	t.Run("eight days old", func(t *testing.T) {
		f := newCoordinatorFixture(t)
		coordinatorReconcile(t, chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{}))
		eightDays := time.Now().Add(-8 * 24 * time.Hour)
		backdateCheckoutGenerations(t, f, eightDays)
		if _, err := f.catalog.RecordCheckoutUse(ctx, map[string]int64{f.checkoutID: eightDays.Unix()}); err != nil {
			t.Fatal(err)
		}
		inGrace := idleRestartedLifecycle(f, time.Now().Add(-5*time.Minute))
		if released, err := inGrace.ReleaseIdleCheckouts(ctx); err != nil || len(released) != 0 {
			t.Fatalf("inside the start grace: released %v (%v), want nothing", released, err)
		}
		restarted := idleRestartedLifecycle(f, time.Now().Add(-time.Hour))
		released, err := restarted.ReleaseIdleCheckouts(ctx)
		if err != nil || !slices.Equal(released, []string{f.checkoutID}) {
			t.Fatalf("an hour after a restart: released %v (%v), want the checkout idle for eight days", released, err)
		}
	})
	t.Run("used yesterday", func(t *testing.T) {
		f := newCoordinatorFixture(t)
		coordinatorReconcile(t, chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{}))
		backdateCheckoutGenerations(t, f, time.Now().Add(-8*24*time.Hour))
		yesterday := time.Now().Add(-24 * time.Hour)
		if _, err := f.catalog.RecordCheckoutUse(ctx, map[string]int64{f.checkoutID: yesterday.Unix()}); err != nil {
			t.Fatal(err)
		}
		restarted := idleRestartedLifecycle(f, time.Now().Add(-time.Hour))
		if released, err := restarted.ReleaseIdleCheckouts(ctx); err != nil || len(released) != 0 {
			t.Fatalf("released %v (%v), want nothing: the persisted use is a day old", released, err)
		}
		if route := f.route(); route.State != store_sqlite.RouteActive {
			t.Fatalf("route %+v, want it untouched", route)
		}
	})
}

// A thousand selections of one checkout within a minute write its last use
// once.
func TestLastUsedAtWriteCoalescing(t *testing.T) {
	f := newCoordinatorFixture(t)
	start := time.Now()
	at := start
	l := newGenerationRetirementLifecycle(f.store, start)
	l.now = func() time.Time { return at }
	before := viewmetrics.Read().Flat()[viewmetrics.CheckoutUseWritesTotal]
	for i := range 1000 {
		at = start.Add(time.Duration(i) * 50 * time.Millisecond) // 50 s in all
		l.NoteCheckoutUse(f.checkoutID, "test")
		if i%100 == 0 {
			if err := l.flushCheckoutUse(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := l.flushCheckoutUse(context.Background()); err != nil {
		t.Fatal(err)
	}
	if writes := viewmetrics.Read().Flat()[viewmetrics.CheckoutUseWritesTotal] - before; writes != 1 {
		t.Fatalf("%d last-use writes for 1000 selections in 50 s, want 1", writes)
	}
	uses, err := f.catalog.ListCheckoutUse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := uses[f.checkoutID].LastUsedAt; got != start.Unix() {
		t.Fatalf("persisted last use %d, want the first selection %d", got, start.Unix())
	}
	// A selection a minute after the persisted one is written.
	at = start.Add(61 * time.Second)
	l.NoteCheckoutUse(f.checkoutID, "test")
	if err := l.flushCheckoutUse(context.Background()); err != nil {
		t.Fatal(err)
	}
	if writes := viewmetrics.Read().Flat()[viewmetrics.CheckoutUseWritesTotal] - before; writes != 2 {
		t.Fatalf("%d last-use writes after a selection past the minute, want 2", writes)
	}
}

// Given a checkout in use whose recorded use is old, and a store that another
// write holds, when the idle passes run, then they neither queue behind that
// write nor release the checkout, and after ten minutes the use is written.
func TestLastUseGivesWayToABusyStore(t *testing.T) {
	t.Setenv("GORTEX_IDLE_CHECKOUT_MINUTES", "5")
	f := newCoordinatorFixture(t)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	old := time.Now().Add(-8 * 24 * time.Hour)
	backdateCheckoutGenerations(t, f, old)
	if _, err := f.catalog.RecordCheckoutUse(ctx, map[string]int64{f.checkoutID: old.Unix()}); err != nil {
		t.Fatal(err)
	}
	recorded := func() int64 {
		uses, err := f.catalog.ListCheckoutUse(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return uses[f.checkoutID].LastUsedAt
	}

	holding, released, writer := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	release := sync.OnceFunc(func() { close(released) })
	defer release()
	restore := f.store.SetBatchWriteHookForTest(func(int, int) error {
		close(holding)
		<-released
		return nil
	})
	defer restore()
	go func() {
		writer <- f.store.AddBatchChecked([]*graph.Node{{ID: "other/a.go::A", Name: "A", Kind: graph.KindFunction, FilePath: "other/a.go", RepoPrefix: "other"}}, nil)
	}()
	<-holding

	l := idleLifecycle(t, f, c, 0)
	start := time.Now().Add(3 * time.Hour)
	at := start
	l.now = func() time.Time { return at }
	for minute := range 10 {
		at = start.Add(time.Duration(minute) * time.Minute)
		l.NoteCheckoutUse(f.checkoutID, "test")
		if given, err := l.ReleaseIdleCheckouts(ctx); err != nil || len(given) != 0 {
			t.Fatalf("minute %d: released %v (%v), want nothing: the checkout is in use", minute, given, err)
		}
		// A release stops the build loop first and then waits for the writer.
		if !l.coordinatorRegistered(f.checkoutID) {
			t.Fatalf("minute %d: the build loop was stopped, want it kept: the checkout is in use", minute)
		}
		if got := recorded(); got != old.Unix() {
			t.Fatalf("minute %d: recorded use %d, want it to give way to the running write", minute, got)
		}
	}

	at = start.Add(10 * time.Minute)
	l.NoteCheckoutUse(f.checkoutID, "test")
	passed := make(chan error, 1)
	go func() {
		_, err := l.ReleaseIdleCheckouts(ctx)
		passed <- err
	}()
	select {
	case err := <-passed:
		t.Fatalf("after ten minutes the pass did not queue for its turn (%v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-writer; err != nil {
		t.Fatal(err)
	}
	if err := <-passed; err != nil {
		t.Fatal(err)
	}
	if got := recorded(); got != at.Unix() {
		t.Fatalf("recorded use %d after ten minutes, want %d", got, at.Unix())
	}
	if route := f.route(); route.State != store_sqlite.RouteActive {
		t.Fatalf("route %+v, want it untouched", route)
	}
}

// Parking keeps the route and the reuse caches and stops the loop; reselecting
// an unchanged tree builds nothing; switching branch while parked builds.
func TestParkReselectReusesLayers(t *testing.T) {
	t.Run("unchanged tree", func(t *testing.T) {
		f := newCoordinatorFixture(t)
		c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
		builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 1\n}\n")
		coordinatorReconcile(t, c)
		before := f.route()
		l := idleLifecycle(t, f, c, 3*time.Hour)
		released, err := l.ReleaseIdleCheckouts(context.Background())
		if err != nil || len(released) != 0 {
			t.Fatalf("released %v (%v), want a park, not a release", released, err)
		}
		if !l.checkoutParked(f.checkoutID) || l.hasRegisteredCoordinator(f.checkoutID) {
			t.Fatalf("parked=%v registered=%v, want parked and unregistered",
				l.checkoutParked(f.checkoutID), l.hasRegisteredCoordinator(f.checkoutID))
		}
		if after := f.route(); after != before {
			t.Fatalf("the park touched the route: %+v, want %+v", after, before)
		}
		if slices.Contains(l.owedGenerations(), before.CommitGenerationID) {
			t.Fatalf("the parked commit layer %d was owed to the sweep", before.CommitGenerationID)
		}
		checkout, _, err := f.catalog.GetCheckout(context.Background(), f.checkoutID)
		if err != nil {
			t.Fatal(err)
		}
		layers := l.claimParkedCheckout(checkout)
		if layers == nil || layers.routedDirty != before.DirtyGenerationID {
			t.Fatalf("claimed %+v, want the parked caches with routed dirty %d", layers, before.DirtyGenerationID)
		}
		if l.checkoutParked(f.checkoutID) {
			t.Fatal("the record survived its claim")
		}
		reselected := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{parked: layers})
		cycle := coordinatorReconcile(t, reselected)
		if cycle.CommitBuilt || cycle.DirtyBuilt {
			t.Fatalf("reselecting an unchanged tree built (commit=%v dirty=%v), want 0 builds", cycle.CommitBuilt, cycle.DirtyBuilt)
		}
		if after := f.route(); after.CommitGenerationID != before.CommitGenerationID || after.DirtyGenerationID != before.DirtyGenerationID {
			t.Fatalf("reselected route %+v, want the parked generations of %+v", after, before)
		}
	})
	t.Run("branch switched while parked", func(t *testing.T) {
		f := newCoordinatorFixture(t)
		c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
		coordinatorReconcile(t, c)
		l := parkedLifecycle(t, f, c)
		f.commitTreeB()
		checkout, _, err := f.catalog.GetCheckout(context.Background(), f.checkoutID)
		if err != nil {
			t.Fatal(err)
		}
		reselected := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{parked: l.claimParkedCheckout(checkout)})
		if cycle := coordinatorReconcile(t, reselected); !cycle.CommitBuilt {
			t.Fatalf("a branch switched while parked did not build its commit layer: %+v", cycle)
		}
	})
}

// The sweep keeps what a parked record holds; a release gives it all back.
func TestParkedRoutedDirtySurvivesSweep(t *testing.T) {
	f := newCoordinatorFixture(t)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 2\n}\n")
	before := coordinatorReconcile(t, c)
	if before.DirtyGenerationID <= 0 {
		t.Fatalf("fixture: no working-tree layer: %+v", before)
	}
	l := parkedLifecycle(t, f, c)
	protected := l.addParkedRetained(nil, l.clock())
	for _, id := range []int64{before.CommitGenerationID, before.DirtyGenerationID} {
		if _, ok := protected[id]; !ok {
			t.Fatalf("generation %d is not retained while parked: %v", id, protected)
		}
	}
	for range 3 {
		if _, _, err := l.SweepDeferredRetirements(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if row, found := f.generation(before.DirtyGenerationID); !found || row.State != store_sqlite.ViewGenerationReady {
		t.Fatalf("the parked routed working-tree layer %d is %+v (found=%v), want ready", before.DirtyGenerationID, row, found)
	}
	// Release: past the release interval, from the parked record.
	future := time.Now().Add(8 * 24 * time.Hour)
	l.now = func() time.Time { return future }
	l.idle.scanned = time.Time{}
	released, err := l.ReleaseIdleCheckouts(context.Background())
	if err != nil || !slices.Equal(released, []string{f.checkoutID}) {
		t.Fatalf("released %v (%v), want the parked checkout", released, err)
	}
	if l.checkoutParked(f.checkoutID) {
		t.Fatal("a released checkout is still parked")
	}
	owed := l.owedGenerations()
	for _, id := range []int64{before.CommitGenerationID, before.DirtyGenerationID} {
		if !slices.Contains(owed, id) {
			t.Fatalf("generation %d is not owed after the release: %v", id, owed)
		}
	}
}

// Every teardown of a parked checkout drains its record: nothing it held is
// left unowed.
func TestParkedRecordDrainedByEveryTeardown(t *testing.T) {
	cases := []struct {
		name     string
		teardown func(l *CheckoutLifecycle, f *coordinatorFixture)
	}{
		{"stop with the incarnation (release, purge, promotion, rehome)", func(l *CheckoutLifecycle, f *coordinatorFixture) {
			l.stopCoordinator(f.checkoutID, "incarnation-worktree", false)
		}},
		{"stop without one (reconcile of a checkout no longer ready)", func(l *CheckoutLifecycle, f *coordinatorFixture) {
			l.stopCoordinator(f.checkoutID, "", false)
		}},
		{"drop (a primary change)", func(l *CheckoutLifecycle, f *coordinatorFixture) {
			l.dropCoordinator(f.checkoutID)
		}},
		{"repository close", func(l *CheckoutLifecycle, f *coordinatorFixture) {
			l.closeRepositoryCoordinators(builderRepoPrefix)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
			cycle := coordinatorReconcile(t, c)
			l := parkedLifecycle(t, f, c)
			tc.teardown(l, f)
			if l.checkoutParked(f.checkoutID) {
				t.Fatal("the parked record survived the teardown")
			}
			if !slices.Contains(l.owedGenerations(), cycle.CommitGenerationID) {
				t.Fatalf("the parked commit layer %d is not owed after the teardown", cycle.CommitGenerationID)
			}
		})
	}
	t.Run("a teardown of another incarnation keeps it", func(t *testing.T) {
		f := newCoordinatorFixture(t)
		c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
		coordinatorReconcile(t, c)
		l := parkedLifecycle(t, f, c)
		l.stopCoordinator(f.checkoutID, "incarnation-older", false)
		if !l.checkoutParked(f.checkoutID) {
			t.Fatal("a teardown fenced to another incarnation drained the record")
		}
	})
}

// A use that arrives while the coordinator is closing activates the checkout
// as soon as the park has finished.
func TestUseDuringParkActivatesAfterPark(t *testing.T) {
	f := newCoordinatorFixture(t)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	l := idleLifecycle(t, f, c, time.Hour)
	core, observed := observer.New(zap.DebugLevel)
	l.logger = zap.New(core)
	// The activation itself needs a whole daemon; a cancelled transition
	// context ends it at its first catalog read, after it was started.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	l.transitionCtx = cancelled
	l.parkBarrier = func() { l.NoteCheckoutUse(f.checkoutID, "test") }
	if !l.parkCoordinator(context.Background(), f.checkoutID, c, viewmetrics.ParkReasonIdle) {
		t.Fatal("the park was refused")
	}
	l.coordinatorStartWG.Wait()
	activations := observed.FilterMessage("checkout lifecycle: activating a dormant checkout on demand").All()
	if len(activations) != 1 {
		t.Fatalf("%d activations after a use during the park, want 1", len(activations))
	}
	if reason := activations[0].ContextMap()["reason"]; reason != "parked checkout used while parking" {
		t.Fatalf("activation reason %v", reason)
	}
}

// The primary, a checkout that is not automatic, a busy one and one with a
// recent uncommitted edit are never parked or released.
func TestIdleNeverParksOrReleasesProtectedCheckouts(t *testing.T) {
	now := time.Now()
	automatic := store_sqlite.Checkout{CheckoutID: "c", EffectiveMode: store_sqlite.CheckoutModeAutomatic}
	idle := idleCheckoutInput{Checkout: automatic, LastUse: now.Add(-30 * 24 * time.Hour)}
	held := idleHoldings{coordinator: &CheckoutCoordinator{}, routed: true}
	settings := resolveIdleSettings(IdleCheckoutConfig{}, func(string) string { return "" })
	cases := []struct {
		name   string
		mutate func(*idleCheckoutInput)
		reason string
	}{
		{"primary", func(in *idleCheckoutInput) { in.Primary = true }, idleKeepPrimary},
		{"dedicated", func(in *idleCheckoutInput) { in.Checkout.EffectiveMode = store_sqlite.CheckoutModeDedicated }, idleKeepNotAutomatic},
		{"busy", func(in *idleCheckoutInput) { in.Busy = true }, idleKeepBusy},
		{"edited an hour ago", func(in *idleCheckoutInput) { in.NewestUncommitted = now.Add(-time.Hour) }, idleKeepRecentEdits},
	}
	for _, tc := range cases {
		in := idle
		tc.mutate(&in)
		if action, reason := decideIdleAction(in, held, settings, time.Hour, now); action != idleKeep || reason != tc.reason {
			t.Errorf("%s: action=%d reason=%s, want keep %s", tc.name, action, reason, tc.reason)
		}
	}
	if action, _ := decideIdleAction(idle, held, settings, time.Hour, now); action != idleRelease {
		t.Fatalf("control: an idle checkout is not released (action %d)", action)
	}
	in := idle
	in.LastUse = now.Add(-3 * time.Hour)
	if action, _ := decideIdleAction(in, held, settings, time.Hour, now); action != idlePark {
		t.Fatalf("control: a coordinator idle for three hours is not parked (action %d)", action)
	}
	if action, reason := decideIdleAction(in, held, settings, 5*time.Minute, now); action != idleKeep || reason != idleKeepStartGrace {
		t.Fatalf("inside the start grace: action=%d reason=%s, want keep %s", action, reason, idleKeepStartGrace)
	}
	if action, reason := decideIdleAction(idle, idleHoldings{}, settings, time.Hour, now); action != idleKeep || reason != idleKeepNothingHeld {
		t.Fatalf("holding nothing: action=%d reason=%s, want keep %s", action, reason, idleKeepNothingHeld)
	}
}

// A scan pass stops at its budget and the next one starts where it stopped.
func TestIdleScanIsBounded(t *testing.T) {
	f := newCoordinatorFixture(t)
	ctx := context.Background()
	var siblings []string
	for _, name := range []string{"bound-a", "bound-b", "bound-c"} {
		siblings = append(siblings, f.siblingCheckout(name))
	}
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	cycle := coordinatorReconcile(t, c)
	// A routed slot is what makes a checkout with no coordinator worth
	// sampling; the fixture's commit layer stands in for each sibling's.
	for _, id := range siblings {
		err := f.catalog.UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
			CheckoutID: id, GraphID: f.graphID, CommitGenerationID: cycle.CommitGenerationID, State: store_sqlite.RouteActive,
		})
		if err != nil {
			t.Fatalf("route of %s: %v", id, err)
		}
	}
	backdateCheckoutGenerations(t, f, time.Now().Add(-8*24*time.Hour))
	l := idleRestartedLifecycle(f, time.Now().Add(-8*24*time.Hour))
	l.idleScanBudget = 50 * time.Millisecond
	var sampled []string
	l.idleSample = func(ctx context.Context, checkout store_sqlite.Checkout) (gitstate.DirtySnapshot, error) {
		sampled = append(sampled, checkout.CheckoutID)
		<-ctx.Done() // a sample slower than the whole budget
		return gitstate.DirtySnapshot{}, ctx.Err()
	}
	if _, err := l.ReleaseIdleCheckouts(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sampled) != 1 {
		t.Fatalf("one pass sampled %v, want exactly one checkout before its budget ran out", sampled)
	}
	l.idle.scanned = time.Time{}
	if _, err := l.ReleaseIdleCheckouts(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sampled) != 2 || sampled[1] == sampled[0] {
		t.Fatalf("the second pass sampled %v, want it to start past the first pass's checkout", sampled)
	}
}

// Release precedence: MINUTES, then DAYS, then the config, then the default;
// parking: the config, then the default; zero disables either.
func TestIdleSettingsPrecedence(t *testing.T) {
	five, three, zero := 5, 3, 0
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	cases := []struct {
		name          string
		cfg           IdleCheckoutConfig
		env           map[string]string
		park, release time.Duration
	}{
		{"defaults", IdleCheckoutConfig{}, nil, 120 * time.Minute, 7 * 24 * time.Hour},
		{"config", IdleCheckoutConfig{CoordinatorMinutes: &five, CheckoutDays: &three}, nil, 5 * time.Minute, 3 * 24 * time.Hour},
		{"days env over config", IdleCheckoutConfig{CheckoutDays: &three}, map[string]string{"GORTEX_IDLE_CHECKOUT_DAYS": "1"}, 120 * time.Minute, 24 * time.Hour},
		{"minutes env over days env", IdleCheckoutConfig{CheckoutDays: &three}, map[string]string{"GORTEX_IDLE_CHECKOUT_DAYS": "1", "GORTEX_IDLE_CHECKOUT_MINUTES": "2"}, 120 * time.Minute, 2 * time.Minute},
		{"zero disables", IdleCheckoutConfig{CoordinatorMinutes: &zero, CheckoutDays: &zero}, nil, 0, 0},
		{"garbage is ignored", IdleCheckoutConfig{}, map[string]string{"GORTEX_IDLE_CHECKOUT_MINUTES": "soon", "GORTEX_IDLE_CHECKOUT_DAYS": "-1"}, 120 * time.Minute, 7 * 24 * time.Hour},
	}
	for _, tc := range cases {
		s := resolveIdleSettings(tc.cfg, env(tc.env))
		if s.parkAfter != tc.park || s.releaseAfter != tc.release {
			t.Errorf("%s: park=%v release=%v, want %v %v", tc.name, s.parkAfter, s.releaseAfter, tc.park, tc.release)
		}
	}
	s := resolveIdleSettings(IdleCheckoutConfig{CoordinatorMinutes: &five}, env(nil))
	if s.grace() != 5*time.Minute || s.scanEvery() != 150*time.Second {
		t.Fatalf("a 5-minute park interval: grace=%v scan=%v, want 5m and 2m30s", s.grace(), s.scanEvery())
	}
	if d := resolveIdleSettings(IdleCheckoutConfig{}, env(nil)); d.grace() != 10*time.Minute || d.scanEvery() != staleBaseReleaseAfter {
		t.Fatalf("defaults: grace=%v scan=%v, want 10m and 15m", d.grace(), d.scanEvery())
	}
}

// hasRegisteredCoordinator reports whether the registry holds a coordinator
// for the checkout.
func (l *CheckoutLifecycle) hasRegisteredCoordinator(checkoutID string) bool {
	l.coordMu.Lock()
	defer l.coordMu.Unlock()
	_, ok := l.coordinators[checkoutID]
	return ok
}
