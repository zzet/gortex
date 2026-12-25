//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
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
				if t.Context().Err() != nil {
					if err == nil {
						m.Close()
					}
					return
				}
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

// loggedTurn is one turn that held writers, as its log line describes it.
type loggedTurn struct {
	start, end time.Time
	files      int
	paths      []any
	lost       bool
	message    string
}

type turnLog struct{ entries *observer.ObservedLogs }

func (l turnLog) turns() []loggedTurn {
	var out []loggedTurn
	for _, e := range l.entries.All() {
		fields := e.ContextMap()
		files, ok := fields["step_files"].(int64)
		if !ok {
			continue
		}
		kept, reported := fields["kept"].(bool)
		paths, _ := fields["first_paths"].([]any)
		out = append(out, loggedTurn{
			start: e.Time.Add(-fields["held"].(time.Duration)), end: e.Time,
			files: int(files), paths: paths, lost: reported && !kept, message: e.Message,
		})
	}
	return out
}

// requireBounded checks what steady writers are promised: no turn holds them for
// longer than atMost, and at least byteTurnAfter lies between two turns.
func (l turnLog) requireBounded(t *testing.T, atMost time.Duration) {
	t.Helper()
	turns := l.turns()
	for i, turn := range turns {
		require.Less(t, turn.end.Sub(turn.start), atMost, "turn %d held writers too long", i)
		if i > 0 {
			// The log line is written a moment after the turn ended.
			require.Greater(t, turn.start.Sub(turns[i-1].end), byteTurnAfter-50*time.Millisecond, "turn %d followed too soon", i)
		}
	}
}

func newByteTurnFixture(t *testing.T, configure func(*CheckoutCoordinatorConfig)) (*coordinatorFixture, *CheckoutCoordinator, *CheckoutLifecycle, turnLog) {
	t.Helper()
	core, entries := observer.New(zap.DebugLevel)
	f := newCoordinatorFixture(t)
	gate := NewViewBuildGate()
	gate.Open()
	cfg := CheckoutCoordinatorConfig{Gate: gate, Debounce: 10 * time.Millisecond}
	if configure != nil {
		configure(&cfg)
	}
	c := f.coordinatorWithLogger(t, cfg, zap.New(core))
	require.NoError(t, c.reconcile(t.Context()).Err)
	return f, c, &CheckoutLifecycle{catalog: f.catalog, store: f.store, coordinators: map[string]*CheckoutCoordinator{f.checkoutID: c}}, turnLog{entries}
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

func awaitRefreshed(t *testing.T, ticket *CheckoutRefreshTicket, within time.Duration, why string) {
	t.Helper()
	select {
	case result := <-ticket.Ticket.Done:
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
	case <-time.After(within):
		t.Fatal(why)
	}
}

func shortenByteTurns(t *testing.T, after, limit time.Duration) {
	t.Helper()
	oldAfter, oldPause, oldLimit := byteTurnAfter, byteTurnMaxPause, byteTurnLimit
	byteTurnAfter, byteTurnMaxPause, byteTurnLimit = after, 10*after, limit
	t.Cleanup(func() { byteTurnAfter, byteTurnMaxPause, byteTurnLimit = oldAfter, oldPause, oldLimit })
}

// Writers that never pause must not keep the refresh of an earlier edit waiting
// for as long as they write, and are held for less than 2 s to let it through.
func TestSteadyWritersDoNotHoldBackAnEarlierRefresh(t *testing.T) {
	for _, writers := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d", writers), func(t *testing.T) {
			if writers > 1 {
				shortenByteTurns(t, time.Second, byteTurnLimit)
			}
			f, _, l, log := newByteTurnFixture(t, nil)
			w := startSteadyWriters(t, f, l, writers, func(writer int) string { return fmt.Sprintf("steady%d.go", writer) })
			ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
			awaitRefreshed(t, ticket, 15*time.Second, "the refresh never completed while writers kept editing")
			time.Sleep(byteTurnAfter + 500*time.Millisecond)
			w.stop()
			log.requireBounded(t, 2*time.Second)
			if writers > 1 { // a build can fit between two edits of one writer
				require.NotEmpty(t, log.turns())
			}
			count, median, longest := w.waits(time.Time{}, time.Now())
			t.Logf("%d turns; %d admissions, median %v, longest %v", len(log.turns()), count, median, longest)
		})
	}
}

