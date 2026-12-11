package indexer

import (
	"context"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestResolveCoordinatorCap(t *testing.T) {
	const gib = int64(1) << 30
	cases := []struct {
		name    string
		limits  CoordinatorLimits
		runtime int64
		host    uint64
		cgroup  uint64
		want    coordinatorCap
	}{
		{"configured cap wins", CoordinatorLimits{MaxLive: 3, MemoryBudget: 64 * gib}, 8 * gib, 64 << 30, 0,
			coordinatorCap{Max: 3, Source: "config"}},
		{"configured cap may exceed the ceiling", CoordinatorLimits{MaxLive: 40}, 0, 0, 0,
			coordinatorCap{Max: 40, Source: "config"}},
		{"configured budget", CoordinatorLimits{MemoryBudget: 3 * gib}, 8 * gib, 64 << 30, 0,
			coordinatorCap{Max: 6, Budget: 3 * gib, Source: "budget"}},
		{"half the finite runtime limit", CoordinatorLimits{}, 8 * gib, 64 << 30, 0,
			coordinatorCap{Max: 8, Budget: 4 * gib, Source: "memory_limit"}},
		{"no runtime limit: a quarter of host memory, clamped", CoordinatorLimits{}, math.MaxInt64, 16 << 30, 0,
			coordinatorCap{Max: 4, Budget: 2 * gib, Source: "host_memory"}},
		{"a large host is clamped to the standing ceiling", CoordinatorLimits{}, 0, 256 << 30, 0,
			coordinatorCap{Max: 8, Budget: 4 * gib, Source: "host_memory"}},
		{"a lower cgroup limit wins over host memory", CoordinatorLimits{}, 0, 64 << 30, 8 << 30,
			coordinatorCap{Max: 2, Budget: 1 * gib, Source: "host_memory"}},
		{"a small host is floored", CoordinatorLimits{}, 0, 2 << 30, 0,
			coordinatorCap{Max: coordinatorCapFloor, Budget: gib / 2, Source: "host_memory"}},
		{"a huge budget is clamped to the ceiling", CoordinatorLimits{MemoryBudget: 1 << 40}, 0, 0, 0,
			coordinatorCap{Max: coordinatorCapCeil, Budget: 1 << 40, Source: "budget"}},
		{"no memory figure at all", CoordinatorLimits{}, 0, 0, 0,
			coordinatorCap{Max: coordinatorCapCeil, Source: "unknown"}},
		{"negative values are unset", CoordinatorLimits{MaxLive: -1, MemoryBudget: -5}, 8 * gib, 0, 0,
			coordinatorCap{Max: 8, Budget: 4 * gib, Source: "memory_limit"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveCoordinatorCap(tc.limits, tc.runtime, tc.host, tc.cgroup))
		})
	}
}

func TestChooseParkVictims(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	protect := coordinatorParkProtect
	all := func(string) bool { return true }
	ids := func(victims []parkCandidate) []string {
		out := make([]string, 0, len(victims))
		for _, v := range victims {
			out = append(out, v.CheckoutID)
		}
		return out
	}
	cands := []parkCandidate{
		{CheckoutID: "recent", LastUse: ago(30 * time.Second)},
		{CheckoutID: "old", LastUse: ago(time.Hour)},
		{CheckoutID: "older-busy", LastUse: ago(2 * time.Hour), Busy: "cycle"},
		{CheckoutID: "mid", LastUse: ago(10 * time.Minute)},
		{CheckoutID: "b-tie", LastUse: ago(20 * time.Minute)},
		{CheckoutID: "a-tie", LastUse: ago(20 * time.Minute)},
	}

	victims, short := chooseParkVictims(cands, 2, protect, now, all)
	assert.Equal(t, []string{"old", "a-tie"}, ids(victims), "least recently used first, busy skipped")
	assert.Zero(t, short)

	victims, short = chooseParkVictims(cands, 10, protect, now, all)
	assert.Equal(t, []string{"old", "a-tie", "b-tie", "mid"}, ids(victims), "recent and busy are never chosen")
	assert.Equal(t, 6, short)

	notReady := func(id string) bool { return id != "old" }
	victims, _ = chooseParkVictims(cands, 1, protect, now, notReady)
	assert.Equal(t, []string{"a-tie"}, ids(victims), "a route that is not ready is skipped")

	victims, short = chooseParkVictims(cands, 0, protect, now, all)
	assert.Empty(t, victims)
	assert.Zero(t, short)

	edge := []parkCandidate{{CheckoutID: "edge", LastUse: ago(protect)}}
	victims, _ = chooseParkVictims(edge, 1, protect, now, all)
	assert.Equal(t, []string{"edge"}, ids(victims), "protection ends exactly at the protect interval")

	var asked []string
	recording := func(id string) bool { asked = append(asked, id); return true }
	chooseParkVictims(cands, 1, protect, now, recording)
	assert.Equal(t, []string{"old"}, asked, "routes are read only for the candidates actually chosen")
}

