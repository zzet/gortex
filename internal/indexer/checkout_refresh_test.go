//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/viewmetrics"
)

func TestCheckoutRefreshEnqueueOutlivesRequestAndPublishesExactGeneration(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	before := f.route()
	primary, err := os.ReadFile(filepath.Join(f.primary, "helper.go"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, before.RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc AsyncHelper() {}\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	started := time.Now()
	ticket, err := m.EnqueueRefresh(ctx, filepath.Join(f.worktree, "helper.go"))
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(started) >= testTimingSlack(time.Second) {
		t.Fatal("enqueue waited for a graph build")
	}
	checkoutID, incarnation := m.Identity()
	if ticket.CheckoutID != checkoutID || ticket.Incarnation != incarnation || ticket.Root != f.worktree || ticket.Ticket.Generation == 0 {
		t.Fatalf("incorrect ticket identity: %+v", ticket)
	}
	assertCheckoutRefreshPending(t, ticket)
	if _, err := m.Refresh(t.Context()); !errors.Is(err, ErrCheckoutMutationStale) {
		t.Fatalf("queued lease also admitted synchronous publication: %v", err)
	}
	if f.route().State != store_sqlite.RoutePending {
		t.Fatal("queued edit became exact before build")
	}
	m.Close()
	c.cycle(t.Context())
	result := awaitCheckoutRefresh(t, ticket)
	if result.Err != nil || !result.Reindexed || result.RequestedGeneration != ticket.Ticket.Generation || result.AppliedGeneration != uint64(f.route().DirtyGenerationID) || result.AppliedGeneration == uint64(before.DirtyGenerationID) {
		t.Fatalf("refresh did not identify its exact generation: %+v route=%+v", result, f.route())
	}
	if after, err := os.ReadFile(filepath.Join(f.primary, "helper.go")); err != nil || string(after) != string(primary) {
		t.Fatalf("primary changed: %v", err)
	}
	if f.route().CommitGenerationID != before.CommitGenerationID {
		t.Fatal("dirty refresh replaced primary/commit layer")
	}
}

func TestCheckoutRefreshRecoveryAdmitsWhileSourceLeaseOwnsBuildGate(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc RecoveryHelper() {}\n")
	started := time.Now()
	ticket, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(started) >= testTimingSlack(time.Second) {
		t.Fatal("recovery waited on source build gate")
	}
	assertCheckoutRefreshPending(t, ticket)
	m.Close()
	c.cycle(t.Context())
	if result := awaitCheckoutRefresh(t, ticket); result.Err != nil || !result.Reindexed {
		t.Fatalf("recovery: %+v", result)
	}
}

func TestCheckoutRefreshExistingLoopCompletesSourceAndMidBuildRecovery(t *testing.T) {
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Millisecond})
	if out := c.reconcile(t.Context()); out.Err != nil || out.DirtyGenerationID == 0 {
		t.Fatalf("initial: %+v", out)
	}
	l := &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	entered, release := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	c.dirtyBarrier = func() { enteredOnce.Do(func() { close(entered) }); <-release }
	ticket := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc BackgroundHelper() {}\n")
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("coordinator did not consume admitted source ticket")
	}
	assertCheckoutRefreshPending(t, ticket)
	recovery, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	if err != nil {
		t.Fatalf("mid-build recovery rejected: %v", err)
	}
	assertCheckoutRefreshPending(t, recovery)
	releaseOnce.Do(func() { close(release) })
	for _, pending := range []*CheckoutRefreshTicket{ticket, recovery} {
		if result := awaitCheckoutRefresh(t, pending); result.Err != nil || !result.Reindexed {
			t.Fatalf("background publication: %+v", result)
		}
	}
}

func TestCheckoutRefreshDeferralAndTimeoutRemainPending(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	ticket := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc RetriedHelper() {}\n")
	through := c.checkoutRefreshHighWater()
	for _, out := range []CheckoutCycle{{Deferred: true}, {Rescheduled: true}, {Err: context.DeadlineExceeded}, {Err: ErrViewBuildQueueFull}, {Err: fmt.Errorf("busy: %w", checkoutRefreshTestCodedError(5))}, {Err: checkoutRefreshTestCodedError(6 | 1<<8)}} {
		c.completeCheckoutRefreshTickets(t.Context(), through, out)
		assertCheckoutRefreshPending(t, ticket)
	}
	c.cycle(t.Context())
	if result := awaitCheckoutRefresh(t, ticket); result.Err != nil || !result.Reindexed {
		t.Fatalf("retry: %+v", result)
	}
}

