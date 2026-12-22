package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// steadyWriters keeps editing the checkout through physical admission, the way
// an agent does: admit, withdraw, write, enqueue the refresh, release. It stops
// when the test ends or stop is called, and reports how long each admission took.
type steadyWriters struct {
	mu   sync.Mutex
	acks []steadyAck
	quit chan struct{}
	wg   sync.WaitGroup
	once sync.Once
}

type steadyAck struct {
	at   time.Time
	wait time.Duration
}

func startSteadyWriters(t *testing.T, f *coordinatorFixture, l *CheckoutLifecycle, count int, path func(writer int) string) *steadyWriters {
	t.Helper()
	w := &steadyWriters{quit: make(chan struct{})}
	incarnation := byteFixtureIncarnation(t, f)
	for writer := range count {
		w.wg.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-w.quit:
					return
				default:
				}
				asked := time.Now()
				m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, incarnation)
				if err != nil {
					t.Errorf("writer %d: admit: %v", writer, err)
					return
				}
				w.mu.Lock()
				w.acks = append(w.acks, steadyAck{at: asked, wait: time.Since(asked)})
				w.mu.Unlock()
				if err := m.Prepare(t.Context()); err != nil {
					t.Errorf("writer %d: prepare: %v", writer, err)
				}
				name := path(writer)
				builderWriteFile(t, f.worktree, name, fmt.Sprintf("package fixture\nfunc Steady%d() int { return %d }\n", writer, n))
				time.Sleep(20 * time.Millisecond)
				if _, err := m.EnqueueRefresh(t.Context(), filepath.Join(f.worktree, name)); err != nil {
					t.Errorf("writer %d: enqueue: %v", writer, err)
				}
				m.Close()
				time.Sleep(20 * time.Millisecond) // without it one writer can keep the lock from the others
			}
		})
	}
	t.Cleanup(w.stop)
	return w
}

func (w *steadyWriters) stop() {
	w.once.Do(func() { close(w.quit) })
	w.wg.Wait()
}

// waits returns the median and the longest admission of the writes asked for in
// [from, to).
func (w *steadyWriters) waits(from, to time.Time) (count int, median, longest time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var waits []time.Duration
	for _, ack := range w.acks {
		if !ack.at.Before(from) && ack.at.Before(to) {
			waits = append(waits, ack.wait)
		}
	}
	if len(waits) == 0 {
		return 0, 0, 0
	}
	slices.Sort(waits)
	return len(waits), waits[len(waits)/2], waits[len(waits)-1]
}

func newByteTurnFixture(t *testing.T, configure func(*CheckoutCoordinatorConfig)) (*coordinatorFixture, *CheckoutCoordinator, *CheckoutLifecycle) {
	t.Helper()
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	cfg := CheckoutCoordinatorConfig{Gate: gate, Debounce: 10 * time.Millisecond}
	if configure != nil {
		configure(&cfg)
	}
	c := f.coordinator(t, cfg)
	require.NoError(t, c.reconcile(t.Context()).Err)
	return f, c, &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}
}

// editOnce commits one edit and returns the ticket of its refresh.
func editOnce(t *testing.T, f *coordinatorFixture, l *CheckoutLifecycle, name, content string) *CheckoutRefreshTicket {
	t.Helper()
	m, err := l.BeginCheckoutPhysicalMutation(t.Context(), f.checkoutID, f.worktree, byteFixtureIncarnation(t, f))
	require.NoError(t, err)
	defer m.Close()
	require.NoError(t, m.Prepare(t.Context()))
	builderWriteFile(t, f.worktree, name, content)
	ticket, err := m.EnqueueRefresh(t.Context(), filepath.Join(f.worktree, name))
	require.NoError(t, err)
	return ticket
}

