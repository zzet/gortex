package reach

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const (
	seedA = "a/a.go::A"
	seedB = "b/b.go::B"
)

// repoTopologyStore holds repositories a and b, one caller-callee pair in a and
// one function in b, plus the extra edges given.
func repoTopologyStore(t *testing.T, extra ...*graph.Edge) *store_sqlite.Store {
	t.Helper()
	store := openTopologyScopeStore(t)
	store.AddBatch([]*graph.Node{
		{ID: seedA, Kind: graph.KindFunction, Name: "A", FilePath: "a/a.go", RepoPrefix: "a"},
		{ID: "a/a.go::CallsA", Kind: graph.KindFunction, Name: "CallsA", FilePath: "a/a.go", RepoPrefix: "a"},
		{ID: seedB, Kind: graph.KindFunction, Name: "B", FilePath: "b/b.go", RepoPrefix: "b"},
		{ID: "dep::x::X", Kind: graph.KindFunction, Name: "X"},
	}, append([]*graph.Edge{
		{From: "a/a.go::CallsA", To: seedA, Kind: graph.EdgeCalls, Confidence: 1},
	}, extra...))
	return store
}

// awaitCoupling waits until done holds for the coupling of g.
func awaitCoupling(t *testing.T, g graph.Store, done func(*repoCoupling) bool) {
	t.Helper()
	deadline := time.Now().Add(topologyScopeWait)
	for {
		topology.mu.Lock()
		ok := topology.coupling.store == g && done(&topology.coupling)
		topology.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the repository coupling read never landed")
		}
		time.Sleep(time.Millisecond)
	}
}

// awaitRepoCoupling reads the coupling of g and waits until it is known.
func awaitRepoCoupling(t *testing.T, g graph.Store) {
	t.Helper()
	ensureRepoCoupling(g)
	awaitCoupling(t, g, func(c *repoCoupling) bool { return c.ready })
}

// admitted reports whether begin returns within topologyScopeWait.
func admitted[F any](begin func() F) (F, bool) {
	done := make(chan F, 1)
	go func() { done <- begin() }()
	select {
	case finish := <-done:
		return finish, true
	case <-time.After(topologyScopeWait):
		var none F
		return none, false
	}
}

func lookupWithin(t *testing.T, g graph.Store, seed string, within time.Duration) bool {
	t.Helper()
	done := make(chan bool, 1)
	go func() {
		_, _, _, hit, status := LookupContext(context.Background(), g, seed)
		done <- hit && !status.Incomplete()
	}()
	select {
	case exact := <-done:
		if !exact {
			t.Fatalf("lookup of %s was not an exact hit", seed)
		}
		return true
	case <-time.After(within):
		return false
	}
}

func TestRepoTopologyMutationsHoldOnlyTheirRepository(t *testing.T) {
	store := repoTopologyStore(t)
	awaitRepoCoupling(t, store)
	finishA := BeginRepoTopologyMutation(store, "a")
	status := Topology(store, "a", "b")
	if want := []RepositoryTopologyGate{{Repo: "a", TopologyGate: TopologyGate{Writers: 1}}, {Repo: "b"}}; status.Coupling != "ready" ||
		status.WholeGraph != (TopologyGate{}) || !reflect.DeepEqual(status.Repositories, want) {
		finishA(false, nil)
		t.Fatalf("topology status beside a mutation of a = %+v, want coupling ready, only a's gate held", status)
	}
	if got, want := writersOf(status), []TopologyWriter{{Repo: "a", State: "holding"}}; !reflect.DeepEqual(got, want) {
		finishA(false, nil)
		t.Fatalf("topology writers beside a mutation of a = %+v, want %+v", status.Writers, want)
	}

	finishB, ok := admitted(func() func(bool, []string) { return BeginRepoTopologyMutation(store, "b") })
	if !ok {
		finishA(false, nil)
		t.Fatal("a mutation of b queued behind a mutation of a")
	}
	finishB(false, nil)
	if !lookupWithin(t, store, seedB, topologyScopeWait) {
		finishA(false, nil)
		t.Fatal("a lookup in b waited for a mutation of a")
	}

	blocked := make(chan bool, 1)
	go func() {
		_, _, _, hit, status := LookupContext(context.Background(), store, seedA)
		blocked <- hit && !status.Incomplete()
	}()
	whole := make(chan func(bool), 1)
	go func() { whole <- BeginTopologyMutation(store) }()
	select {
	case <-blocked:
		t.Fatal("a lookup in a escaped a mutation of a")
	case <-whole:
		t.Fatal("a whole-graph mutation entered beside a mutation of a")
	case <-time.After(20 * time.Millisecond):
	}
	if got, want := writersOf(Topology(store)), []TopologyWriter{{Repo: "a", State: "holding"}, {WholeGraph: true, State: "waiting"}}; !reflect.DeepEqual(got, want) {
		finishA(false, nil)
		(<-whole)(false)
		t.Fatalf("topology writers with a whole-graph mutation queued behind a = %+v, want %+v", got, want)
	}
	finishA(true, []string{"a/a.go"})
	finishWhole := <-whole
	finishWhole(false)
	select {
	case exact := <-blocked:
		if !exact {
			t.Fatal("the lookup released by the mutation was not an exact hit")
		}
	case <-time.After(topologyScopeWait):
		t.Fatal("a lookup in a stayed blocked after the mutation finished")
	}
}