// A ticket whose first cycle ended without serving it (deferred at lane
// admission, rescheduled because the tree moved under its sample, or failed
// with a retryable error) is carried: the cycle that serves it is not its
// first try, so the receipt records no P and B reads no_accepted_witness. That
// holds whether the cycles start a tick apart or in the same tick, as they can
// on a clock that steps in ticks, however many cycles carried the ticket, and
// when a later request raises the serving cycle's range above it. Each case
// runs in a bubble, whose clock moves only when the test sleeps. A ticket
// served by its first cycle keeps that cycle's P, its first try, on the same
// clock, even when its record was open through a cycle that served another
// ticket.
func TestCheckoutRefreshCarriedTicketDoesNotReportFinalCycleAsFirstTry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   []string      // how each cycle before the serving one ended; none when the first served the ticket
		gap     time.Duration // how far the clock moves between the ticket's first cycle and the serving one
		later   bool          // a fresh request is admitted after the ticket's first cycle, before the serving one
		foreign bool          // the record is open, unbound, through a cycle serving another ticket
	}{
		{name: "deferred cycle a tick earlier", first: []string{"deferred"}, gap: windowsClockTick},
		{name: "deferred cycle in the same tick, a later request joining the serving one", first: []string{"deferred"}, later: true},
		{name: "rescheduled cycle a tick earlier", first: []string{"rescheduled"}, gap: windowsClockTick},
		{name: "rescheduled cycle in the same tick", first: []string{"rescheduled"}},
		{name: "deferred, rescheduled and retried cycles in the same tick", first: []string{"deferred", "rescheduled", "retried"}},
		{name: "served by its first cycle, after a cycle serving another ticket", foreign: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			f.bubble(t, func(t *testing.T) {
				gate := newViewBuildGateWithLimits(0, defaultBackgroundViewBuildQueueLimit)
				gate.Open()
				c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, Debounce: time.Hour, debounceDemand: true})
				if out := c.reconcile(t.Context()); out.Err != nil || out.DirtyGenerationID == 0 {
					t.Fatalf("initial reconcile: %+v", out)
				}
				l := &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}

				origin := time.Now()
				// The key names this run's own worktree: every bubble's clock
				// starts at the same instant, and the recorder is the daemon's.
				record := DefaultPublicationPhases().Begin(f.checkoutID, "carried-edit-"+f.worktree, PublicationSourceMCPEdit, origin)
				if tc.foreign {
					other, err := l.RequestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
					if err != nil {
						t.Fatal(err)
					}
					c.cycle(t.Context())
					if result := awaitCheckoutRefresh(t, other); result.Err != nil {
						t.Fatalf("the other ticket's cycle did not serve it: %+v", result)
					}
				}
				m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Prepare(t.Context()); err != nil {
					m.Close()
					t.Fatal(err)
				}
				builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc CarriedHelper() {}\n")
				// The ticket is queued a tick after the write: a sample that started
				// at the instant asked from is reused, and Prepare's, taken before
				// the write, would not hold the edit.
				time.Sleep(windowsClockTick)
				ticket, err := m.EnqueueRefresh(WithPublicationRecord(t.Context(), record), filepath.Join(f.worktree, "helper.go"))
				if err != nil {
					m.Close()
					t.Fatal(err)
				}
				m.Close()

				var outcomes []CheckoutCycle
				c.cycleDone = func(out CheckoutCycle) { outcomes = append(outcomes, out) }
				for i, how := range tc.first {
					switch how {
					case "deferred":
						blocker, err := gate.Acquire(t.Context(), ViewBuildBackground)
						if err != nil {
							t.Fatal(err)
						}
						c.cycle(t.Context())
						blocker()
					case "rescheduled":
						moved := fmt.Errorf("gitstate: fingerprint dirty content in %s: %w: %w", f.worktree, gitstate.ErrDirtyUnavailable,
							fmt.Errorf("dirty path %q changed while sampling: %w", "helper.go", gitstate.ErrDirtyMoved))
						c.cycleSampleHook = func(context.Context) error { return moved }
						c.cycle(t.Context())
						c.cycleSampleHook = nil
					case "retried":
						busy := fmt.Errorf("checkout cycle: %w", ErrViewBuildQueueFull)
						c.cycleSampleHook = func(context.Context) error { return busy }
						c.cycle(t.Context())
						c.cycleSampleHook = nil
					}
					assertCheckoutRefreshPending(t, ticket)
					if len(outcomes) != i+1 || outcomes[i].Deferred != (how == "deferred") || outcomes[i].Rescheduled != (how == "rescheduled") ||
						(how == "retried" && outcomes[i].Err == nil) {
						t.Fatalf("cycle %d outcomes = %+v, want a %s cycle", i+1, outcomes, how)
					}
					if _, found := phaseOffsets(record.Snapshot())[PublicationCycleStarted]; !found {
						t.Fatalf("the %s cycle did not mark cycle_started: %+v", how, record.Snapshot().Phases)
					}
				}
				time.Sleep(tc.gap)
				var later *CheckoutRefreshTicket
				if tc.later {
					if later, err = l.RequestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree); err != nil {
						t.Fatal(err)
					}
					if later.Ticket.Generation <= ticket.Ticket.Generation {
						t.Fatalf("the later request's ticket %d is not above the edit's %d", later.Ticket.Generation, ticket.Ticket.Generation)
					}
				}

				c.cycle(t.Context())
				result := awaitCheckoutRefresh(t, ticket)
				if result.Err != nil || !result.Reindexed {
					t.Fatalf("ticket did not publish: %+v", result)
				}
				if later != nil {
					if result := awaitCheckoutRefresh(t, later); result.Err != nil {
						t.Fatalf("the later request was not served with the edit: %+v", result)
					}
				}
				snapshot := record.Snapshot()
				firstStarted := origin.Add(time.Duration(phaseOffsets(snapshot)[PublicationCycleStarted]))
				served := outcomes[len(outcomes)-1].cycleStarted
				if gap := served.Sub(firstStarted); gap != tc.gap {
					t.Fatalf("the serving cycle started %v after the ticket's first cycle, want %v", gap, tc.gap)
				}
				window := snapshot.EditTimings().Window
				if len(tc.first) == 0 {
					if why := owedCycleWindowRefusal(snapshot); why != "" {
						t.Fatalf("the first cycle's P was refused: %s; window %+v, phases %+v", why, window, snapshot.Phases)
					}
					if p := window.PatchAccounting; p.AttemptRetry != 0 || p.AttemptTicket != ticket.Ticket.Generation {
						t.Fatalf("the first cycle's P is attempt %d retry %d, want the ticket's first try: attempt %d retry 0",
							p.AttemptTicket, p.AttemptRetry, ticket.Ticket.Generation)
					}
					requireCheckoutBackgroundRefusal(t, tc.name, record, ticket.Ticket.Generation, "physical_window_retained")
					return
				}
				if window.PatchWallMS != nil || window.PatchAccounting != nil {
					t.Fatalf("a ticket carried from %v cycles %v before the serving one was reported as a first-try P: accounting %+v, phases %+v",
						tc.first, tc.gap, window.PatchAccounting, snapshot.Phases)
				}
				requireCheckoutBackgroundRefusal(t, tc.name, record, ticket.Ticket.Generation, "no_accepted_witness")
			})
		})
	}
}

type checkoutRefreshTestCodedError int

func (e checkoutRefreshTestCodedError) Error() string { return "injected SQLite error" }
func (e checkoutRefreshTestCodedError) Code() int     { return int(e) }

type checkoutRefreshTestCommittedError struct{ checkoutRefreshTestCodedError }

func (checkoutRefreshTestCommittedError) Committed() bool { return true }