// Writers that never pause must not keep the refresh of an earlier edit waiting
// for as long as they write.
func TestSteadyWritersDoNotHoldBackAnEarlierRefresh(t *testing.T) {
	for _, writers := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d", writers), func(t *testing.T) {
			f, _, l := newByteTurnFixture(t, nil)
			w := startSteadyWriters(t, f, l, writers, func(writer int) string { return fmt.Sprintf("steady%d.go", writer) })
			ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
			acknowledged := time.Now()
			select {
			case result := <-ticket.Ticket.Done:
				require.NoError(t, result.Err)
				require.True(t, result.Reindexed)
			case <-time.After(15 * time.Second):
				t.Fatal("the refresh never completed while writers kept editing")
			}
			refreshed := time.Now()
			time.Sleep(4 * time.Second)
			w.stop()
			before, beforeMedian, beforeLongest := w.waits(time.Time{}, acknowledged.Add(2*time.Second))
			after, afterMedian, afterLongest := w.waits(acknowledged.Add(2*time.Second), time.Now())
			t.Logf("refresh after %v; admissions before the first turn: %d, median %v, longest %v; after: %d, median %v, longest %v",
				refreshed.Sub(acknowledged).Round(time.Millisecond), before, beforeMedian, beforeLongest, after, afterMedian, afterLongest)
			// Generous for slow machines; TestByteTurnShrinksAStepThatDoesNotFit
			// checks the length of one turn.
			require.Less(t, afterLongest, 5*time.Second)
		})
	}
}

// A working tree too large for one delta is imported in steps. A writer that
// keeps changing the first path in line must not make every step import that
// path again.
func TestSteadyWriterDoesNotStallALargeImport(t *testing.T) {
	f, _, l := newByteTurnFixture(t, nil)
	for i := range 3 * importInteractivePaths {
		builderWriteFile(t, f.worktree, fmt.Sprintf("wide%03d.go", i), fmt.Sprintf("package fixture\nfunc Wide%d() {}\n", i))
	}
	w := startSteadyWriters(t, f, l, 2, func(writer int) string { return fmt.Sprintf("a%d.go", writer) })
	ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	start := time.Now()
	select {
	case result := <-ticket.Ticket.Done:
		require.NoError(t, result.Err)
	case <-time.After(40 * time.Second):
		t.Fatal("the import never finished while writers kept editing")
	}
	w.stop()
	_, median, longest := w.waits(start, time.Now())
	t.Logf("import finished after %v; admissions median %v, longest %v", time.Since(start).Round(time.Millisecond), median, longest)
	require.Less(t, longest, 5*time.Second)
}

func shortenByteTurns(t *testing.T, after, limit time.Duration) {
	t.Helper()
	oldAfter, oldLimit := byteTurnAfter, byteTurnLimit
	byteTurnAfter, byteTurnLimit = after, limit
	t.Cleanup(func() { byteTurnAfter, byteTurnLimit = oldAfter, oldLimit })
}

// A step that does not fit into a turn is interrupted at the limit, the steps
// get smaller until one does, and an interrupted step costs none of the earlier
// ones: each finished step stands on the one before it.
func TestByteTurnShrinksAStepThatDoesNotFit(t *testing.T) {
	shortenByteTurns(t, 200*time.Millisecond, time.Second)
	var mu sync.Mutex
	var steps []int
	var built []CheckoutCycle
	f, c, l := newByteTurnFixture(t, func(cfg *CheckoutCoordinatorConfig) {
		cfg.cycleDone = func(out CheckoutCycle) {
			if out.DirtyBuilt {
				mu.Lock()
				built = append(built, out)
				mu.Unlock()
			}
		}
	})
	c.dirtyBarrier = func() {
		c.byteMu.Lock()
		a := c.byteAttempt
		c.byteMu.Unlock()
		if a == nil || !a.turn {
			return
		}
		mu.Lock()
		steps = append(steps, a.files)
		mu.Unlock()
		if a.files > 2 {
			<-a.ctx.Done()
		}
	}
	for i := range 6 {
		builderWriteFile(t, f.worktree, fmt.Sprintf("wide%d.go", i), fmt.Sprintf("package fixture\nfunc Wide%d() {}\n", i))
	}
	w := startSteadyWriters(t, f, l, 2, func(writer int) string { return fmt.Sprintf("a%d.go", writer) })
	ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	start := time.Now()
	select {
	case result := <-ticket.Ticket.Done:
		require.NoError(t, result.Err)
	case <-time.After(30 * time.Second):
		t.Fatalf("the refresh never completed; steps %v", steps)
	}
	w.stop()
	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(steps), 3)
	require.Equal(t, []int{importInteractivePaths, importInteractivePaths / 4, importInteractivePaths / 16}, steps[:3])
	require.GreaterOrEqual(t, len(built), 3)
	for i := 1; i < len(built); i++ {
		require.NotZero(t, built[i].DirtyParentGenerationID, "step %d started over from the commit; steps %v", i, steps)
	}
	_, _, longest := w.waits(start, time.Now())
	require.Greater(t, longest, 500*time.Millisecond, "the turn must have held writers back")
	require.Less(t, longest, 2*time.Second)
}