func TestLookupBatchKeepsCallersDuringIndependentRepoSave(t *testing.T) {
	store := repoTopologyStore(t)
	awaitRepoCoupling(t, store)
	defer BeginRepoTopologyMutation(store, "b")(false, nil)
	// Use the lookup's own deadline, not an explicit coordination cap.
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		d1, _, _, hit, status := LookupBatchContext(t.Context(), store, []string{seedB, seedA})
		if !hit || !status.Truncated || !status.MutationRunning || status.Pending || joinIDs(d1) != "a/a.go::CallsA" {
			t.Fatalf("d1=%v hit=%v status=%+v, want the independent caller and a save warning", d1, hit, status)
		}
		if time.Since(started) >= lookupTimeout {
			t.Fatal("the held repository consumed the whole lookup")
		}
	})
}

func TestRepoTopologyMutationRetiresCoupledRecords(t *testing.T) {
	bFiles := []string{"b/b.go"}
	cases := []struct {
		name     string
		extra    []*graph.Edge
		bind     []*graph.Edge // bound inside the mutation of b
		prefix   string
		frontier []string
		retireA  bool
	}{
		{name: "independent", prefix: "b", frontier: bFiles},
		{name: "joined by an edge", prefix: "b", frontier: bFiles, retireA: true, extra: []*graph.Edge{
			{From: seedB, To: seedA, Kind: graph.EdgeCalls, Confidence: 1},
		}},
		{name: "joined through an unowned node", prefix: "b", frontier: bFiles, retireA: true, extra: []*graph.Edge{
			{From: seedB, To: "dep::x::X", Kind: graph.EdgeCalls, Confidence: 1},
			{From: "dep::x::X", To: seedA, Kind: graph.EdgeValueFlow, Confidence: 1},
		}},
		{name: "joined by a reference the mutation bound", prefix: "b", frontier: bFiles, retireA: true, bind: []*graph.Edge{
			{From: seedB, To: seedA, Kind: graph.EdgeReferences, Confidence: 1},
		}},
		{name: "joined through an unowned node the mutation reached", prefix: "b", frontier: bFiles, retireA: true,
			extra: []*graph.Edge{{From: "dep::x::X", To: seedA, Kind: graph.EdgeValueFlow, Confidence: 1}},
			bind:  []*graph.Edge{{From: seedB, To: "dep::x::X", Kind: graph.EdgeCalls, Confidence: 1}},
		},
		{name: "a reference bound inside another repository", prefix: "b", frontier: []string{"a/a.go", "b/b.go"}, retireA: true, bind: []*graph.Edge{
			{From: "a/a.go::CallsA", To: seedA, Kind: graph.EdgeReferences, FilePath: "a/a.go", Confidence: 1},
		}},
		{name: "edges anywhere", prefix: "b", retireA: true},
		{name: "unknown repository", prefix: "", frontier: bFiles, retireA: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := repoTopologyStore(t, tc.extra...)
			awaitRepoCoupling(t, store)
			BuildIndex(store)
			finish := BeginRepoTopologyMutation(store, tc.prefix)
			if tc.bind != nil {
				store.AddBatch(nil, tc.bind)
			}
			finish(true, tc.frontier)
			awaitCouplingLearned(t, store)

			if _, _, _, hit, _ := LookupCached(store, seedB); hit {
				t.Fatal("the mutated repository kept its records")
			}
			if _, _, _, hit, _ := LookupCached(store, seedA); hit == tc.retireA {
				t.Fatalf("record of a hit=%v after a mutation of %q, want %v", hit, tc.prefix, !tc.retireA)
			}
		})
	}
}