// A pending refresh owns one retry clock, even across a burst of tickets,
// polls and filesystem wakes. No real timer or SQLite call drives this test.
func TestCheckoutRefreshWALBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := viewmetrics.Read()
		var attempts, announced atomic.Int32
		terminal := errors.New("terminal checkout failure")
		c := &CheckoutCoordinator{checkoutID: "wal-backoff", root: ".", lifetime: t.Context(), quiet: 10 * time.Millisecond, poll: 100 * time.Millisecond,
			signal: make(chan struct{}, 1), demand: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
		refused := fmt.Errorf("%w: %w", store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
		c.cyclePreflight = func(context.Context) (CheckoutCycle, bool) {
			if announced.Load() == 0 {
				t.Error("attempt without write intent")
			}
			if attempts.Add(1) == 8 {
				return CheckoutCycle{Err: terminal}, true
			}
			return CheckoutCycle{Err: refused}, true
		}
		enqueue := func() *CheckoutRefreshTicket {
			done := make(chan MutationResult, 1)
			r := &checkoutRefreshRequest{ticket: &CheckoutRefreshTicket{Ticket: &MutationTicket{Done: done}}, done: done}
			ticket, err := c.enqueueCheckoutRefresh(r, false)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			return ticket
		}
		if checkoutCycleFailureClass(refused) != "wal_pressure" {
			t.Fatal("wrong refusal cause")
		}
		start := time.Now()
		c.announceWrite = func() func() { announced.Add(1); return func() { announced.Add(-1) } }
		go c.run()
		defer c.Close()
		first := enqueue()
		time.Sleep(150 * time.Millisecond)
		second := enqueue()
		// The first attempt was at t=0. End each interval with a competing
		// signal to catch both shortening and extension of the timer.
		due := start
		for i, delay := range []time.Duration{300, 600, 1200, 2400, 4800, 5000, 5000} {
			due = due.Add(delay * time.Millisecond)
			time.Sleep(time.Until(due) - time.Millisecond)
			c.Signal("filesystem")
			c.SignalDemand("another freshness check")
			synctest.Wait()
			if announced := announced.Load(); announced != 0 {
				t.Fatalf("waiting tickets still announce %d writes", announced)
			}
			if attempts := attempts.Load(); attempts != int32(i+1) {
				t.Fatalf("attempts before retry %d: %v", i+1, attempts)
			}
			assertCheckoutRefreshPending(t, first)
			assertCheckoutRefreshPending(t, second)
			time.Sleep(time.Millisecond)
			synctest.Wait()
			if attempts := attempts.Load(); attempts != int32(i+2) {
				t.Fatalf("want retry %d at %v, got %d attempts", i+1, due, attempts)
			}
		}
		for _, ticket := range []*CheckoutRefreshTicket{first, second} {
			if got := awaitCheckoutRefresh(t, ticket); !errors.Is(got.Err, terminal) {
				t.Fatalf("ticket result: %+v", got)
			}
		}
		third := enqueue()
		time.Sleep(299 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int32(9), attempts.Load())
		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.Equal(t, int32(10), attempts.Load(), "new refresh inherited backoff")
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if announced := announced.Load(); announced != 0 {
			t.Fatalf("shutdown leaked %d writes", announced)
		}
		if got := awaitCheckoutRefresh(t, third); !errors.Is(got.Err, ErrCheckoutRefreshStopped) {
			t.Fatalf("pending retry on shutdown: %+v", got)
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		after := viewmetrics.Read()
		for range 2 {
			refused, retry, ok := viewmetrics.CheckoutRefreshWALCounts()
			if !ok {
				t.Fatal("interactive WAL counters unavailable")
			}
			for event, got := range map[string]int64{viewmetrics.RefreshWALRefused: refused, viewmetrics.RefreshWALRetry: retry} {
				key := viewmetrics.CheckoutRefreshWALTotal + "{event=" + event + "}"
				if want := after.Counters[key]; got != want {
					t.Fatalf("passive %s count = %d, producer has %d", key, got, want)
				}
			}
		}
		for event, want := range map[string]int64{"refused": 9, "retry": 8} {
			key := viewmetrics.CheckoutRefreshWALTotal + "{event=" + event + "}"
			if got := counterDeltaKey(before, after, key); got != want {
				t.Fatalf("%s: got %d, want %d", key, got, want)
			}
		}
	})
}

// The retry publishes for the first ticket. A request arriving after its
// sample keeps the queue nonempty, but starts a new run of WAL refusals.
func TestCheckoutRefreshWALPublicationResetsBackoffWithLateTicket(t *testing.T) {
	f := newCoordinatorFixture(t)
	f.bubble(t, func(t *testing.T) {
		c := f.coordinator(t, CheckoutCoordinatorConfig{})
		l := &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
		var attempts atomic.Int32
		c.cyclePreflight = func(ctx context.Context) (CheckoutCycle, bool) {
			switch attempts.Add(1) {
			case 1, 3:
				return CheckoutCycle{Err: store_sqlite.ErrWarmupWALPressure}, true
			default:
				return c.settledWithoutBuild(ctx)
			}
		}
		var late *CheckoutRefreshTicket
		c.refreshSample = func(ctx context.Context, since time.Time) (gitstate.DirtySnapshot, time.Time, error) {
			sample, at, err := c.sampler.SampleSinceStarted(ctx, since)
			if err == nil && attempts.Load() == 2 {
				// Enqueue before the first receipt is delivered, but too late
				// to be covered by this publication's completion sample.
				late, err = l.requestBoundCheckoutRefresh(ctx, f.checkoutID, f.worktree)
			}
			return sample, at, err
		}
		first, err := l.requestBoundCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
		require.NoError(t, err)
		published := awaitCheckoutRefresh(t, first)
		require.NoError(t, published.Err)
		require.Equal(t, uint64(f.route().DirtyGenerationID), published.AppliedGeneration)
		require.NotNil(t, late)
		synctest.Wait()
		require.Equal(t, int32(3), attempts.Load())
		assertCheckoutRefreshPending(t, late)
		start := time.Now()
		next := awaitCheckoutRefresh(t, late)
		require.NoError(t, next.Err)
		require.Equal(t, 300*time.Millisecond, time.Since(start), "late ticket inherited the previous publication's delay")
	})
}