// A working tree too large for one delta is imported in steps. A writer that
// keeps changing the first path in line must not make every step import that
// path again, and the steps leave the writers their time in between.
func TestSteadyWriterDoesNotStallALargeImport(t *testing.T) {
	shortenByteTurns(t, 400*time.Millisecond, 1500*time.Millisecond)
	f, _, l, log := newByteTurnFixture(t, nil)
	for i := range 3 * importInteractivePaths {
		builderWriteFile(t, f.worktree, fmt.Sprintf("wide%03d.go", i), fmt.Sprintf("package fixture\nfunc Wide%d() {}\n", i))
	}
	w := startSteadyWriters(t, f, l, 2, func(writer int) string { return fmt.Sprintf("a%d.go", writer) })
	ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	awaitRefreshed(t, ticket, 40*time.Second, "the import never finished while writers kept editing")
	w.stop()
	require.Greater(t, len(log.turns()), 2)
	log.requireBounded(t, 2*time.Second)
}

// fixtureGoMod in a step sends its build through the closure builder. Unlike a pass
// over the changed files (holdByteMutation), that one does stop for a writer.
const fixtureGoMod = "module example.invalid/fixture\n\ngo 1.24\n"

// unheld reports whether a waiting writer can stop the build.
func (a *byteMutationAttempt) unheld() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.held
}

// A pass that has begun ends even past the limit, and the refresh completes on it.
// The next step is smaller and comes after a longer pause.
func TestByteTurnPublishesAPassThatRunsPastTheLimit(t *testing.T) {
	shortenByteTurns(t, 100*time.Millisecond, 200*time.Millisecond)
	f, c, l, log := newByteTurnFixture(t, nil)
	overran := 0
	c.dirtyBarrier = func() {
		c.byteMu.Lock()
		a := c.byteAttempt
		c.byteMu.Unlock()
		if a != nil && a.turn && overran < 2 {
			overran++
			time.Sleep(2 * byteTurnLimit)
			if err := a.ctx.Err(); err != nil {
				t.Errorf("the pass was interrupted: %v", err)
			}
		}
	}
	w := startSteadyWriters(t, f, l, 4, func(writer int) string { return fmt.Sprintf("steady%d.go", writer) })
	ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	awaitRefreshed(t, ticket, 15*time.Second, "the refresh never completed")
	require.Eventually(t, func() bool { return len(log.turns()) >= 3 }, 15*time.Second, 20*time.Millisecond)
	w.stop()
	log.requireBounded(t, 2*time.Second)
	turns := log.turns()
	for i, turn := range turns[:2] {
		require.False(t, turn.lost)
		require.Equal(t, "checkout coordinator: build turn between writers ran past its limit", turn.message)
		require.Greater(t, turn.end.Sub(turn.start), byteTurnLimit)
		require.Equal(t, turn.files/byteTurnShrink, turns[i+1].files, "the step after an overrun must be smaller")
		require.Greater(t, turns[i+1].start.Sub(turn.end), byteTurnAfter*time.Duration(2<<i)-50*time.Millisecond, "the pause after an overrun must be longer")
	}
}

