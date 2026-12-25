package reach

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// frontierStore parks the first frontier read of a batch that contains
// gateFile until release, before querying or, with readFirst, after, and
// answers frontier reads with err when it is set. Its batches records the files
// of every frontier read, and storeReads counts the reads of the whole store.
// midWalk, when set, runs once inside the first bounded incoming-edge read of a
// lookup's walk, and walks counts those reads of seed.
type frontierStore struct {
	*store_sqlite.Store
	gateFile         string
	entered, release chan struct{}
	enterOnce        sync.Once
	readFirst        bool
	err              error
	storeReads       atomic.Int32

	mu      sync.Mutex
	batches [][]string

	seed    string
	midWalk func()
	walked  sync.Once
	walks   atomic.Int32
}

func newFrontierStore(t *testing.T, gateFile string) *frontierStore {
	return &frontierStore{
		Store:    repoTopologyStore(t),
		gateFile: gateFile,
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
}

func (s *frontierStore) RepoCouplingPairs(ctx context.Context) ([][2]string, error) {
	s.storeReads.Add(1)
	return s.Store.RepoCouplingPairs(ctx)
}

func (s *frontierStore) RepoCouplingPairsForFiles(ctx context.Context, files []string) ([][2]string, error) {
	s.mu.Lock()
	s.batches = append(s.batches, slices.Clone(files))
	s.mu.Unlock()
	var pairs [][2]string
	var err error
	if s.readFirst {
		pairs, err = s.Store.RepoCouplingPairsForFiles(ctx, files)
	}
	if s.gateFile != "" && slices.Contains(files, s.gateFile) {
		parked := false
		s.enterOnce.Do(func() {
			close(s.entered)
			parked = true
		})
		if parked {
			<-s.release
		}
	}
	if s.err != nil {
		return nil, s.err
	}
	if s.readFirst {
		return pairs, err
	}
	return s.Store.RepoCouplingPairsForFiles(ctx, files)
}

func (s *frontierStore) ReadImpactEdges(ctx context.Context, ids []string, q graph.ImpactEdgeQuery) (graph.ImpactEdgeBatch, error) {
	if !q.Outgoing && slices.Contains(ids, s.seed) {
		s.walks.Add(1)
		if s.midWalk != nil {
			s.walked.Do(s.midWalk)
		}
	}
	return s.Store.ReadImpactEdges(ctx, ids, q)
}

// parkFrontierOfB runs a mutation of b that binds an edge from b into a and
// waits until the background read of its frontier is parked.
func parkFrontierOfB(t *testing.T, store *frontierStore) {
	t.Helper()
	finish := BeginRepoTopologyMutation(store, "b")
	store.AddBatch(nil, []*graph.Edge{{From: seedB, To: seedA, Kind: graph.EdgeCalls, Confidence: 1}})
	finish(true, []string{"b/b.go"})
	select {
	case <-store.entered:
	case <-time.After(topologyScopeWait):
		t.Fatal("the frontier of the mutation of b was never read")
	}
}

// A live lookup walks without topology gates and checks afterwards that no
// mutation crossed it. While the frontier read of b is pending, b may already
// be joined to a without the coupling knowing it, so a second mutation of b
// retires only b. A walk of a that crossed that mutation must not come back
// as an exact answer from the generation of a alone.
func TestLiveLookupBesidePendingFrontierReadSeesACrossingMutation(t *testing.T) {
	store := newFrontierStore(t, "b/b.go")
	awaitRepoCoupling(t, store)
	parkFrontierOfB(t, store)
	defer func() {
		close(store.release)
		awaitCouplingLearned(t, store)
	}()

	store.seed = seedA
	store.midWalk = func() {
		finish := BeginRepoTopologyMutation(store, "b")
		store.AddBatch([]*graph.Node{{ID: "b/c.go::C", Kind: graph.KindFunction, Name: "C", FilePath: "b/c.go", RepoPrefix: "b"}},
			[]*graph.Edge{{From: "b/c.go::C", To: seedB, Kind: graph.EdgeCalls, Confidence: 1}})
		finish(true, []string{"b/c.go"})
	}
	before := Topology(store).LookupCrossings
	_, _, _, hit, status := LookupContext(context.Background(), store, seedA)
	if !hit {
		t.Fatal("the lookup of a found no record")
	}
	if !status.Truncated && store.walks.Load() < 2 {
		t.Fatal("a walk of a that a mutation of b crossed came back exact without a retry, while b's frontier read was pending")
	}
	after := Topology(store).LookupCrossings
	if after.Retried == before.Retried || after.BesidePendingFrontierRead == before.BesidePendingFrontierRead {
		t.Fatalf("lookup crossings %+v -> %+v, want a retry seen beside the pending frontier read", before, after)
	}
}

// A frontier read whose coupling was reset while it ran is dropped. The
// mutation behind it retired only what it knew to be coupled, so dropping the
// read retires every record.
func TestDroppedFrontierReadRetiresEveryRecord(t *testing.T) {
	store := newFrontierStore(t, "b/b.go")
	awaitRepoCoupling(t, store)
	BuildIndex(store)
	parkFrontierOfB(t, store)

	other := repoTopologyStore(t)
	ensureRepoCoupling(other)
	close(store.release)
	awaitCoupling(t, other, func(c *repoCoupling) bool { return c.ready && !c.learnBusy })
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("a dropped frontier read left the records of a current, although b's edge into a was never learned")
	}
}