// Four refusals grow the clock to 2.4 s (next retry at 4.5 s). A ticket that
// arrives at 2.2 s is answered by the next cycle:
//   - a background ticket waits for the clock, even with headroom back;
//   - an edit runs at once when headroom is back;
//   - an edit under a pinned WAL is retried within 1 s, and its cycle runs at
//     the first retry after headroom returns;
//   - a background ticket under a pinned WAL keeps doubling the clock.
func TestCheckoutRefreshWALBackoffAnswersWaitingEdit(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name         string
		edit         bool
		unpinAt      time.Duration   // WAL over the mark from the late ticket until then; 0 never pinned
		wantChecks   []time.Duration // headroom checks from the late ticket on
		wantAnswered time.Duration
	}{
		{name: "background_with_headroom", wantChecks: []time.Duration{4500 * ms}, wantAnswered: 4500 * ms},
		{name: "edit_with_headroom", edit: true, wantChecks: []time.Duration{2200 * ms, 2200 * ms}, wantAnswered: 2200 * ms},
		{name: "edit_under_pinned_wal", edit: true, unpinAt: 3500 * ms, wantChecks: []time.Duration{2200 * ms, 3200 * ms, 4200 * ms}, wantAnswered: 4200 * ms},
		{name: "background_under_pinned_wal", unpinAt: 5000 * ms, wantChecks: []time.Duration{4500 * ms, 9300 * ms}, wantAnswered: 9300 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				terminal := errors.New("answered")
				refused := fmt.Errorf("%w: %w", store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
				var mu sync.Mutex
				var attempts []time.Duration
				var checks []time.Duration
				var late atomic.Bool
				var pinned atomic.Bool
				start := time.Now()
				c := &CheckoutCoordinator{checkoutID: "wal-edit-" + tc.name, root: ".", lifetime: t.Context(), quiet: 10 * ms,
					signal: make(chan struct{}, 1), demand: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
				c.announceWrite = func() func() { return func() {} }
				c.refreshWALReadyCheck = func() bool {
					if late.Load() {
						mu.Lock()
						checks = append(checks, time.Since(start))
						mu.Unlock()
					}
					return !pinned.Load()
				}
				c.cyclePreflight = func(context.Context) (CheckoutCycle, bool) {
					mu.Lock()
					attempts = append(attempts, time.Since(start))
					n := len(attempts)
					mu.Unlock()
					if n <= 4 {
						return CheckoutCycle{Err: refused}, true
					}
					return CheckoutCycle{Err: terminal}, true
				}
				enqueue := func(edit bool) *CheckoutRefreshTicket {
					done := make(chan MutationResult, 1)
					r := &checkoutRefreshRequest{ticket: &CheckoutRefreshTicket{Ticket: &MutationTicket{Done: done}}, done: done, interactiveEdit: edit}
					ticket, err := c.enqueueCheckoutRefresh(r, false)
					require.NoError(t, err)
					synctest.Wait()
					return ticket
				}
				go c.run()
				defer c.Close()
				first := enqueue(false)
				time.Sleep(time.Until(start.Add(2200 * ms)))
				synctest.Wait()
				mu.Lock()
				require.Equal(t, []time.Duration{0, 300 * ms, 900 * ms, 2100 * ms}, attempts, "refusals before the late ticket")
				mu.Unlock()
				pinned.Store(tc.unpinAt > 0)
				late.Store(true)
				second := enqueue(tc.edit)
				if tc.unpinAt > 0 {
					time.Sleep(time.Until(start.Add(tc.unpinAt)))
					pinned.Store(false)
				}
				for _, ticket := range []*CheckoutRefreshTicket{second, first} {
					got := awaitCheckoutRefresh(t, ticket)
					require.ErrorIs(t, got.Err, terminal)
				}
				require.Equal(t, tc.wantAnswered, time.Since(start), "late ticket answered")
				mu.Lock()
				defer mu.Unlock()
				require.Equal(t, tc.wantAnswered, attempts[len(attempts)-1], "answering cycle")
				require.Len(t, attempts, 5, "retries under a pinned WAL entered a cycle")
				require.Equal(t, tc.wantChecks, checks, "headroom checks")
			})
		})
	}
}