func TestFilesInComparesWholeNames(t *testing.T) {
	repos := []string{"api", "team/web"}
	for file, want := range map[string]bool{
		"api/a.go": true, "team/web/w.ts": true, "apis/a.go": false, "team/api/a.go": false, "team/a.go": false, "a.go": false, "": false,
	} {
		if got := filesIn(repos, []string{"api/first.go", file}); got != want {
			t.Errorf("%q lies in %v: %v, want %v", file, repos, got, want)
		}
	}
}

// An unowned node that gains its first edge into a repository joins it with
// every repository that has an edge into the node.
func TestRepoCouplingLearnsAnUnownedNodeTurnedHub(t *testing.T) {
	store := repoTopologyStore(t, &graph.Edge{From: seedA, To: "dep::x::X", Kind: graph.EdgeCalls, Confidence: 1})
	awaitRepoCoupling(t, store)
	finish := BeginRepoTopologyMutation(store, "b")
	store.AddBatch(nil, []*graph.Edge{{From: "dep::x::X", To: seedB, Kind: graph.EdgeValueFlow, Confidence: 1}})
	finish(true, []string{"b/b.go"})
	awaitCouplingLearned(t, store)

	BuildIndex(store)
	finish = BeginRepoTopologyMutation(store, "a")
	store.AddBatch(
		[]*graph.Node{{ID: "a/c.go::C", Kind: graph.KindFunction, Name: "C", FilePath: "a/c.go", RepoPrefix: "a"}},
		[]*graph.Edge{{From: "a/c.go::C", To: seedA, Kind: graph.EdgeCalls, Confidence: 1}},
	)
	finish(true, []string{"a/c.go"})
	if _, _, _, hit, _ := LookupCached(store, seedB); hit {
		t.Fatal("a new caller in a reaches b through an unowned node, but the records of b were kept")
	}
}

// A whole-graph mutation can join repositories anywhere, so the coupling is
// read again before a mutation of one repository narrows.
func TestWholeGraphMutationForgetsRepoCoupling(t *testing.T) {
	store := repoTopologyStore(t)
	awaitRepoCoupling(t, store)

	finish := BeginTopologyMutation(store)
	store.AddBatch(nil, []*graph.Edge{{From: seedB, To: seedA, Kind: graph.EdgeCalls, Confidence: 1}})
	finish(true)

	awaitRepoCoupling(t, store)
	BuildIndex(store)
	BeginRepoTopologyMutation(store, "b")(true, []string{})
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("a mutation of b kept the records of a after an edge joined them")
	}
}

// Without a coupling source every repository mutation holds the whole graph.
func TestRepoTopologyMutationWithoutCouplingHoldsTheWholeGraph(t *testing.T) {
	g, ids := newCallChain(t, 3)
	BuildIndex(g)
	if coupling := Topology(g).Coupling; coupling != "unsupported" {
		t.Fatalf("coupling of a store without a coupling source = %q, want unsupported", coupling)
	}
	BeginRepoTopologyMutation(g, "b")(true, []string{})
	if _, _, _, hit, _ := LookupCached(g, ids[2]); hit {
		t.Fatal("a repository mutation of a store without coupling kept unrelated records")
	}
}

// slowCouplingStore holds its coupling read until release and then reports no
// pairs, or err.
type slowCouplingStore struct {
	*store_sqlite.Store
	release chan struct{}
	err     error
	reads   atomic.Int32
}

func (s *slowCouplingStore) RepoCouplingPairs(ctx context.Context) ([][2]string, error) {
	s.reads.Add(1)
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return nil, s.err
}