// capTestLifecycle is a bare lifecycle with parking on at a configured cap,
// a fixed clock, and the park seams standing in for the park primitive: a park
// removes the coordinator from the registry and records it.
type capTestLifecycle struct {
	*CheckoutLifecycle
	mu       sync.Mutex
	parked   []string
	lastUse  map[string]time.Time
	clockNow time.Time
}

func newCapTestLifecycle(t *testing.T, maxLive int) *capTestLifecycle {
	t.Helper()
	tl := &capTestLifecycle{lastUse: map[string]time.Time{}, clockNow: time.Unix(2_000_000, 0)}
	l := &CheckoutLifecycle{
		logger:                zap.NewNop(),
		now:                   func() time.Time { return tl.clockNow },
		coordinators:          map[string]*CheckoutCoordinator{},
		coordinatorActivating: map[string]struct{}{},
		started:               map[string][]*CheckoutCoordinator{},
	}
	l.parking.limits = CoordinatorLimits{Parking: true, MaxLive: maxLive}
	l.parking.wake = make(chan struct{}, 1)
	l.parking.routeReady = func(context.Context, string) bool { return true }
	l.parking.lastUse = func(id string) time.Time {
		tl.mu.Lock()
		defer tl.mu.Unlock()
		return tl.lastUse[id]
	}
	l.parking.park = func(_ context.Context, id string, expected *CheckoutCoordinator, reason string) bool {
		l.coordMu.Lock()
		if l.coordinators[id] != expected {
			l.coordMu.Unlock()
			return false
		}
		delete(l.coordinators, id)
		l.coordMu.Unlock()
		tl.mu.Lock()
		tl.parked = append(tl.parked, id+":"+reason)
		tl.mu.Unlock()
		return true
	}
	tl.CheckoutLifecycle = l
	return tl
}

// add registers a bare coordinator last used `ago` before the clock.
func (tl *capTestLifecycle) add(id string, ago time.Duration) *CheckoutCoordinator {
	c := &CheckoutCoordinator{checkoutID: id}
	tl.coordMu.Lock()
	tl.coordinators[id] = c
	tl.coordMu.Unlock()
	tl.mu.Lock()
	tl.lastUse[id] = tl.clockNow.Add(-ago)
	tl.mu.Unlock()
	return c
}

func (tl *capTestLifecycle) parkedIDs() []string {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return slices.Clone(tl.parked)
}

func TestCoordinatorCapParksLeastRecentlyUsedIdleCheckout(t *testing.T) {
	tl := newCapTestLifecycle(t, 2)
	tl.add("a", 10*time.Minute)
	tl.add("b", time.Hour)
	tl.add("c", 5*time.Minute)

	parked := tl.parkOverCap(context.Background())
	assert.Equal(t, []string{"b"}, parked)
	assert.Equal(t, []string{"b:" + parkReasonCap}, tl.parkedIDs())
	assert.Equal(t, 2, tl.liveCoordinators(""), "live is back at the cap")

	assert.Empty(t, tl.parkOverCap(context.Background()), "at the cap nothing more is parked")
}