// A frontier read that fails, for whatever reason, leaves the joins at its files
// unknown: every record is retired. The next mutation has the same files read
// again, and what else is known was kept, so the whole store is read only once.
func TestFailedFrontierReadRetiresEveryRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "past its budget", err: context.DeadlineExceeded},
		{name: "failed", err: errors.New("read failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCouplingRetryDelay(t, 0)
			store := newFrontierStore(t, "")
			awaitRepoCoupling(t, store)
			BuildIndex(store)
			store.err = tc.err
			finish := BeginRepoTopologyMutation(store, "b")
			store.AddBatch(nil, []*graph.Edge{{From: seedB, To: seedA, Kind: graph.EdgeCalls, Confidence: 1}})
			finish(true, []string{"b/b.go"})
			awaitCouplingLearned(t, store)
			if _, _, _, hit, _ := LookupCached(store, seedA); hit {
				t.Fatal("a failed frontier read left the records of a current")
			}
			if got := Topology(store).Coupling; got != "missed" {
				t.Fatalf("coupling after a frontier read %s = %q, want missed", tc.name, got)
			}
			store.err = nil
			BeginRepoTopologyMutation(store, "a")(false, nil)
			awaitCoupling(t, store, func(c *repoCoupling) bool { return c.known(store) })
			BuildIndex(store)
			BeginRepoTopologyMutation(store, "b")(true, []string{})
			if _, _, _, hit, _ := LookupCached(store, seedA); hit {
				t.Fatal("the repeated read did not learn the edge that joins b to a")
			}
			if reads := store.storeReads.Load(); reads != 1 {
				t.Fatalf("the whole store was read %d times, want once", reads)
			}
		})
	}
}

// Until the files of a failed frontier read have been read, every repository
// counts as coupled with every other: a mutation holds the whole graph and
// retires every record. A later frontier that is read says nothing about them.
// They are not read again before the retry delay has passed.
func TestUnreadFrontierCouplesEveryRepository(t *testing.T) {
	setCouplingRetryDelay(t, time.Hour)
	store := newFrontierStore(t, "")
	awaitRepoCoupling(t, store)
	store.err = errors.New("read failed")
	BeginRepoTopologyMutation(store, "c")(true, []string{"c/c.go"})
	awaitCouplingLearned(t, store)
	store.err = nil

	// mutateA runs a mutation of a and reports whether it held the whole graph
	// and whether it left the records of b, which nothing joins to a.
	mutateA := func() (whole, kept bool) {
		BuildIndex(store)
		finish := BeginRepoTopologyMutation(store, "a")
		whole = Topology(store).WholeGraph.Writers == 1
		finish(true, []string{"a/a.go"})
		awaitCouplingLearned(t, store)
		_, _, _, kept, _ = LookupCached(store, seedB)
		return whole, kept
	}
	for range 2 {
		if whole, kept := mutateA(); !whole || kept {
			t.Fatalf("a mutation of a beside an unread frontier of c held the whole graph: %v, kept the records of b: %v", whole, kept)
		}
	}
	if got := Topology(store).Coupling; got != "missed" {
		t.Fatalf("coupling with an unread frontier = %q, want missed", got)
	}

	topology.mu.Lock()
	topology.coupling.retryAt = time.Now()
	topology.mu.Unlock()
	BeginRepoTopologyMutation(store, "a")(false, nil)
	awaitCoupling(t, store, func(c *repoCoupling) bool { return c.known(store) && !c.learnBusy })
	if whole, kept := mutateA(); whole || !kept {
		t.Fatalf("a mutation of a after the repeated read held the whole graph: %v, kept the records of b: %v", whole, kept)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	want := [][]string{{"c/c.go"}, {"a/a.go"}, {"a/a.go"}, {"c/c.go"}, {"a/a.go"}}
	if !slices.EqualFunc(store.batches, want, slices.Equal) {
		t.Fatalf("frontier reads = %v, want %v", store.batches, want)
	}
}

// While every repository of the store is coupled with every other, no edge can
// join more, so the frontier of a mutation is not read. It is read as long as
// nothing joins one repository, also when that one got its first node later, in a
// mutation of its own.
func TestFrontierIsReadOnlyWhileTheCouplingCanGrow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		later bool
		want  [][]string
	}{
		{name: "a repository that nothing joins", want: [][]string{{"b/b.go"}}},
		{name: "a repository that came later", later: true, want: [][]string{{"c/c.go"}, {"b/b.go"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFrontierStore(t, "")
			mutate := func(repo, file string, nodes []*graph.Node, edges ...*graph.Edge) {
				finish := BeginRepoTopologyMutation(store, repo)
				store.AddBatch(nodes, edges)
				finish(true, []string{file})
				awaitCouplingLearned(t, store)
			}
			store.AddBatch(nil, []*graph.Edge{
				{From: seedB, To: "dep::x::X", Kind: graph.EdgeCalls, Confidence: 1},
				{From: "dep::x::X", To: seedA, Kind: graph.EdgeValueFlow, Confidence: 1},
			})
			c := []*graph.Node{{ID: seedC, Kind: graph.KindFunction, Name: "C", FilePath: "c/c.go", RepoPrefix: "c"}}
			if !tc.later {
				store.AddBatch(c, nil)
			}
			awaitRepoCoupling(t, store)
			if tc.later {
				mutate("b", "b/b.go", nil)
				mutate("c", "c/c.go", c)
			}
			BuildIndex(store)
			mutate("b", "b/b.go", nil, &graph.Edge{From: seedB, To: seedC, Kind: graph.EdgeCalls, Confidence: 1})
			for _, seed := range []string{seedA, seedC} {
				if _, _, _, hit, _ := LookupCached(store, seed); hit {
					t.Fatalf("a mutation of b that bound an edge into c kept the record of %s", seed)
				}
			}
			mutate("a", "a/a.go", nil)

			store.mu.Lock()
			defer store.mu.Unlock()
			if !slices.EqualFunc(store.batches, tc.want, slices.Equal) {
				t.Fatalf("frontier reads = %v, want %v", store.batches, tc.want)
			}
		})
	}
}