// Force the sparse manifest path. Once it has written real payload, pin the
// WAL over the withdrawal mark. Count private writes separately from retries.
func TestCheckoutRefreshWALPressureSkipsPrivatePass(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "8")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	gate := NewViewBuildGate()
	gate.Open()
	other := newCoordinatorFixture(t)
	sibling := other.coordinator(t, CheckoutCoordinatorConfig{Gate: gate})
	require.NoError(t, sibling.reconcile(t.Context()).Err)
	f := newCoordinatorFixtureWithTree(t, builderContextScaleTree(12, false))
	outcomes := make(chan CheckoutCycle, 1)
	c := f.coordinator(t, CheckoutCoordinatorConfig{Gate: gate, cycleDone: func(out CheckoutCycle) {
		select {
		case outcomes <- out:
		default:
		}
	}})
	require.NoError(t, c.reconcile(t.Context()).Err)
	l := &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
	raw := parityOpenRaw(t, f.store)
	_, err := raw.Exec("CREATE TABLE pressure(payload BLOB)")
	require.NoError(t, err)
	pin, err := raw.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = pin.Rollback() }()
	var rows int
	require.NoError(t, pin.QueryRow("SELECT count(*) FROM pressure").Scan(&rows))
	var starts, batches, interrupted atomic.Int64
	c.cyclePreflight = func(ctx context.Context) (CheckoutCycle, bool) { starts.Add(1); return c.settledWithoutBuild(ctx) }
	defer f.store.SetBatchWriteHookForTest(func(nodes, edges int) error { batches.Add(1); return nil })()
	c.builder.withdrawalCommitted = func(h *store_sqlite.Store) error {
		if !interrupted.CompareAndSwap(0, h.ViewGeneration()) {
			return nil
		}
		if _, err := raw.Exec("INSERT INTO pressure VALUES (zeroblob(9 << 20))"); err != nil {
			return err
		}
		if h.RefreshWALReady() {
			return errors.New("pinned WAL did not cross the mark")
		}
		return fmt.Errorf("%w: %w", store_sqlite.ErrWarmupWALPressure, context.DeadlineExceeded)
	}
	builderWriteFile(t, f.worktree, ".gitignore", "# force manifest fallback\n")
	builderWriteFile(t, f.worktree, "hub.go", builderContextScaleTree(12, true)["hub.go"])
	before := viewmetrics.Read()
	ticket, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	require.NoError(t, err)
	select {
	case out := <-outcomes:
		require.ErrorIs(t, out.Err, store_sqlite.ErrWarmupWALPressure)
	case <-time.After(10 * time.Second):
		t.Fatal("no withdrawal refusal")
	}
	first := batches.Load()
	require.Positive(t, first)
	require.Positive(t, interrupted.Load())
	require.False(t, f.store.WriteWanted(), "the paused checkout would block its own reclaim")
	// The blocked checkout has released the shared build lane.
	otherLife := &CheckoutLifecycle{catalog: other.catalog, store: other.store, coordinators: map[string]*CheckoutCoordinator{other.checkoutID: sibling}}
	unrelated := queueCheckoutSourceEdit(t, other, otherLife, "package fixture\nfunc UnrelatedEdit() {}\n")
	require.NoError(t, awaitCheckoutRefresh(t, unrelated).Err)
	require.Eventually(t, func() bool {
		return counterDeltaKey(before, viewmetrics.Read(), viewmetrics.CheckoutRefreshWALTotal+"{event=refused}") >= 3
	}, 5*time.Second, 10*time.Millisecond)
	assertCheckoutRefreshPending(t, ticket)
	require.Equal(t, int64(1), starts.Load(), "retry entered a new checkout cycle while pinned")
	require.Equal(t, first, batches.Load(), "retries rewrote private payload while WAL was pinned")
	require.NotEqual(t, interrupted.Load(), f.route().DirtyGenerationID)
	require.NoError(t, pin.Rollback())
	result := awaitCheckoutRefresh(t, ticket)
	require.NoError(t, result.Err)
	route := f.route()
	require.Equal(t, uint64(route.DirtyGenerationID), result.AppliedGeneration)
	require.NotEqual(t, interrupted.Load(), route.DirtyGenerationID)
	require.Greater(t, batches.Load(), first)
	flat := builderOpenStore(t, "after-reclaim")
	builderIndex(t, flat, f.worktree)
	builderAssertReadersAgree(t, coordinatorComposedReader(t, f, route.CommitGenerationID, route.DirtyGenerationID), flat)
}

func TestCheckoutRefreshDoesNotRetryPermanentSQLiteFailures(t *testing.T) {
	if retryableCheckoutRefreshError(fmt.Errorf("committed: %w", checkoutRefreshTestCommittedError{checkoutRefreshTestCodedError(5)})) {
		t.Fatal("committed storage error was retried")
	}
	for _, code := range []int{1, 7, 10, 13, 19} {
		if retryableCheckoutRefreshError(fmt.Errorf("storage: %w", checkoutRefreshTestCodedError(code))) {
			t.Fatalf("permanent SQLite failure %d was retried", code)
		}
	}
}

func TestCheckoutRefreshOldCycleCannotFailNewAdmission(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	first, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	through := c.checkoutRefreshHighWater()
	origin := time.Now()
	riderRecord := DefaultPublicationPhases().Begin(f.checkoutID, fmt.Sprintf("failed-cycle-rider-%d", origin.UnixNano()), "fresh_request", origin)
	second, err := l.RequestCheckoutRefresh(WithPublicationRecord(t.Context(), riderRecord), f.checkoutID, f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	want := errors.New("old physical build failed")
	cycleCtx := WithPublicationStamps(t.Context())
	markPublicationPhase(cycleCtx, PublicationPublished)
	c.completeCheckoutRefreshTickets(cycleCtx, through, CheckoutCycle{Err: want})
	if _, found := phaseOffsets(riderRecord.Snapshot())[PublicationPublished]; found {
		t.Fatal("a rider inherited an unverified failed cycle's publication")
	}
	if result := awaitCheckoutRefresh(t, first); !errors.Is(result.Err, want) || result.Reindexed {
		t.Fatalf("first: %+v", result)
	}
	assertCheckoutRefreshPending(t, second)
	c.cycle(t.Context())
	if result := awaitCheckoutRefresh(t, second); result.Err != nil || !result.Reindexed {
		t.Fatalf("new recovery: %+v", result)
	}
}

func TestCheckoutRefreshBindsCommittedContentAcrossOtherEdits(t *testing.T) {
	for _, differentFile := range []bool{false, true} {
		t.Run(map[bool]string{false: "target_changed", true: "unrelated_snapshot_changed"}[differentFile], func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			ticket := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc RequestedHelper() {}\n")
			path := "helper.go"
			if differentFile {
				path = "extra.go"
			}
			builderWriteFile(t, f.worktree, path, "package fixture\nfunc DifferentHelper() {}\n")
			c.cycle(t.Context())
			result := awaitCheckoutRefresh(t, ticket)
			if differentFile {
				if result.Err != nil || !result.Reindexed || result.AppliedGeneration != uint64(f.route().DirtyGenerationID) {
					t.Fatalf("same committed bytes were not published: %+v", result)
				}
			} else if !errors.Is(result.Err, ErrCheckoutRefreshSuperseded) || result.Reindexed || result.AppliedGeneration != 0 {
				t.Fatalf("false exact success: %+v", result)
			}
			recovery, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
			if err != nil {
				t.Fatal(err)
			}
			c.cycle(t.Context())
			if result := awaitCheckoutRefresh(t, recovery); result.Err != nil || !result.Reindexed {
				t.Fatalf("recovery: %+v", result)
			}
		})
	}
}