func TestCoordinatorCapNeverParksRecentCall(t *testing.T) {
	tl := newCapTestLifecycle(t, 2)
	tl.add("a", 10*time.Second)
	tl.add("b", 20*time.Second)
	tl.add("c", 30*time.Second)

	assert.Empty(t, tl.parkOverCap(context.Background()), "every checkout served a call inside the protection")
	assert.Equal(t, 3, tl.liveCoordinators(""), "admission was not refused: the daemon runs over the cap")
	assert.True(t, tl.parking.overCap.Load())

	tl.clockNow = tl.clockNow.Add(coordinatorParkProtect)
	assert.Equal(t, []string{"c"}, tl.parkOverCap(context.Background()), "once protection ends the oldest goes")
	assert.False(t, tl.parking.overCap.Load())
}

func TestCoordinatorCapNeverParksBusyCoordinator(t *testing.T) {
	tl := newCapTestLifecycle(t, 1)
	old := time.Hour

	wake := tl.add("wake", old)
	wake.signal = make(chan struct{}, 1)
	wake.signal <- struct{}{}

	cycle := tl.add("cycle", old)
	cycle.cycleMu.Lock()
	defer cycle.cycleMu.Unlock()

	text := tl.add("text", old)
	text.textMu.Lock()
	defer text.textMu.Unlock()

	mutation := tl.add("mutation", old)
	mutation.sourceMutations = 1

	refresh := tl.add("refresh", old)
	refresh.refreshWaiters = map[uint64]*checkoutRefreshRequest{1: nil}

	heal := tl.add("heal", old)
	heal.racyHeal.done = make(chan struct{})

	tl.add("idle", 2*time.Minute+old)

	for id, want := range map[string]string{
		"wake": "wake_pending", "cycle": "cycle", "text": "text_build",
		"mutation": "source_mutation", "refresh": "refresh_waiter", "heal": "racy_heal", "idle": "",
	} {
		tl.coordMu.Lock()
		c := tl.coordinators[id]
		tl.coordMu.Unlock()
		assert.Equal(t, want, c.capBusy(), id)
	}

	assert.Equal(t, []string{"idle"}, tl.parkOverCap(context.Background()),
		"only the idle coordinator is parkable; the rest keep the daemon over the cap")
	assert.True(t, tl.parking.overCap.Load())
}

func TestCoordinatorCapCountsActivationsInFlight(t *testing.T) {
	tl := newCapTestLifecycle(t, 2)
	tl.add("a", time.Hour)
	tl.add("b", 10*time.Minute)
	tl.coordMu.Lock()
	tl.coordinatorActivating["incoming"] = struct{}{}
	tl.coordMu.Unlock()

	assert.Equal(t, []string{"a"}, tl.parkOverCap(context.Background()),
		"room is made for the coordinator being built before it installs")
}

func TestCoordinatorCapSkipsRouteThatIsNotReady(t *testing.T) {
	tl := newCapTestLifecycle(t, 1)
	tl.add("pending", time.Hour)
	tl.add("ready", 10*time.Minute)
	tl.parking.routeReady = func(_ context.Context, id string) bool { return id != "pending" }

	assert.Equal(t, []string{"ready"}, tl.parkOverCap(context.Background()),
		"a pending route has nothing left to finish it once parked")
}

func TestCoordinatorParkingOffIsInert(t *testing.T) {
	tl := newCapTestLifecycle(t, 1)
	tl.parking.limits.Parking = false
	tl.add("a", time.Hour)
	b := tl.add("b", time.Hour)
	b.textLive.Store(true)
	b.noteTextUse(tl.clockNow.Add(-time.Hour))

	tl.capWakeParker()
	assert.Len(t, tl.parking.wake, 0, "a disabled cap is never woken")
	assert.Empty(t, tl.parkOverCap(context.Background()))
	assert.Zero(t, tl.releaseCheckoutSearchers())
	tl.capPass(context.Background())
	assert.Empty(t, tl.parkedIDs())
	assert.True(t, b.textLive.Load())
}