// A step that does not fit into a turn is interrupted at the limit, the steps
// get smaller until one does, and an interrupted step costs none of the earlier
// ones: each finished step stands on the one before it.
func TestByteTurnShrinksAStepThatDoesNotFit(t *testing.T) {
	shortenByteTurns(t, 100*time.Millisecond, 500*time.Millisecond)
	var mu sync.Mutex
	var built []CheckoutCycle
	f, c, l, log := newByteTurnFixture(t, func(cfg *CheckoutCoordinatorConfig) {
		cfg.cycleDone = func(out CheckoutCycle) {
			if out.DirtyBuilt {
				mu.Lock()
				built = append(built, out)
				mu.Unlock()
			}
		}
	})
	tooLong := 2 // steps before the first one that fits
	planned := false
	c.cycleBarrier = func(ctx context.Context) {
		mu.Lock()
		again := len(built) == 1 && !planned && byteTurnFrom(ctx) != nil
		mu.Unlock()
		if again { // one more after it, stopped before its pass begins
			planned = true
			<-ctx.Done()
		}
	}
	c.dirtyBarrier = func() {
		c.byteMu.Lock()
		a := c.byteAttempt
		c.byteMu.Unlock()
		if a != nil && a.turn && a.files > 2 && tooLong > 0 && a.unheld() {
			tooLong--
			<-a.ctx.Done()
		}
	}
	builderWriteFile(t, f.worktree, "go.mod", fixtureGoMod)
	for i := range 6 {
		builderWriteFile(t, f.worktree, fmt.Sprintf("wide%d.go", i), fmt.Sprintf("package fixture\nfunc Wide%d() {}\n", i))
	}
	w := startSteadyWriters(t, f, l, 2, func(writer int) string { return fmt.Sprintf("a%d.go", writer) })
	ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	awaitRefreshed(t, ticket, 30*time.Second, "the refresh never completed")
	w.stop()
	log.requireBounded(t, 2*time.Second)
	turns := log.turns()
	require.Greater(t, len(turns), 3)
	require.True(t, turns[0].lost)
	require.Equal(t, importInteractivePaths, turns[0].files)
	for i, turn := range turns[1:] {
		if turns[i].lost { // a slow machine can lose a turn whose step would fit, too
			require.LessOrEqual(t, turn.files, max(1, turns[i].files-1), "the step after an overrun must be smaller")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(built), 2)
	require.True(t, planned)
	for i := 1; i < len(built); i++ {
		require.NotZero(t, built[i].DirtyParentGenerationID, "step %d started over from the commit", i)
	}
}

// When even one file does not fit, writers get longer and longer pauses, and the
// status and the log say why the graph stays behind and which file it is.
func TestByteTurnReportsAStepThatNeverFits(t *testing.T) {
	shortenByteTurns(t, 50*time.Millisecond, 100*time.Millisecond)
	f, c, l, log := newByteTurnFixture(t, nil)
	c.dirtyBarrier = func() {
		c.byteMu.Lock()
		a := c.byteAttempt
		c.byteMu.Unlock()
		if a != nil {
			<-a.ctx.Done()
		}
	}
	builderWriteFile(t, f.worktree, "go.mod", fixtureGoMod) // first in every step
	startSteadyWriters(t, f, l, 1, func(int) string { return "steady.go" })
	editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	require.Eventually(t, func() bool { return len(log.turns()) >= 5 }, 20*time.Second, 20*time.Millisecond)
	turns := log.turns()
	require.Greater(t, turns[4].start.Sub(turns[3].end), 4*byteTurnAfter, "turns that keep nothing must become rare")
	last := turns[4]
	require.Equal(t, "checkout coordinator: refresh is stuck, a single build step does not fit between writers", last.message)
	require.Equal(t, []any{"go.mod"}, last.paths)
	stall, stalled := c.publicationStall(time.Now())
	require.True(t, stalled)
	require.Regexp(t, "^"+stallReasonTurnPrefix+"(planning|working_tree:[a-z_]+)$", stall.StallReason)
	require.GreaterOrEqual(t, stall.ConsecutiveNonpublishingCycles, 4)
	t.Logf("stuck on %v, reported as %s", last.paths, stall.StallReason)
}

// A commit layer takes as long as the trees differ. In a turn it is built while
// writers pass, and the next turn routes it instead of building it again.
func TestByteTurnBuildsACommitLayerBesideWriters(t *testing.T) {
	shortenByteTurns(t, 200*time.Millisecond, 500*time.Millisecond)
	built := make(chan CheckoutCycle, 8)
	f, c, l, _ := newByteTurnFixture(t, func(cfg *CheckoutCoordinatorConfig) {
		cfg.cycleDone = func(out CheckoutCycle) {
			if out.CommitBuilt {
				built <- out
			}
		}
	})
	before := f.route().CommitGenerationID
	started, release := make(chan struct{}, 8), make(chan struct{})
	// Only a turn gets through here: without it the second build in a row would
	// be held until it is done (holdCommitBuild). A turn needs no such hold.
	c.cycleBarrier = func(ctx context.Context) { c.commitStopped = byteTurnFrom(ctx) != nil }
	c.commitBuildBarrier = func(ctx context.Context) {
		if byteTurnFrom(ctx) == nil {
			<-ctx.Done() // never fits between two writes
			return
		}
		if c.overdueCommitBuild() != nil || byteMutationWanted(ctx) {
			t.Error("the build is treated as if writers waited for it")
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

// Whether a borrowed parent can carry a commit layer is only known once the build
// is planned, when a turn has let the writers pass. The fallback to the primary
// would route its layer without the cycle lock, so it belongs to the next cycle.
func TestByteTurnLeavesADeclinedParentToTheNextCycle(t *testing.T) {
	shortenByteTurns(t, time.Second, time.Minute)
	tree := map[string]string{
		"go.mod": "module example.invalid/declined\n\ngo 1.24\n",
		"hub.go": "package declined\n\nfunc Hub(x int) int { return x }\n",
	}
	for i := range 6 {
		tree[fmt.Sprintf("caller%d.go", i)] = fmt.Sprintf("package declined\n\nfunc Caller%d() int { return Hub(%d) }\n", i, i)
	}
	cfg := config.Default().Index
	cfg.AffectedByReresolveMax = 4
	f := newParityFixture(t, tree, cfg)
	commit := func(root string, hub string) {
		for i := range 16 {
			builderWriteFile(t, root, fmt.Sprintf("branch%02d.go", i), fmt.Sprintf("package declined\n\nfunc Branch%d() {}\n", i))
		}
		if hub != "" {
			builderWriteFile(t, root, "hub.go", hub)
		}
		builderGit(t, root, "add", "-A")
		builderGit(t, root, "commit", "-m", "branch")
	}
	sibling, siblingRoot := f.addCheckout(t, "sibling")
	commit(siblingRoot, "")
	parent := sibling.reconcile(t.Context())
	require.NoError(t, parent.Err)
	c, root := f.addCheckout(t, "child")
	commit(root, "package declined\n\nfunc Hub(x, y int) int { return x + y }\n")
	c.byteDemand = 1 // a waiting writer keeps the coordinator's own cycles out
	t.Cleanup(func() { c.decrementByteDemand() })

	turn := func() (CheckoutCycle, *byteMutationAttempt) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		a := &byteMutationAttempt{parent: ctx, ctx: ctx, cancel: cancel, done: make(chan struct{}), turn: true, files: importInteractivePaths}
		ctx = context.WithValue(ctx, byteMutationAttemptKey{}, a)
		c.cycleMu.Lock()
		unlock := sync.OnceFunc(c.cycleMu.Unlock)
		defer unlock()
		c.holdWriters(a)
		c.limitTurn(a)
		defer a.limit.Stop()
		out := c.reconcile(context.WithValue(ctx, byteTurnUnlockKey{}, unlock))
		require.NoError(t, out.Err)
		if out.Rescheduled {
			require.True(t, a.kept)
			require.True(t, c.cycleMu.TryLock(), "writers must pass while the commit layer is built")
			c.cycleMu.Unlock()
			require.Zero(t, f.routeOf(t, c.checkoutID).CommitGenerationID, "a cycle without the lock must not touch the route")
		}
		return out, a
	}
	out, _ := turn()
	require.True(t, out.Rescheduled)
	require.False(t, out.CommitBuilt, "the parent was declined before anything was written")
	out, _ = turn()
	require.True(t, out.Rescheduled)
	require.True(t, out.CommitBuilt, "the next turn must not try the declined parent again")
	out, last := turn()
	require.False(t, out.Rescheduled)
	require.False(t, out.CommitBuilt)
	require.True(t, last.kept, "routing a finished layer is progress")
	row, found := f.generation(f.routeOf(t, c.checkoutID).CommitGenerationID)
	require.True(t, found)
	require.Equal(t, f.anchor, row.BaseGenerationID)
	require.Zero(t, countGenerationsWithBase(t, f, parent.CommitGenerationID, ""))
}

// byteTurnClock is a coordinator with one waiting refresh and no store, for the
// rules that only depend on time.
type byteTurnClock struct {
	*CheckoutCoordinator
	t *testing.T
}

func inByteTurnClock(t *testing.T, test func(t *testing.T, c byteTurnClock)) {
	synctest.Test(t, func(t *testing.T) {
		c := &CheckoutCoordinator{refreshWaiters: map[uint64]*checkoutRefreshRequest{1: {admittedAt: time.Now()}}, byteHeldSince: time.Now()}
		test(t, byteTurnClock{c, t})
	})
}

func (c byteTurnClock) begin() (*byteMutationAttempt, func(), bool) {
	ctx, finish, ok := c.beginByteMutationAttempt(c.t.Context())
	return byteTurnFrom(ctx), finish, ok
}

func (c byteTurnClock) edit() {
	if idle, _ := c.acquirePhysicalDemand(); idle {
		c.cycleMu.Unlock()
	} else {
		c.decrementByteDemand()
	}
}

// awaitTurn keeps editing until the next turn is due, and returns how long that
// took.
func (c byteTurnClock) awaitTurn() time.Duration {
	start := time.Now()
	for time.Since(start) < time.Hour {
		c.edit()
		c.byteMu.Lock()
		due := c.byteTurnDueLocked(c.oldestCheckoutRefresh())
		c.byteMu.Unlock()
		if due {
			return time.Since(start)
		}
		time.Sleep(100 * time.Millisecond)
	}
	c.t.Fatal("no turn is ever due")
	return 0
}

// run holds the writers for one turn that works for as long as it is told, or
// until it is interrupted, and returns its step size. One that publishes is a
// pass over the changed files, which is not interrupted.
func (c byteTurnClock) run(lane bool, work time.Duration, publishes bool) int {
	c.awaitTurn()
	turn, finish, ok := c.begin()
	require.True(c.t, ok)
	require.NotNil(c.t, turn)
	idle, _ := c.acquirePhysicalDemand()
	require.False(c.t, idle)
	c.holdWriters(turn)
	c.limitTurn(turn)
	if lane {
		c.startTurnStep(turn.ctx, turn)
	}
	ctx := context.WithValue(turn.ctx, byteMutationAttemptKey{}, turn)
	_ = holdByteMutation(ctx, publishes)
	select {
	case <-time.After(work):
		if publishes {
			turn.commit()
		}
	case <-turn.ctx.Done():
	}
	_ = holdByteMutation(ctx, false)
	finish()
	c.decrementByteDemand()
	return turn.files
}

// Whoever waits when a turn ends goes before the next turn, and writers that
// arrive later do not postpone it again.
func TestWaitingWritersGoBeforeTheNextByteTurn(t *testing.T) {
	inByteTurnClock(t, func(t *testing.T, c byteTurnClock) {
		c.byteHeldSince = time.Time{}
		turn, finish, ok := c.begin()
		require.True(t, ok)
		require.Nil(t, turn, "nothing held the refresh back yet")
		idle, _ := c.acquirePhysicalDemand()
		require.False(t, idle)
		finish()
		_, _, ok = c.begin()
		require.False(t, ok, "a writer goes before a build that is not overdue")

		require.InDelta(t, byteTurnAfter, c.awaitTurn(), float64(100*time.Millisecond))
		turn, finish, ok = c.begin()
		require.True(t, ok)
		require.NotNil(t, turn)
		_, wait := c.acquirePhysicalDemand()
		require.Nil(t, wait, "writers pass until the turn asks for the cycle lock")
		c.holdWriters(turn)
		c.limitTurn(turn)
		_, wait = c.acquirePhysicalDemand()
		require.NotNil(t, wait)
		require.NoError(t, turn.ctx.Err(), "a writer must not interrupt a turn")
		turn.commit()
		finish()
		<-wait

		_, late := c.acquirePhysicalDemand() // arrives after the turn
		require.Nil(t, late)
		time.Sleep(2 * byteTurnAfter)
		for range 2 {
			require.False(t, c.decrementByteDemand())
			_, _, ok = c.begin()
			require.False(t, ok, "three writers waited when the turn ended")
		}
		require.True(t, c.decrementByteDemand(), "the next turn is due although a writer waits")
		turn, finish, ok = c.begin()
		require.True(t, ok)
		require.NotNil(t, turn)
		delete(c.refreshWaiters, 1)
		finish()
		require.True(t, c.byteHeldSince.IsZero(), "no refresh waits any more")
	})
}

// A build in a turn knows of the writers that wait, so it leaves the enrichment to
// the follow-up, but they stop it only at the limit, and a pass that has begun
// ends even then.
func TestByteTurnAndTheHoldOfAPass(t *testing.T) {
	for _, inPass := range []bool{false, true} {
		inByteTurnClock(t, func(t *testing.T, c byteTurnClock) {
			c.awaitTurn()
			turn, finish, ok := c.begin()
			require.True(t, ok)
			require.NotNil(t, turn)
			defer finish()
			ctx := context.WithValue(turn.ctx, byteMutationAttemptKey{}, turn)
			c.holdWriters(turn)
			c.limitTurn(turn)
			require.False(t, byteMutationWanted(ctx))
			c.acquirePhysicalDemand()
			defer c.decrementByteDemand()
			require.True(t, byteMutationWanted(ctx))
			require.NoError(t, holdByteMutation(ctx, true))
			waiting, _ := openToByteMutation(ctx)
			require.True(t, waiting, "the enrichment must be skipped")
			if !inPass {
				require.NoError(t, holdByteMutation(ctx, false), "the turn is not over")
			}
			time.Sleep(byteTurnLimit + time.Millisecond)
			if inPass {
				require.NoError(t, ctx.Err(), "the pass that has begun must end")
				require.Error(t, holdByteMutation(ctx, false))
			}
			require.ErrorIs(t, context.Cause(ctx), errByteMutationHandoff)
		})
	}
}

// Every turn is followed by an undisturbed pause for the writers. It doubles with
// each turn that kept nothing or ran past its limit, and is back to normal after
// a step that fit.
func TestByteTurnPauses(t *testing.T) {
	inByteTurnClock(t, func(t *testing.T, c byteTurnClock) {
		var pauses []time.Duration
		pause := func(lane bool, work time.Duration, publishes bool) {
			c.run(lane, work, publishes)
			pauses = append(pauses, c.awaitTurn().Round(time.Second))
		}
		const quick = 50 * time.Millisecond
		pause(true, quick, true)
		pause(true, time.Hour, false)
		pause(false, time.Hour, false) // another checkout's build kept the lane
		pause(true, quick, false)      // failed, or outdated before it could publish
		for range 5 {
			pause(true, time.Hour, false)
		}
		pause(true, quick, true)
		pause(true, 2*byteTurnLimit, true)
		pause(true, 2*byteTurnLimit, true)
		pause(true, quick, true)
		s := time.Second
		require.Equal(t, []time.Duration{3 * s, 6 * s, 12 * s, 24 * s, 48 * s, 96 * s, 192 * s, 300 * s, 300 * s, 3 * s, 6 * s, 12 * s, 3 * s}, pauses)
	})
}

// A break in the edits that brings no progress does not end the backoff. It only
// counts toward the pause.
func TestByteTurnBackoffOutlastsABreakInTheEdits(t *testing.T) {
	for _, tc := range []struct{ quiet, next time.Duration }{
		{4 * time.Minute, byteTurnMaxPause - 4*time.Minute},
		{2 * byteTurnMaxPause, 0},
	} {
		inByteTurnClock(t, func(t *testing.T, c byteTurnClock) {
			for range 7 {
				c.run(true, time.Hour, false)
			}
			build, finish, ok := c.begin()
			require.True(t, ok)
			require.Nil(t, build, "the next turn is 5 minutes away")
			time.Sleep(tc.quiet)
			c.acquirePhysicalDemand() // interrupts the build
			finish()
			c.decrementByteDemand()
			require.Equal(t, tc.next, c.awaitTurn().Round(time.Second), "after %v without an edit", tc.quiet)
			c.run(true, time.Hour, false)
			require.Equal(t, byteTurnMaxPause, c.awaitTurn().Round(time.Second), "the turn after the next one")
		})
	}
}

// A step that took too long makes the next one smaller even if it published. One
// that left room lets it grow, but not beyond what should still fit.
func TestByteTurnStepSize(t *testing.T) {
	inByteTurnClock(t, func(t *testing.T, c byteTurnClock) {
		long, limit := time.Hour, byteTurnLimit
		var sizes []int
		for _, turn := range []struct {
			lane      bool
			work      time.Duration
			publishes bool
		}{
			{false, long, false}, // never got the build lane
			{true, long, false},
			{true, long, false},
			{true, limit * 3 / 4, true}, // fits, without room for more
			{true, limit / 4, true},
			{true, limit / 100, true},
			{true, limit * 2, true},
			{true, limit / 100, true},
		} {
			sizes = append(sizes, c.run(turn.lane, turn.work, turn.publishes))
		}
		require.Equal(t, []int{32, 32, 8, 2, 2, 6, 32, 8}, sizes)
		require.Equal(t, importInteractivePaths, c.byteTurnFiles)

		// Work after the commit point is not interrupted, such as a chain fold.
		c.awaitTurn()
		turn, finish, _ := c.begin()
		c.holdWriters(turn)
		c.limitTurn(turn)
		c.startTurnStep(turn.ctx, turn)
		turn.commit()
		time.Sleep(limit * 2)
		finish()
		require.Equal(t, importInteractivePaths/byteTurnShrink, c.byteTurnFiles)
		require.Equal(t, 1, c.byteTurnsLost)
	})
}

// One edited file is one step, and it serves every refresh that waits. If it runs
// past the limit, the pause still grows, although nothing waits after it. A build
// that writers waited for does not end the backoff either.
func TestByteTurnBackoffOutlastsARefreshedCheckout(t *testing.T) {
	inByteTurnClock(t, func(t *testing.T, c byteTurnClock) {
		waiting := c.refreshWaiters
		holdBack := func() {
			c.byteDemand++
			_, _, ok := c.begin()
			require.False(t, ok)
			c.decrementByteDemand()
		}
		serve := func(work time.Duration) {
			c.awaitTurn()
			turn, finish, ok := c.begin()
			require.True(t, ok)
			require.NotNil(t, turn)
			c.holdWriters(turn)
			c.limitTurn(turn)
			c.startTurnStep(turn.ctx, turn)
			turn.commit()
			time.Sleep(work)
			c.refreshWaiters = nil
			finish()
			require.True(t, c.byteHeldSince.IsZero())
			waiting[1].admittedAt = time.Now()
			c.refreshWaiters = waiting // the next edit
			holdBack()
		}
		serve(2 * byteTurnLimit)
		require.InDelta(t, 2*byteTurnAfter, c.awaitTurn(), float64(200*time.Millisecond))
		serve(2 * byteTurnLimit)
		require.Equal(t, importInteractivePaths/byteTurnShrink/byteTurnShrink, c.byteTurnFiles)

		build := func(writerWaits bool) {
			build, finish, ok := c.begin()
			require.True(t, ok)
			require.Nil(t, build)
			a := c.byteAttempt
			require.NoError(t, holdByteMutation(context.WithValue(a.ctx, byteMutationAttemptKey{}, a), true))
			if writerWaits {
				c.acquirePhysicalDemand()
				defer c.decrementByteDemand()
			}
			a.commit()
			finish()
		}
		build(true)
		require.Equal(t, 2, c.byteTurnsLost)
		build(false)
		require.Zero(t, c.byteTurnsLost)
		holdBack()
		serve(byteTurnLimit / 2)
		require.Zero(t, c.byteTurnsLost)
	})
}

// While another checkout's long build keeps the lane, turns cannot build. They
// must not take the writers' time one after the other either.
func TestByteTurnWithoutTheBuildLaneIsNotRepeatedAtOnce(t *testing.T) {
	shortenByteTurns(t, 200*time.Millisecond, 200*time.Millisecond)
	f, c, l, log := newByteTurnFixture(t, nil)
	release, err := c.gate.Acquire(t.Context(), ViewBuildInteractive)
	require.NoError(t, err)
	w := startSteadyWriters(t, f, l, 1, func(int) string { return "steady.go" })
	ticket := editOnce(t, f, l, "earlier.go", "package fixture\nfunc Earlier() {}\n")
	require.Eventually(t, func() bool { return len(log.turns()) >= 3 }, 20*time.Second, 20*time.Millisecond)
	for _, turn := range log.turns() {
		require.Equal(t, "checkout coordinator: build turn between writers did not get the build lane", turn.message)
	}
	log.requireBounded(t, 2*time.Second)
	release()
	awaitRefreshed(t, ticket, 15*time.Second, "the refresh never completed after the lane was free")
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