// A mutation never waits for the coupling read; it holds the whole graph
// until the read lands, and what it bound meanwhile is added to the read's
// result, whose snapshot may predate it.
func TestRepoTopologyMutationDoesNotWaitForTheCouplingRead(t *testing.T) {
	store := &slowCouplingStore{Store: repoTopologyStore(t), release: make(chan struct{})}
	started := time.Now()
	finish := BeginRepoTopologyMutation(store, "b")
	if status := Topology(store); status.Coupling != "reading" || status.WholeGraph.Writers != 1 || status.LastRead != nil {
		finish(false, nil)
		t.Fatalf("topology status while the coupling is read = %+v, want reading, the mutation holding the whole graph", status)
	}
	store.AddBatch(nil, []*graph.Edge{{From: seedB, To: seedA, Kind: graph.EdgeReferences, Confidence: 1}})
	finish(true, []string{"b/b.go"})
	if waited := time.Since(started); waited > time.Second {
		t.Fatalf("a mutation waited %s for the coupling read", waited)
	}

	close(store.release)
	awaitCoupling(t, store, func(c *repoCoupling) bool { return c.ready && !c.learnBusy })
	if status := Topology(store); status.Coupling != "ready" || status.LastRead == nil ||
		status.LastRead.Scope != "store" || status.LastRead.Outcome != "ready" || status.LastRead.TookMS < 0 {
		t.Fatalf("topology status after the read landed = %+v, want ready with the store read recorded", status)
	}
	BuildIndex(store)
	BeginRepoTopologyMutation(store, "b")(true, []string{})
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("the coupling lost an edge bound while it was being read")
	}
}

// writersOf is status.Writers without their times, which it checks are set.
func writersOf(status TopologyStatus) []TopologyWriter {
	var out []TopologyWriter
	for _, writer := range status.Writers {
		if writer.SinceUnixMS <= 0 || writer.ForMS < 0 {
			return nil
		}
		writer.SinceUnixMS, writer.ForMS = 0, 0
		out = append(out, writer)
	}
	return out
}

// Writers that took or began waiting for their gates at the same instant, as
// two mutations do on a clock too coarse to tell them apart, list the holder
// before the writer waiting behind it, whatever their repositories.
func TestTopologyListsHoldersBeforeWaitersAmongEquals(t *testing.T) {
	store := repoTopologyStore(t)
	since := time.Now()
	waiting := &topologyWriter{wholeGraph: true, since: since}
	holding := &topologyWriter{repo: "a", holding: true, since: since}
	state := topology
	state.mu.Lock()
	if state.writers == nil {
		state.writers = make(map[*topologyWriter]struct{})
	}
	state.writers[waiting], state.writers[holding] = struct{}{}, struct{}{}
	state.mu.Unlock()
	t.Cleanup(func() {
		state.mu.Lock()
		delete(state.writers, waiting)
		delete(state.writers, holding)
		state.mu.Unlock()
	})

	want := []TopologyWriter{{Repo: "a", State: "holding"}, {WholeGraph: true, State: "waiting"}}
	if got := writersOf(Topology(store)); !reflect.DeepEqual(got, want) {
		t.Fatalf("topology writers that started together = %+v, want the holder first: %+v", got, want)
	}
}

// heldCouplingStore reads its coupling only once hold is closed, or at once
// while hold is nil, and gives up when the read's budget ends.
type heldCouplingStore struct {
	*store_sqlite.Store
	hold chan struct{}
	// stopped, when set, is closed once a held read gives up.
	stopped chan struct{}
}

func (s *heldCouplingStore) RepoCouplingPairs(ctx context.Context) ([][2]string, error) {
	if s.hold != nil {
		select {
		case <-s.hold:
		case <-ctx.Done():
			if s.stopped != nil {
				close(s.stopped)
			}
			return nil, ctx.Err()
		}
	}
	return s.Store.RepoCouplingPairs(ctx)
}