func TestCapWakeParkerCoalesces(t *testing.T) {
	tl := newCapTestLifecycle(t, 1)
	tl.capWakeParker()
	tl.capWakeParker()
	assert.Len(t, tl.parking.wake, 1)

	var bare CheckoutLifecycle
	bare.parking.limits.Parking = true
	bare.capWakeParker() // nil wake channel: must not block
}

func TestCoordinatorCapIsPublishedOnce(t *testing.T) {
	viewmetrics.Reset()
	tl := newCapTestLifecycle(t, 3)
	assert.Equal(t, coordinatorCap{Max: 3, Source: "config"}, tl.coordinatorCap())
	tl.parking.limits.MaxLive = 9
	assert.Equal(t, 3, tl.coordinatorCap().Max, "resolved once")
	assert.Equal(t, int64(3), viewmetrics.Read().Gauges[viewmetrics.CoordinatorCap])
}

// The cap parks only a checkout whose route serves both slots, and parking
// leaves that route as it was, so a read of the parked checkout is the
// published view and never the base corpus, even with an unpublished edit on
// disk. park seam: the park below is dropCoordinator, which keeps the route on
// main; when the park primitive lands the seam goes and this test parks
// through it.
func TestCapParkKeepsTheRoutedViewForAnUnpublishedEdit(t *testing.T) {
	f := newCoordinatorFixture(t)
	c := chainCoordinatorOn(t, f, CheckoutCoordinatorConfig{})
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 1\n}\n")
	coordinatorReconcile(t, c)
	// The inert coordinator's loop is stopped, so a wake a cycle left in its
	// buffer is nobody's work; drain it so it does not read as busy.
	select {
	case <-c.signal:
	default:
	}
	before := f.route()
	require.True(t, graphview.RouteReady(before), "fixture: the route must serve both slots: %+v", before)

	started := time.Now()
	l := newGenerationRetirementLifecycle(f.store, started)
	l.leases = f.leases
	l.coordinators = map[string]*CheckoutCoordinator{
		f.checkoutID: c,
		"protected":  {checkoutID: "protected"},
	}
	l.parking.limits = CoordinatorLimits{Parking: true, MaxLive: 1}
	uses := map[string]time.Time{f.checkoutID: started.Add(-time.Hour), "protected": started}
	l.parking.lastUse = func(id string) time.Time { return uses[id] }
	l.parking.park = func(_ context.Context, id string, expected *CheckoutCoordinator, _ string) bool {
		l.coordMu.Lock()
		current := l.coordinators[id]
		l.coordMu.Unlock()
		if current != expected {
			return false
		}
		l.dropCoordinator(id)
		return true
	}

	assert.Equal(t, []string{f.checkoutID}, l.parkOverCap(context.Background()),
		"the route-ready idle checkout is parked through the real catalog route check")
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\n\nfunc Helper() {\n\t_ = 2\n}\n")

	assert.Equal(t, before, f.route(), "parking left the route row as it was")
	materializer := &graphview.Materializer{Store: f.store, Catalog: f.catalog, Leases: f.leases}
	view, err := materializer.MaterializeCheckout(context.Background(), f.checkoutID)
	require.NoError(t, err, "a read of the parked checkout is served, not refused or sent to the base corpus")
	defer view.Close()
	assert.True(t, view.ServesReadyRoute())
}