// A walk that overlapped no pending frontier read of its store is checked
// against its own repository's generation alone. A patch of an unrelated
// repository that finished, and whose frontier was read, during the walk does
// not make it retry.
func TestLiveLookupBesideAnUnrelatedFinishedPatchStaysExact(t *testing.T) {
	store := newFrontierStore(t, "")
	awaitRepoCoupling(t, store)
	store.seed = seedA
	store.midWalk = func() {
		BeginRepoTopologyMutation(store, "c")(true, []string{"c/c.go"})
		if !AwaitFrontierReads(context.Background()) {
			t.Error("the frontier read of c never landed")
		}
	}
	before := Topology(store).LookupCrossings
	_, _, _, hit, status := LookupContext(context.Background(), store, seedA)
	if !hit || status.Incomplete() {
		t.Fatalf("lookup of a beside an unrelated patch: hit=%v status=%+v, want an exact hit", hit, status)
	}
	if after := Topology(store).LookupCrossings; after != before {
		t.Fatalf("lookup crossings %+v -> %+v beside an unrelated patch, want none", before, after)
	}
	if walks := store.walks.Load(); walks != 1 {
		t.Fatalf("lookup of a walked %d times beside an unrelated patch of c, want once", walks)
	}
}

// A frontier read whose coupling was reset while it ran still counts as
// pending for its store until it lands: the edges it covers were never
// learned, so the store's published records must not be served meanwhile.
func TestResetFrontierReadStaysPendingUntilItLands(t *testing.T) {
	store := newFrontierStore(t, "b/b.go")
	awaitRepoCoupling(t, store)
	BuildIndex(store)
	parkFrontierOfB(t, store)
	defer func() {
		close(store.release)
		if !AwaitFrontierReads(context.Background()) {
			t.Error("the dropped frontier read never landed")
		}
	}()

	ensureRepoCoupling(repoTopologyStore(t))
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("a record of a was served while a frontier read of its store, reset but still running, had not landed")
	}
}

// Queued frontiers are read oldest first, so files that sort late are not
// starved by a steady inflow of files that sort early.
func TestFrontierReadsAreReadOldestFirst(t *testing.T) {
	store := newFrontierStore(t, "b/gate.go")
	awaitRepoCoupling(t, store)
	BeginRepoTopologyMutation(store, "b")(true, []string{"b/gate.go"})
	select {
	case <-store.entered:
	case <-time.After(topologyScopeWait):
		t.Fatal("the first frontier read never started")
	}
	var late, early []string
	for i := range frontierReadBatchFiles {
		late = append(late, fmt.Sprintf("b/z%03d.go", i))
		early = append(early, fmt.Sprintf("b/a%03d.go", i))
	}
	BeginRepoTopologyMutation(store, "b")(true, late)
	BeginRepoTopologyMutation(store, "b")(true, append(slices.Clone(early), late[0]))
	close(store.release)
	if !AwaitFrontierReads(context.Background()) {
		t.Fatal("the frontier reads never landed")
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.batches) < 3 {
		t.Fatalf("frontier reads = %d batches, want the gate, then the late files, then the early ones", len(store.batches))
	}
	if got := slices.Sorted(slices.Values(store.batches[1])); !slices.Equal(got, late) {
		t.Fatalf("second frontier read covered %v, want the %d files queued first", got, len(late))
	}
}

