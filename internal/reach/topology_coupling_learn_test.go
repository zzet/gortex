package reach

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const seedC = "c/c.go::C"

// learningCouplingStore parks the frontier read of gateFile alone until
// release.
// With readHold set, its store read answers from a snapshot taken when the
// read starts, closing snapshotted, but returns only once readHold is closed.
type learningCouplingStore struct {
	*store_sqlite.Store
	gateFile         string
	entered, release chan struct{}
	readHold         chan struct{}
	snapshotted      chan struct{}
}

func (s *learningCouplingStore) RepoCouplingPairs(ctx context.Context) ([][2]string, error) {
	pairs, err := s.Store.RepoCouplingPairs(ctx)
	if s.readHold == nil {
		return pairs, err
	}
	close(s.snapshotted)
	select {
	case <-s.readHold:
		return pairs, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *learningCouplingStore) RepoCouplingPairsForFiles(ctx context.Context, files []string) ([][2]string, error) {
	if len(files) == 1 && files[0] == s.gateFile {
		close(s.entered)
		<-s.release
	}
	return s.Store.RepoCouplingPairsForFiles(ctx, files)
}

func joinCToB(store *learningCouplingStore) {
	store.AddBatch(nil, []*graph.Edge{{From: seedC, To: seedB, Kind: graph.EdgeCalls, Confidence: 1}})
}

// What a repository mutation learns from its frontier joins the coupling even
// when the coupling grew while the mutation read its frontier: beside another
// mutation that learned a coupling of its own, or because the store read,
// whose snapshot predates the mutation's edge, landed meanwhile. A coupling
// that dropped it would let a later mutation of a keep the records of b,
// although an edge joins them.
func TestRepoCouplingKeepsWhatAMutationLearnedWhileItGrew(t *testing.T) {
	for _, tc := range []struct {
		name string
		// prepare sets the coupling up before the mutation of a starts; grow
		// grows it while that mutation's frontier read is parked.
		prepare, grow func(t *testing.T, store *learningCouplingStore)
	}{
		{
			name: "beside another mutation's learning",
			prepare: func(t *testing.T, store *learningCouplingStore) {
				awaitRepoCoupling(t, store)
			},
			grow: func(_ *testing.T, store *learningCouplingStore) {
				finishC := BeginRepoTopologyMutation(store, "c")
				joinCToB(store)
				finishC(true, []string{"c/c.go"})
			},
		},
		{
			name: "once the store read landed",
			prepare: func(t *testing.T, store *learningCouplingStore) {
				joinCToB(store)
				store.readHold, store.snapshotted = make(chan struct{}), make(chan struct{})
				ensureRepoCoupling(store)
				select {
				case <-store.snapshotted:
				case <-time.After(topologyScopeWait):
					t.Fatal("the store read never started")
				}
			},
			grow: func(t *testing.T, store *learningCouplingStore) {
				close(store.readHold)
				awaitCoupling(t, store, func(c *repoCoupling) bool { return c.ready })
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &learningCouplingStore{
				Store:    repoTopologyStore(t),
				gateFile: "a/a.go",
				entered:  make(chan struct{}),
				release:  make(chan struct{}),
			}
			store.AddBatch([]*graph.Node{{ID: seedC, Kind: graph.KindFunction, Name: "C", FilePath: "c/c.go", RepoPrefix: "c"}}, nil)
			tc.prepare(t, store)

			finishA := BeginRepoTopologyMutation(store, "a")
			store.AddBatch(nil, []*graph.Edge{{From: seedA, To: seedB, Kind: graph.EdgeCalls, Confidence: 1}})
			finishA(true, []string{"a/a.go"})
			select {
			case <-store.entered:
			case <-time.After(topologyScopeWait):
				t.Fatal("the frontier of the mutation of a was never read")
			}
			tc.grow(t, store)
			close(store.release)
			awaitCouplingLearned(t, store)

			BuildIndex(store)
			BeginRepoTopologyMutation(store, "a")(true, []string{})
			if _, _, _, hit, _ := LookupCached(store, seedB); hit {
				t.Fatal("a mutation of a kept the records of b, although an edge joins them: the coupling dropped what a learned")
			}
		})
	}
}

// awaitCouplingLearned waits until no frontier read of g's coupling is queued
// or running.
func awaitCouplingLearned(t *testing.T, g graph.Store) {
	t.Helper()
	awaitCoupling(t, g, func(c *repoCoupling) bool { return !c.learnBusy })
}

// A finishing repository mutation does not wait for the read of its frontier:
// on a large store that read can take hundreds of milliseconds, and it would
// be added to every patch while the coupling is known. Until the read lands,
// a mutation of the repository whose frontier is being read holds the whole
// graph, and a mutation of any other repository also holds that repository,
// since the edges being read may join the two, and no published record is
// served. Once it lands, the repositories the frontier joined are retired
// together.
func TestRepoTopologyMutationDoesNotWaitForItsFrontierRead(t *testing.T) {
	store := &learningCouplingStore{
		Store:    repoTopologyStore(t),
		gateFile: "b/b.go",
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	awaitRepoCoupling(t, store)
	BuildIndex(store)

	finishB := BeginRepoTopologyMutation(store, "b")
	store.AddBatch(nil, []*graph.Edge{{From: seedB, To: seedA, Kind: graph.EdgeReferences, Confidence: 1}})
	finished := make(chan struct{})
	go func() {
		finishB(true, []string{"b/b.go"})
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(topologyScopeWait):
		close(store.release)
		t.Fatal("the mutation of b waited for the read of its frontier")
	}
	select {
	case <-store.entered:
	case <-time.After(topologyScopeWait):
		t.Fatal("the frontier of the mutation of b was never read")
	}
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		close(store.release)
		t.Fatal("a record of a was served while the frontier read of b, which may join them, was pending")
	}

	finishA, ok := admitted(func() func(bool, []string) { return BeginRepoTopologyMutation(store, "a") })
	if !ok {
		close(store.release)
		t.Fatal("a mutation of a waited for the frontier read of b")
	}
	want := []RepositoryTopologyGate{{Repo: "a", TopologyGate: TopologyGate{Writers: 1}}, {Repo: "b", TopologyGate: TopologyGate{Writers: 1}}}
	if status := Topology(store, "a", "b"); !reflect.DeepEqual(status.Repositories, want) {
		finishA(false, nil)
		close(store.release)
		t.Fatalf("gates beside a pending frontier read of b = %+v, want a mutation of a holding a and b", status.Repositories)
	}
	queued := make(chan func(bool, []string), 1)
	go func() { queued <- BeginRepoTopologyMutation(store, "b") }()
	select {
	case finish := <-queued:
		finish(false, nil)
		finishA(false, nil)
		close(store.release)
		t.Fatal("a mutation of b entered beside a mutation of a before its frontier read landed")
	case <-time.After(20 * time.Millisecond):
	}
	finishA(false, nil)
	(<-queued)(false, nil)

	close(store.release)
	awaitCouplingLearned(t, store)
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("the records of a were kept after the frontier read of b found an edge joining them")
	}
}