// Until the coupling is known, a repository mutation holds the whole graph,
// so a mutation of another, unrelated repository waits for it: while the read
// is in flight, after a whole-graph mutation forgot the coupling, and until a
// later read succeeds once one ran past its budget. Topology names the
// holder and the waiter, which is how a stalled repository can be traced to a
// mutation of another one.
func TestRepoMutationsHoldTheWholeGraphUntilTheCouplingIsKnown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		coupling string
		prepare  func(t *testing.T, store *heldCouplingStore)
	}{
		{
			name:     "read in flight",
			coupling: "reading",
			prepare: func(_ *testing.T, store *heldCouplingStore) {
				store.hold = make(chan struct{})
			},
		},
		{
			name:     "forgotten by a whole-graph mutation",
			coupling: "reading",
			prepare: func(t *testing.T, store *heldCouplingStore) {
				awaitRepoCoupling(t, store)
				store.hold = make(chan struct{})
				BeginTopologyMutation(store)(true)
			},
		},
		{
			name:     "read past its budget",
			coupling: "missed",
			prepare: func(t *testing.T, store *heldCouplingStore) {
				saved := couplingStoreReadBudget
				couplingStoreReadBudget = 50 * time.Millisecond
				t.Cleanup(func() { couplingStoreReadBudget = saved })
				store.hold = make(chan struct{})
				ensureRepoCoupling(store)
				awaitCoupling(t, store, func(c *repoCoupling) bool { return c.missed })
				// The timer that ends the read can fire a little early on
				// Windows (49.3 ms for a 50 ms budget), so allow 5 ms.
				minTook := float64((couplingStoreReadBudget - 5*time.Millisecond).Milliseconds())
				if read := Topology(store).LastRead; read == nil || read.Outcome != "timed_out" || read.TookMS < minTook {
					t.Fatalf("last coupling read = %+v, want one that timed out after its budget", read)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &heldCouplingStore{Store: repoTopologyStore(t)}
			tc.prepare(t, store)
			finishA := BeginRepoTopologyMutation(store, "a")
			queued := make(chan func(bool, []string), 1)
			go func() { queued <- BeginRepoTopologyMutation(store, "b") }()
			select {
			case finishB := <-queued:
				finishB(false, nil)
				finishA(false, nil)
				t.Fatal("a mutation of b entered beside a mutation of a whose coupling is not known")
			case <-time.After(50 * time.Millisecond):
			}
			status := Topology(store)
			want := []TopologyWriter{{Repo: "a", WholeGraph: true, State: "holding"}, {Repo: "b", WholeGraph: true, State: "waiting"}}
			if got := writersOf(status); status.Coupling != tc.coupling || status.WholeGraph != (TopologyGate{Writers: 1, WritersWaiting: 1}) || !reflect.DeepEqual(got, want) {
				finishA(false, nil)
				(<-queued)(false, nil)
				t.Fatalf("topology status = %+v, want coupling %s with a holding and b waiting for the whole graph", status, tc.coupling)
			}
			finishA(false, nil)
			select {
			case finishB := <-queued:
				finishB(false, nil)
			case <-time.After(topologyScopeWait):
				t.Fatal("the mutation of b was not admitted once a finished")
			}
			if writers := Topology(store).Writers; len(writers) != 0 {
				t.Fatalf("finished mutations still listed: %+v", writers)
			}
			// Let a read still in flight land before the store closes.
			close(store.hold)
			awaitCoupling(t, store, func(c *repoCoupling) bool { return !c.seeding })
		})
	}
}

// setCouplingRetryDelay replaces the first delay between a failed coupling
// read and the next one.
func setCouplingRetryDelay(t *testing.T, delay time.Duration) {
	t.Helper()
	topology.mu.Lock()
	saved := couplingRetryDelay
	couplingRetryDelay = delay
	topology.mu.Unlock()
	t.Cleanup(func() {
		topology.mu.Lock()
		couplingRetryDelay = saved
		topology.mu.Unlock()
	})
}

// A failed coupling read is not final. Mutations hold the whole graph while
// the coupling is unknown, and do not read it again before the retry delay has
// passed; the first one after it does, and once that read succeeds, unrelated
// repositories change beside each other again.
func TestFailedCouplingReadIsRetriedAfterItsDelay(t *testing.T) {
	store := &slowCouplingStore{Store: repoTopologyStore(t), release: make(chan struct{}), err: context.DeadlineExceeded}
	close(store.release)
	setCouplingRetryDelay(t, time.Hour)
	BeginRepoTopologyMutation(store, "b")(false, nil)
	awaitCoupling(t, store, func(c *repoCoupling) bool { return c.missed })
	if status := Topology(store); status.Coupling != "missed" || status.LastRead == nil ||
		status.LastRead.Scope != "store" || status.LastRead.Outcome != "timed_out" {
		t.Fatalf("topology status after a read ran out of budget = %+v, want missed with a timed-out store read", status)
	}

	BuildIndex(store)
	BeginRepoTopologyMutation(store, "b")(true, []string{"b/b.go"})
	// Forgetting the coupling must not let a mutation skip the delay.
	BeginTopologyMutation(store)(true)
	BeginRepoTopologyMutation(store, "b")(false, nil)
	if reads := store.reads.Load(); reads != 1 {
		t.Fatalf("the coupling was read %d times within the retry delay, want once", reads)
	}
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("a mutation of a store with no coupling kept the records of another repository")
	}

	topology.mu.Lock()
	topology.coupling.retryAt = time.Now()
	topology.mu.Unlock()
	store.err = nil
	finish := BeginRepoTopologyMutation(store, "b")
	if status := Topology(store); status.WholeGraph.Writers != 1 {
		finish(false, nil)
		t.Fatalf("topology status = %+v, want the retrying mutation to hold the whole graph", status)
	}
	finish(false, nil)
	awaitCoupling(t, store, func(c *repoCoupling) bool { return c.ready })
	finishA := BeginRepoTopologyMutation(store, "a")
	finishB, ok := admitted(func() func(bool, []string) { return BeginRepoTopologyMutation(store, "b") })
	finishA(false, nil)
	if !ok {
		t.Fatal("a mutation of b waited for an unrelated one after the retried read succeeded")
	}
	finishB(false, nil)
}