// A search of a parked checkout reactivates it and answers instead of
// reporting that nothing indexes it. park seam: "parked" is the seam, and the
// park is dropCoordinator. text restart seam: once the text restart holder merges, the
// unchanged tree must reuse the parked snapshot; assert zero first-use
// rebuilds on the replacement then.
func TestParkedCheckoutSearchReactivatesAndAnswers(t *testing.T) {
	f := newFamilyFixture(t, "park-search")
	defer f.close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	id := f.automatic.CheckoutID
	const marker = "parked-checkout-search-marker"
	worktreeWrite(t, f.worktree, "island.go", "package a\n\n// "+marker+"\nfunc Island() {}\n")
	ticket, err := f.lc.RequestCheckoutRefresh(ctx, id, f.worktree)
	require.NoError(t, err)
	require.NoError(t, awaitCheckoutRefresh(t, ticket).Err)

	query := CheckoutTextQuery{CheckoutID: id, Query: marker}
	first, served, err := f.lc.GrepCheckout(ctx, query)
	require.NoError(t, err)
	require.True(t, served)
	require.Len(t, first, 1)

	route, found := f.routeOf(id)
	require.True(t, found)
	f.lc.dropCoordinator(id)
	parked := true
	f.lc.parking.parked = func(checkoutID string) bool { return parked && checkoutID == id }
	after, found := f.routeOf(id)
	require.True(t, found)
	require.Equal(t, route, after)

	matches, served, err := f.lc.GrepCheckout(ctx, query)
	require.NoError(t, err)
	assert.True(t, served, "the search waited for the reactivated coordinator")
	assert.Equal(t, first, matches)
	assert.True(t, f.lc.coordinatorRegistered(id))
	parked = false

	f.lc.dropCoordinator(id)
	matches, served, err = f.lc.GrepCheckout(ctx, query)
	require.NoError(t, err)
	assert.False(t, served, "a dropped checkout that is not parked keeps today's answer")
	assert.Empty(t, matches)
}

func TestParkedCheckoutSearchGivesUpAfterTheWait(t *testing.T) {
	tl := newCapTestLifecycle(t, 1)
	tl.parking.parked = func(id string) bool { return id == "parked" }
	var asked []string
	saved := activateParkedCheckout
	activateParkedCheckout = func(_ *CheckoutLifecycle, id, _ string) bool {
		asked = append(asked, id)
		return true // accepted, but no coordinator ever comes up
	}
	t.Cleanup(func() { activateParkedCheckout = saved })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	matches, served, err := tl.GrepCheckout(ctx, CheckoutTextQuery{CheckoutID: "parked", Query: "x"})
	require.NoError(t, err)
	assert.False(t, served)
	assert.Empty(t, matches)
	assert.Equal(t, []string{"parked"}, asked)
	assert.Less(t, time.Since(started), unparkSearchWait, "the caller's deadline bounds the wait")

	asked = nil
	_, served, err = tl.GrepCheckout(context.Background(), CheckoutTextQuery{CheckoutID: "other", Query: "x"})
	require.NoError(t, err)
	assert.False(t, served)
	assert.Empty(t, asked, "a checkout that is not parked is not reactivated by a search")
}

func TestParkedCheckoutSearchWaitsForTheFirstSample(t *testing.T) {
	tl := newCapTestLifecycle(t, 1)
	tl.parking.parked = func(id string) bool { return id == "p" }
	c := &CheckoutCoordinator{checkoutID: "p"}
	saved := activateParkedCheckout
	activateParkedCheckout = func(l *CheckoutLifecycle, id, _ string) bool {
		l.coordMu.Lock()
		l.coordinators[id] = c
		l.coordMu.Unlock()
		return true
	}
	t.Cleanup(func() { activateParkedCheckout = saved })

	got := make(chan *CheckoutCoordinator, 1)
	go func() { got <- tl.awaitParkedSearchCoordinator(context.Background(), "p") }()
	select {
	case <-got:
		t.Fatal("returned before the reactivated coordinator sampled the working copy")
	case <-time.After(50 * time.Millisecond):
	}
	c.noteDirtyFingerprint("fp")
	select {
	case returned := <-got:
		assert.Same(t, c, returned)
	case <-time.After(5 * time.Second):
		t.Fatal("the first sample did not release the wait")
	}
	c.noteDirtyFingerprint("fp2") // a second sample must not close twice
}