// A frontier read sees only the joins that still exist when it runs. A walk
// of a that started with nothing pending can see part of an edge from b into
// a that a mutation of b bound and the next mutation of b removed, both
// finishing behind an unrelated read that lands before the walk ends. Their
// frontiers then read nothing, a is never retired, and the walk must still
// not come back exact.
func TestLiveLookupSeesAJoinUndoneBehindAPendingRead(t *testing.T) {
	store := newFrontierStore(t, "c/hub.go")
	awaitRepoCoupling(t, store)
	store.seed = seedA
	store.midWalk = func() {
		BeginRepoTopologyMutation(store, "c")(true, []string{"c/hub.go"})
		select {
		case <-store.entered:
		case <-time.After(topologyScopeWait):
			t.Error("the frontier read of c never started")
		}
		bind := BeginRepoTopologyMutation(store, "b")
		store.AddBatch(nil, []*graph.Edge{{From: seedB, To: seedA, Kind: graph.EdgeCalls, Confidence: 1}})
		bind(true, []string{"b/b.go"})
		unbind := BeginRepoTopologyMutation(store, "b")
		store.RemoveEdge(seedB, seedA, graph.EdgeCalls)
		unbind(true, []string{"b/b.go"})
		close(store.release)
		if !AwaitFrontierReads(context.Background()) {
			t.Error("the frontier reads never landed")
		}
	}
	_, _, _, hit, status := LookupContext(context.Background(), store, seedA)
	if !hit {
		t.Fatal("the lookup of a found no record")
	}
	if !status.Truncated && store.walks.Load() < 2 {
		t.Fatal("a walk of a crossed by a join of b that was undone behind a pending read came back exact without a retry")
	}
}

// A store switch that drops frontiers queued but not yet read retires every
// record: the joins they covered were never learned.
func TestStoreSwitchDroppingQueuedFrontiersRetiresEveryRecord(t *testing.T) {
	store := repoTopologyStore(t)
	awaitRepoCoupling(t, store)
	BuildIndex(store)
	store.AddBatch(nil, []*graph.Edge{{From: seedB, To: seedA, Kind: graph.EdgeCalls, Confidence: 1}})
	// Queue a frontier with no reader running, as between an enqueue and its
	// reader's start.
	topology.mu.Lock()
	c := &topology.coupling
	busy := c.learnBusy
	c.learnFiles, c.learnBusy = []string{"b/b.go"}, true
	topology.mu.Unlock()
	defer func() {
		topology.mu.Lock()
		topology.coupling.learnBusy = busy
		topology.mu.Unlock()
	}()

	ensureRepoCoupling(repoTopologyStore(t))
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("a store switch dropped an unread frontier of b and left the records of a current")
	}
}

// A file queued again while a read of it is in flight is read again, so an
// edge bound after the first read's query is learned.
func TestFrontierFileRequeuedWhileInFlightIsReadAgain(t *testing.T) {
	store := newFrontierStore(t, "b/b.go")
	store.readFirst = true
	awaitRepoCoupling(t, store)
	BuildIndex(store)
	BeginRepoTopologyMutation(store, "b")(true, []string{"b/b.go"})
	select {
	case <-store.entered:
	case <-time.After(topologyScopeWait):
		t.Fatal("the first frontier read of b never started")
	}
	finish := BeginRepoTopologyMutation(store, "b")
	store.AddBatch(nil, []*graph.Edge{{From: seedB, To: seedA, Kind: graph.EdgeCalls, Confidence: 1}})
	finish(true, []string{"b/b.go"})
	close(store.release)
	if !AwaitFrontierReads(context.Background()) {
		t.Fatal("the frontier reads never landed")
	}

	store.mu.Lock()
	reads := 0
	for _, batch := range store.batches {
		if slices.Contains(batch, "b/b.go") {
			reads++
		}
	}
	store.mu.Unlock()
	if reads != 2 {
		t.Fatalf("b/b.go was read %d times, want twice: once in flight, once requeued", reads)
	}
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("the edge from b into a, bound while b/b.go was in flight, was never learned")
	}
}