// A commit layer takes as long as the trees differ. In a turn it is built while
// writers pass, and the next turn routes it instead of building it again.
func TestByteTurnBuildsACommitLayerBesideWriters(t *testing.T) {
	shortenByteTurns(t, 200*time.Millisecond, 500*time.Millisecond)
	built := make(chan CheckoutCycle, 8)
	f, c, l := newByteTurnFixture(t, func(cfg *CheckoutCoordinatorConfig) {
		cfg.cycleDone = func(out CheckoutCycle) {
			if out.CommitBuilt {
				built <- out
			}
		}
	})
	before := f.route().CommitGenerationID
	started, release := make(chan struct{}, 8), make(chan struct{})
	c.commitBuildBarrier = func(ctx context.Context) {
		if byteTurnFrom(ctx) == nil {
			<-ctx.Done() // never fits between two writes
			return
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	builderWriteFile(t, f.worktree, "helper.go", "package fixture\nfunc CommittedHelper() {}\n")
	builderGit(t, f.worktree, "add", "helper.go")
	builderGit(t, f.worktree, "commit", "-m", "new checkout commit")
	head := builderGit(t, f.worktree, "rev-parse", "HEAD^{tree}")
	w := startSteadyWriters(t, f, l, 1, func(int) string { return "steady.go" })
	ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("no turn reached the commit build")
	}
	building := time.Now()
	time.Sleep(3 * byteTurnLimit)
	passed, _, longest := w.waits(building, time.Now())
	require.Greater(t, passed, 5, "writers must pass while the commit layer builds")
	require.Less(t, longest, byteTurnLimit)
	close(release)
	select {
	case result := <-ticket.Ticket.Done:
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
	case <-time.After(20 * time.Second):
		t.Fatal("the refresh never completed after its commit layer was built")
	}
	w.stop()
	require.Empty(t, started, "the finished layer must be reused, not built again")
	turn := <-built
	require.Empty(t, built)
	require.True(t, turn.Rescheduled)
	require.Zero(t, turn.CommitGenerationID, "a cycle that gave the cycle lock up must not touch the route")
	require.NotEqual(t, before, f.route().CommitGenerationID)
	row, found := f.generation(f.route().CommitGenerationID)
	require.True(t, found)
	require.Equal(t, head, row.TreeOID)
}

// Whoever waits when a turn ends goes before the next turn, and writers that
// arrive later do not postpone it again.
func TestWaitingWritersGoBeforeTheNextByteTurn(t *testing.T) {
	c := &CheckoutCoordinator{refreshWaiters: map[uint64]*checkoutRefreshRequest{1: {admittedAt: time.Now().Add(-2 * byteTurnAfter)}}}
	begin := func() (*byteMutationAttempt, func(), bool) {
		ctx, finish, ok := c.beginByteMutationAttempt(t.Context())
		return byteTurnFrom(ctx), finish, ok
	}
	turn, finish, ok := begin()
	require.True(t, ok)
	require.Nil(t, turn, "nothing held the refresh back yet")
	idle, _ := c.acquirePhysicalDemand()
	require.False(t, idle)
	finish()
	_, _, ok = begin()
	require.False(t, ok, "a writer goes before a build that is not overdue")
	c.byteHeldSince = c.byteHeldSince.Add(-byteTurnAfter)

	turn, finish, ok = begin()
	require.True(t, ok)
	require.NotNil(t, turn)
	_, wait := c.acquirePhysicalDemand()
	require.Nil(t, wait, "writers pass until the turn asks for the cycle lock")
	c.holdWriters(turn)
	_, wait = c.acquirePhysicalDemand()
	require.NotNil(t, wait)
	require.NoError(t, turn.ctx.Err(), "a writer must not interrupt a turn")
	finish()
	<-wait

	_, late := c.acquirePhysicalDemand() // arrives after the turn
	require.Nil(t, late)
	for range 2 {
		require.False(t, c.decrementByteDemand())
		_, _, ok = begin()
		require.False(t, ok, "three writers waited when the turn ended")
	}
	require.True(t, c.decrementByteDemand(), "the next turn is due although a writer waits")
	turn, finish, ok = begin()
	require.True(t, ok)
	require.NotNil(t, turn)
	delete(c.refreshWaiters, 1)
	finish()
	require.True(t, c.byteHeldSince.IsZero(), "no refresh waits any more")
}

// A step that ran out of time shrinks the next one; one that fit easily lets it
// grow again, so one slow build does not leave every later step tiny.
func TestByteTurnStepSizeRecovers(t *testing.T) {
	c := &CheckoutCoordinator{refreshWaiters: map[uint64]*checkoutRefreshRequest{1: {admittedAt: time.Now().Add(-2 * byteTurnAfter)}}}
	c.byteHeldSince = time.Now().Add(-2 * byteTurnAfter)
	step := func(lane bool, run func(*byteMutationAttempt)) int {
		ctx, finish, ok := c.beginByteMutationAttempt(t.Context())
		require.True(t, ok)
		turn := byteTurnFrom(ctx)
		require.NotNil(t, turn)
		if lane {
			c.startTurnStep(turn)
		}
		run(turn)
		finish()
		return turn.files
	}
	interrupt := (*byteMutationAttempt).interrupt
	fits := (*byteMutationAttempt).commit
	barely := func(a *byteMutationAttempt) { a.commit(); a.started = a.started.Add(-byteTurnLimit / 2) }
	nothing := func(*byteMutationAttempt) {}
	var sizes []int
	sizes = append(sizes, step(false, interrupt)) // never got the build lane
	for _, run := range []func(*byteMutationAttempt){interrupt, interrupt, nothing, barely, fits, fits, fits, nothing} {
		sizes = append(sizes, step(true, run))
	}
	require.Equal(t, []int{32, 32, 8, 2, 2, 2, 8, 32, 32}, sizes)
}

// While another checkout's long build keeps the lane, turns cannot build. They
// must not take the writers' time one after the other either.
func TestByteTurnWithoutTheBuildLaneIsNotRepeatedAtOnce(t *testing.T) {
	shortenByteTurns(t, time.Second, 300*time.Millisecond)
	f, c, l := newByteTurnFixture(t, nil)
	release, err := c.gate.Acquire(t.Context(), ViewBuildInteractive)
	require.NoError(t, err)
	w := startSteadyWriters(t, f, l, 1, func(int) string { return "steady.go" })
	ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	time.Sleep(5 * time.Second)
	w.mu.Lock()
	held := 0
	for _, ack := range w.acks {
		if ack.wait > byteTurnLimit/2 {
			held++
		}
	}
	w.mu.Unlock()
	require.GreaterOrEqual(t, held, 1, "a turn should have been tried")
	require.LessOrEqual(t, held, 5)
	release()
	select {
	case result := <-ticket.Ticket.Done:
		require.NoError(t, result.Err)
	case <-time.After(15 * time.Second):
		t.Fatal("the refresh never completed after the lane was free")
	}
	w.stop()
}

// An interruption that lands while the build commits a transaction surfaces as
// sql.ErrTxDone. It must not fail the refresh of the edit that waits for it.
func TestInterruptedAttemptIsNotAFailedRefresh(t *testing.T) {
	c := &CheckoutCoordinator{}
	failure := fmt.Errorf("per-file delta pass: %w", sql.ErrTxDone)
	ctx, finish, ok := c.beginByteMutationAttempt(t.Context())
	require.True(t, ok)
	defer finish()
	a := ctx.Value(byteMutationAttemptKey{}).(*byteMutationAttempt)
	require.ErrorIs(t, a.outcome(CheckoutCycle{Err: failure}).Err, sql.ErrTxDone, "nothing interrupted this attempt")
	a.interrupt()
	out := a.outcome(CheckoutCycle{Err: failure})
	require.NoError(t, out.Err)
	require.True(t, out.Rescheduled)
}

func TestWorkingTreeBatchPrefersPathsNotImportedYet(t *testing.T) {
	changes := []LayerPathChange{{Path: "a.go"}, {Path: "go.mod"}, {Path: "b.go"}, {Path: "c.go"}}
	imported := map[string]store_sqlite.InputManifestEntry{"a.go": {}, "go.mod": {}}
	got := selectWorkingTreeBatch(changes, imported, 3)
	require.Equal(t, []LayerPathChange{{Path: "go.mod"}, {Path: "b.go"}, {Path: "c.go"}}, got)
}