func TestCheckoutRefreshNeverAdoptsAnExternalBranchSwitch(t *testing.T) {
	for _, stage := range []string{"before_prepare", "before_enqueue", "after_enqueue"} {
		t.Run(stage, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			if stage == "before_prepare" {
				builderGit(t, f.worktree, "switch", "-c", "external-same-commit")
				if err := m.Prepare(t.Context()); !errors.Is(err, ErrCheckoutMutationStale) {
					t.Fatalf("branch change admitted: %v", err)
				}
				return
			}
			if err := m.Prepare(t.Context()); err != nil {
				t.Fatal(err)
			}
			builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc BranchBoundHelper() {}\n")
			if stage == "before_enqueue" {
				builderGit(t, f.worktree, "switch", "-c", "external-same-commit")
			}
			ticket, err := m.EnqueueRefresh(t.Context(), filepath.Join(f.worktree, "helper.go"))
			if err != nil {
				t.Fatal(err)
			}
			m.Close()
			if stage == "after_enqueue" {
				builderGit(t, f.worktree, "switch", "-c", "external-same-commit")
			}
			c.cycle(t.Context())
			if result := awaitCheckoutRefresh(t, ticket); !errors.Is(result.Err, ErrCheckoutRefreshSuperseded) || result.Reindexed {
				t.Fatalf("post-admission branch was adopted: %+v", result)
			}
		})
	}
}

func TestCheckoutRefreshQueueReservationPrecedesDiskCommit(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	before := f.route()
	m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, before.RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	c.refreshMu.Lock()
	c.refreshReserved = maxCheckoutRefreshTickets
	c.refreshMu.Unlock()
	if err := m.Prepare(t.Context()); !errors.Is(err, ErrCheckoutRefreshQueueFull) {
		t.Fatalf("prepare accepted full queue: %v", err)
	}
	if f.route() != before {
		t.Fatal("full queue invalidated route before rejecting disk commit")
	}
	c.refreshMu.Lock()
	c.refreshReserved = 0
	c.refreshMu.Unlock()
	if err := m.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.refreshMu.Lock()
	c.refreshReserved = maxCheckoutRefreshTickets // Includes the source reservation.
	c.refreshMu.Unlock()
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc ReservedHelper() {}\n")
	if _, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree); !errors.Is(err, ErrCheckoutRefreshQueueFull) {
		t.Fatalf("recovery stole reserved capacity: %v", err)
	}
	ticket, err := m.EnqueueRefresh(t.Context(), filepath.Join(f.worktree, "helper.go"))
	if err != nil {
		t.Fatalf("post-commit reserved enqueue failed: %v", err)
	}
	c.refreshMu.Lock()
	c.refreshReserved = 0 // Release the artificial recovery reservations.
	c.refreshMu.Unlock()
	m.Close()
	c.cycle(t.Context())
	if result := awaitCheckoutRefresh(t, ticket); result.Err != nil || !result.Reindexed {
		t.Fatalf("reserved source: %+v", result)
	}
}

func TestCheckoutRefreshShutdownCompletesWaiters(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	ticket := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc StoppedHelper() {}\n")
	if !f.store.WriteWanted() {
		t.Fatal("admitted ticket did not retain global write demand")
	}
	_ = c.Close()
	if f.store.WriteWanted() {
		t.Fatal("shutdown retained ticket write demand")
	}
	if result := awaitCheckoutRefresh(t, ticket); !errors.Is(result.Err, ErrCheckoutRefreshStopped) || result.Reindexed {
		t.Fatalf("stopped ticket: %+v", result)
	}
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	if len(c.refreshWaiters) != 0 || c.refreshReserved != 0 || !c.refreshClosed {
		t.Fatalf("retained ticket state: waiters=%d reservations=%d closed=%v", len(c.refreshWaiters), c.refreshReserved, c.refreshClosed)
	}
}

func TestCheckoutRefreshOperationalStoragePanicFailsTicketOnly(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	ticket, err := l.RequestCheckoutRefresh(t.Context(), f.checkoutID, f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	storageErr := &store_sqlite.StorageError{}
	func() {
		defer c.guardCheckoutRefreshCycle(t.Context(), c.checkoutRefreshHighWater())
		panic(storageErr)
	}()
	if result := awaitCheckoutRefresh(t, ticket); !errors.Is(result.Err, storageErr) || result.Reindexed {
		t.Fatalf("storage panic: %+v", result)
	}
	want := errors.New("programmer panic")
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		defer c.guardCheckoutRefreshCycle(t.Context(), 0)
		panic(want)
	}()
	if recovered != want {
		t.Fatalf("programmer panic was swallowed: %v", recovered)
	}
}

