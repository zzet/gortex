package reach

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// frontierStore parks the frontier reads of any batch that contains gateFile
// until release, and answers them with err when it is set. Its batches records
// the files of every frontier read. midWalk, when set, runs once inside the
// first bounded incoming-edge read of a lookup's walk, and walks counts those
// reads of seed.
type frontierStore struct {
	*store_sqlite.Store
	gateFile         string
	entered, release chan struct{}
	enterOnce        sync.Once
	err              error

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

func (s *frontierStore) RepoCouplingPairsForFiles(ctx context.Context, files []string) ([][2]string, error) {
	s.mu.Lock()
	s.batches = append(s.batches, slices.Clone(files))
	s.mu.Unlock()
	if s.gateFile != "" && slices.Contains(files, s.gateFile) {
		s.enterOnce.Do(func() { close(s.entered) })
		<-s.release
	}
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.RepoCouplingPairsForFiles(ctx, files)
}

func (s *frontierStore) GetInEdgesByNodeIDsContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	if slices.Contains(ids, s.seed) {
		s.walks.Add(1)
		if s.midWalk != nil {
			s.walked.Do(s.midWalk)
		}
	}
	return s.Store.GetInEdgesByNodeIDsContext(ctx, ids, limit)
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
	_, _, _, hit, truncated := LookupContext(context.Background(), store, seedA)
	if !hit {
		t.Fatal("the lookup of a found no record")
	}
	if !truncated && store.walks.Load() < 2 {
		t.Fatal("a walk of a that a mutation of b crossed came back exact without a retry, while b's frontier read was pending")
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

// A frontier read that fails gives up what is known: every record is retired.
// One that runs out of budget, as a burst of large frontiers can, forgets the
// coupling so it is read again; any other failure keeps whole-graph mutations
// for the rest of the process.
func TestFailedFrontierReadRetiresEveryRecord(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		coupling string
	}{
		{name: "past its budget", err: context.DeadlineExceeded, coupling: "ready"},
		{name: "failed", err: errors.New("read failed"), coupling: "missed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			store.err = nil
			if tc.coupling == "ready" {
				// The next repository mutation reads the coupling again.
				BeginRepoTopologyMutation(store, "a")(false, nil)
				awaitCoupling(t, store, func(c *repoCoupling) bool { return c.ready || c.missed })
			}
			if got := Topology(store).Coupling; got != tc.coupling {
				t.Fatalf("coupling after a frontier read %s = %q, want %q", tc.name, got, tc.coupling)
			}
		})
	}
}