// The delay doubles with each failed read in a row, up to its cap, and starts
// over once a frontier read shows that reads fit their budget again.
func TestCouplingRetryDelayDoublesUpToItsCap(t *testing.T) {
	setCouplingRetryDelay(t, time.Minute)
	var c repoCoupling
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, couplingRetryDelayMax, couplingRetryDelayMax} {
		before := time.Now()
		c.miss()
		if got := c.retryAt.Sub(before).Round(time.Second); got != want {
			t.Fatalf("delay after %d failed reads = %s, want %s", i+1, got, want)
		}
	}

	store := repoTopologyStore(t)
	awaitRepoCoupling(t, store)
	topology.mu.Lock()
	topology.coupling.failures = 3
	topology.mu.Unlock()
	BeginRepoTopologyMutation(store, "b")(true, []string{"b/b.go"})
	awaitCouplingLearned(t, store)
	awaitCoupling(t, store, func(c *repoCoupling) bool { return c.failures == 0 })
}

// A read of a coupling forgotten meanwhile is stopped, so that whole-graph
// mutations in a row do not leave one store scan each running.
func TestForgottenCouplingReadIsStopped(t *testing.T) {
	store := &heldCouplingStore{Store: repoTopologyStore(t), hold: make(chan struct{}), stopped: make(chan struct{})}
	ensureRepoCoupling(store)
	BeginTopologyMutation(store)(true)
	select {
	case <-store.stopped:
	case <-time.After(topologyScopeWait):
		t.Fatal("the read went on after a whole-graph mutation forgot its coupling")
	}
	awaitCoupling(t, store, func(c *repoCoupling) bool { return c.lastRead.outcome == "superseded" })
	if status := Topology(store); status.Coupling != "unknown" {
		t.Fatalf("topology status after a stopped read = %+v, want unknown, not missed", status)
	}
}

// A writer that queued before a frontier read joined its repository to a
// neighbour must acquire the expanded component when it is admitted. Here a
// mutation of c, whose frontier names a's file, finishes while a and b are
// held and a second writer of a waits; its read finds the edge from a into b.
func TestWaitingRepoTopologyWriterRechecksNewCoupling(t *testing.T) {
	store := repoTopologyStore(t)
	awaitRepoCoupling(t, store)
	finishA := BeginRepoTopologyMutation(store, "a")
	finishB := BeginRepoTopologyMutation(store, "b")
	queued := make(chan func(bool, []string), 1)
	go func() { queued <- BeginRepoTopologyMutation(store, "a") }()
	deadline := time.Now().Add(topologyScopeWait)
	for {
		topology.mu.Lock()
		waiting := topology.repos["a"].writersWaiting > 0
		topology.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			finishA(false, nil)
			finishB(false, nil)
			t.Fatal("the second writer never queued")
		}
		time.Sleep(time.Millisecond)
	}
	store.AddBatch(nil, []*graph.Edge{{From: seedA, To: seedB, Kind: graph.EdgeReferences}})
	BeginRepoTopologyMutation(store, "c")(true, []string{"a/a.go"})
	awaitCouplingLearned(t, store)
	finishA(false, nil)
	select {
	case finish := <-queued:
		finish(false, nil)
		finishB(false, nil)
		t.Fatal("the queued writer entered beside its newly coupled neighbour")
	case <-time.After(20 * time.Millisecond):
	}
	finishB(false, nil)
	(<-queued)(false, nil)
}