func TestCheckoutRefreshHashRejectsOutsideAndReplacedPhysicalRoot(t *testing.T) {
	f, _, _ := newCheckoutMutationFixture(t)
	rootInfo, err := checkoutRootFileInfo(f.worktree)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{f.worktree, filepath.Join(f.primary, "helper.go"), filepath.Join(f.worktree, ".git")} {
		if _, _, err := checkoutRefreshFileHash(t.Context(), f.worktree, rootInfo, path); err == nil {
			t.Fatalf("accepted unsafe target %q", path)
		}
	}
	original := f.worktree + "-removed"
	if err := os.Rename(f.worktree, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc Imposter() {}\n")
	if _, _, err := checkoutRefreshFileHash(t.Context(), f.worktree, rootInfo, filepath.Join(f.worktree, "helper.go")); !errors.Is(err, ErrCheckoutRefreshSuperseded) {
		t.Fatalf("accepted reused pathname: %v", err)
	}
}

func TestCheckoutMutationConcurrentAdmissionIsBoundedByCaller(t *testing.T) {
	f, c, l := newCheckoutMutationFixture(t)
	epoch := f.route().RouteEpoch
	m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, epoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// Hold the existing sampler lease so admission positively reaches its
	// urgent held-cycle pre-check before the caller's budget expires.
	releaseSample, err := c.sampler.Hold(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	type admissionResult struct {
		lease *CheckoutMutation
		err   error
	}
	done := make(chan admissionResult, 1)
	joined := false
	defer func() {
		cancel()
		if !joined {
			select {
			case got := <-done:
				if got.lease != nil {
					got.lease.Close()
				}
			case <-time.After(testTimingSlack(2 * time.Second)):
				t.Error("owned admission did not join after cancellation")
			}
		}
		releaseSample()
	}()
	go func() {
		lease, err := l.BeginCheckoutMutation(ctx, f.checkoutID, f.worktree, epoch)
		done <- admissionResult{lease: lease, err: err}
	}()
	witnessed := false
	for !witnessed {
		select {
		case got := <-done:
			joined = true
			if got.lease != nil {
				got.lease.Close()
			}
			t.Fatalf("admission returned before a live urgent pre-check wait was witnessed: error=%v", got.err)
		case <-ctx.Done():
			t.Fatal("caller budget expired before a live urgent pre-check wait was witnessed")
		default:
			witnessed = c.sampler.UrgentWaiting() > 0 && ctx.Err() == nil
			if !witnessed {
				time.Sleep(time.Millisecond)
			}
		}
	}
	var got admissionResult
	select {
	case got = <-done:
		joined = true
	case <-time.After(testTimingSlack(2 * time.Second)):
		t.Fatal("admission did not return after its caller deadline")
	}
	if got.lease != nil {
		got.lease.Close()
		t.Fatal("admitted concurrent source mutation")
	}
	if !errors.Is(got.err, context.DeadlineExceeded) || !errors.Is(got.err, ErrCheckoutMutationBusy) {
		t.Fatalf("admission did not preserve caller deadline: error=%v", got.err)
	}
}

// The caller's deadline can also end in a catalog read before or after the wait
// for the lock. Only that end is busy: a moved checkout stays stale, and a limit
// of a single step is not the caller's.
func TestCheckoutMutationDeadlineInAnyStepIsBusy(t *testing.T) {
	f, _, l := newCheckoutMutationFixture(t)
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	m, err := l.BeginCheckoutMutation(expired, f.checkoutID, f.worktree, f.route().RouteEpoch)
	if m != nil {
		m.Close()
		t.Fatal("admitted after the deadline")
	}
	if !errors.Is(err, ErrCheckoutMutationBusy) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the end of the caller's deadline is not reported as busy: %v", err)
	}
	stale := fmt.Errorf("%w: %w", ErrCheckoutMutationStale, context.DeadlineExceeded)
	if errors.Is(checkoutMutationDeadlineBusy(expired, stale), ErrCheckoutMutationBusy) {
		t.Fatal("a moved checkout is reported as busy")
	}
	if errors.Is(checkoutMutationDeadlineBusy(t.Context(), context.DeadlineExceeded), ErrCheckoutMutationBusy) {
		t.Fatal("a step's own limit is reported as the caller's")
	}
}

func BenchmarkCheckoutRefreshAdmission(b *testing.B) {
	f, c, l := newCheckoutMutationFixture(b)
	checkout, _, err := l.catalog.GetCheckout(context.Background(), f.checkoutID)
	if err != nil {
		b.Fatal(err)
	}
	rootInfo, err := os.Stat(f.worktree)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		request, err := c.captureCheckoutRefresh(context.Background(), checkout, rootInfo, filepath.Join(f.worktree, "helper.go"))
		if err != nil {
			b.Fatal(err)
		}
		if _, err := c.enqueueCheckoutRefresh(request, false); err != nil {
			b.Fatal(err)
		}
		c.finishCheckoutRefresh(request, 0, ErrCheckoutRefreshSuperseded)
	}
}

// A postcommit receipt must own its reserved ticket even when the whole-tree
// sampling lane cannot currently make progress. The coordinator takes that
// sample after the lease is released, and must then publish these same bytes.
func TestCheckoutRefreshCommittedAdmissionDoesNotSample(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%v", batch), func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			if err = m.Prepare(t.Context()); err != nil {
				t.Fatal(err)
			}
			builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc OwnedCommittedHelper() {}\n")
			path := filepath.Join(f.worktree, "helper.go")
			original := c.refreshSample
			c.refreshSample = func(context.Context, time.Time) (gitstate.DirtySnapshot, time.Time, error) {
				t.Error("postcommit admission invoked whole-checkout sampler")
				return gitstate.DirtySnapshot{}, time.Time{}, context.DeadlineExceeded
			}
			record := &PublicationPhaseRecord{}
			ctx, cancel := context.WithCancel(WithPublicationRecord(t.Context(), record))
			cancel()
			var ticket *CheckoutRefreshTicket
			if batch {
				ticket, err = m.EnqueueBatchRefresh(ctx, []CheckoutBatchFile{{Path: path, SHA256: checkoutBatchHash(t, path)}})
			} else {
				ticket, err = m.EnqueueRefresh(ctx, path)
			}
			if err != nil {
				t.Fatal(err)
			}
			c.refreshSample = original
			assertCheckoutRefreshPending(t, ticket)
			c.refreshMu.Lock()
			request := c.refreshWaiters[ticket.Ticket.Generation]
			reserved := c.refreshReserved
			c.refreshMu.Unlock()
			if request == nil || request.record != record || !request.bindAtCompletion || request.headUnbound || reserved != 0 {
				t.Fatalf("ticket did not take publication ownership: request=%+v reserved=%d", request, reserved)
			}
			m.Close()
			c.cycle(t.Context())
			result := awaitCheckoutRefresh(t, ticket)
			if result.Err != nil || !result.Reindexed {
				t.Fatalf("committed bytes did not publish: %+v", result)
			}
			if nodes := f.store.AtGeneration(int64(result.AppliedGeneration)).FindNodesByName("OwnedCommittedHelper"); len(nodes) != 1 {
				t.Fatalf("ticket generation lacks committed symbol: %+v", nodes)
			}
		})
	}
}

func TestCheckoutRefreshCompletionRejectsReplacedIdentity(t *testing.T) {
	for _, replacement := range []string{"incarnation", "root"} {
		t.Run(replacement, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			ticket := queueCheckoutSourceEdit(t, f, l, "package fixture\nfunc IdentityBoundHelper() {}\n")
			through := c.checkoutRefreshHighWater()
			out := c.reconcile(t.Context())
			if out.Err != nil || out.DirtyGenerationID == 0 {
				t.Fatalf("build: %+v", out)
			}
			published, started, err := c.refreshSampleSince(t.Context(), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			c.refreshSample = func(context.Context, time.Time) (gitstate.DirtySnapshot, time.Time, error) {
				return published, started, nil
			}

			if replacement == "incarnation" {
				row, found, err := f.catalog.GetCheckout(t.Context(), f.checkoutID)
				if err != nil || !found {
					t.Fatalf("checkout: found=%v err=%v", found, err)
				}
				row.Incarnation += "-replacement"
				if err := f.catalog.UpsertCheckout(t.Context(), row); err != nil {
					t.Fatal(err)
				}
			} else {
				original := f.worktree + "-original"
				if err := os.Rename(f.worktree, original); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(f.worktree); _ = os.Rename(original, f.worktree) })
				if err := os.Mkdir(f.worktree, 0755); err != nil {
					t.Fatal(err)
				}
			}
			c.completeCheckoutRefreshTickets(t.Context(), through, out)
			result := awaitCheckoutRefresh(t, ticket)
			if !errors.Is(result.Err, ErrCheckoutRefreshSuperseded) || result.Reindexed {
				t.Fatalf("replacement inherited committed publication: %+v", result)
			}
		})
	}
}

func TestCheckoutRefreshCannotCertifyPublishedOtherBytesAfterRestore(t *testing.T) {
	for _, mode := range []string{"source", "batch_present", "batch_absent"} {
		t.Run(mode, func(t *testing.T) {
			f, c, l := newCheckoutMutationFixture(t)
			m, err := l.BeginCheckoutMutation(t.Context(), f.checkoutID, f.worktree, f.route().RouteEpoch)
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			if err := m.Prepare(t.Context()); err != nil {
				t.Fatal(err)
			}
			wanted := "package fixture\nfunc WantedHelper() {}\n"
			builderWriteFile(t, f.worktree, "helper.go", wanted)
			path := filepath.Join(f.worktree, "helper.go")
			var ticket *CheckoutRefreshTicket
			switch mode {
			case "batch_absent":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				ticket, err = m.EnqueueBatchRefresh(t.Context(), []CheckoutBatchFile{{Path: path, Absent: true}})
			case "batch_present":
				ticket, err = m.EnqueueBatchRefresh(t.Context(), []CheckoutBatchFile{{Path: path, SHA256: checkoutBatchHash(t, path)}})
			default:
				ticket, err = m.EnqueueRefresh(t.Context(), path)
			}
			if err != nil {
				t.Fatal(err)
			}
			m.Close()
			builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc OtherHelper() {}\n")
			through := c.checkoutRefreshHighWater()
			out := c.reconcile(t.Context())
			if out.Err != nil || out.DirtyGenerationID == 0 {
				t.Fatalf("build other bytes: %+v", out)
			}
			sample, started, err := c.refreshSampleSince(t.Context(), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if mode == "batch_absent" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				builderWriteFile(t, f.worktree, "helper.go", wanted)
			}
			c.refreshSample = func(context.Context, time.Time) (gitstate.DirtySnapshot, time.Time, error) {
				return sample, started, nil
			}
			c.completeCheckoutRefreshTickets(t.Context(), through, out)
			result := awaitCheckoutRefresh(t, ticket)
			if !errors.Is(result.Err, ErrCheckoutRefreshSuperseded) || result.Reindexed || result.AppliedGeneration != 0 {
				t.Fatalf("restored bytes certified another publication: %+v", result)
			}
		})
	}
}

func TestCheckoutRefreshPublicationProofUsesSampleHEADForCleanPaths(t *testing.T) {
	f, c, _ := newCheckoutMutationFixture(t)
	path := filepath.Join(f.worktree, "helper.go")
	// Restore this path to HEAD so it is omitted from the dirty manifest.
	builderGit(t, f.worktree, "restore", "--source=HEAD", "--worktree", "--", "helper.go")
	sample, _, err := c.refreshSampleSince(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range sample.Contents {
		if content.Path == "helper.go" {
			t.Fatalf("clean HEAD path unexpectedly has manifest entry: %+v", content)
		}
	}

	var blob string
	_, raw, err := checkoutRefreshFileHash(t.Context(), f.worktree, mustCheckoutRootInfo(t, f.worktree), path, &blob)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, sample, CheckoutBatchFile{Path: path, SHA256: raw}, blob); err != nil {
		t.Fatalf("HEAD bytes: %v", err)
	}
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, sample, CheckoutBatchFile{Path: path, SHA256: "different"}, blob); !errors.Is(err, ErrCheckoutRefreshSuperseded) {
		t.Fatalf("other bytes inherited HEAD: %v", err)
	}
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, sample, CheckoutBatchFile{Path: path, Absent: true}, ""); !errors.Is(err, ErrCheckoutRefreshSuperseded) {
		t.Fatalf("present HEAD certified absent: %v", err)
	}
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, sample, CheckoutBatchFile{Path: filepath.Join(f.worktree, "never-existed.go"), Absent: true}, ""); err != nil {
		t.Fatalf("HEAD absence: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "checkout-alias")
	if err := os.Symlink(f.worktree, alias); err != nil {
		t.Fatal(err)
	}
	aliasPath := filepath.Join(alias, "helper.go")
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, sample, CheckoutBatchFile{Path: aliasPath, SHA256: raw}, blob); err != nil {
		t.Fatalf("alias HEAD bytes: %v", err)
	}
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, sample, CheckoutBatchFile{Path: aliasPath, Absent: true}, ""); !errors.Is(err, ErrCheckoutRefreshSuperseded) {
		t.Fatalf("alias certified present HEAD path absent: %v", err)
	}
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, sample, CheckoutBatchFile{Path: filepath.Join(t.TempDir(), "outside.go"), Absent: true}, ""); !errors.Is(err, ErrCheckoutRefreshSuperseded) {
		t.Fatalf("outside path certified absent: %v", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	deleted, _, err := c.refreshSampleSince(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, deleted, CheckoutBatchFile{Path: path, Absent: true}, ""); err != nil {
		t.Fatalf("sample deletion: %v", err)
	}
	if err := checkoutSampleContainsFile(t.Context(), f.worktree, deleted, CheckoutBatchFile{Path: path, SHA256: raw}, blob); !errors.Is(err, ErrCheckoutRefreshSuperseded) {
		t.Fatalf("deleted sample certified present: %v", err)
	}

}

func mustCheckoutRootInfo(t *testing.T, root string) os.FileInfo {
	t.Helper()
	info, err := checkoutRootFileInfo(root)
	if err != nil {
		t.Fatal(err)
	}
	return info
}
