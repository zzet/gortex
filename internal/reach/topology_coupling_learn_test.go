package reach

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const seedC = "c/c.go::C"

// learningCouplingStore parks the first frontier read whose batch contains
// gateFile until release. With readHold set, its store read answers from a snapshot taken when the
// read starts, closing snapshotted, but returns only once readHold is closed.
type learningCouplingStore struct {
	*store_sqlite.Store
	gateFile         string
	entered, release chan struct{}
	enterOnce        sync.Once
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
	if slices.Contains(files, s.gateFile) {
		parked := false
		s.enterOnce.Do(func() {
			close(s.entered)
			parked = true
		})
		if parked {
			<-s.release
		}
	}
	return s.Store.RepoCouplingPairsForFiles(ctx, files)
}

func joinCToB(store *learningCouplingStore) {
	store.AddBatch(nil, []*graph.Edge{{From: seedC, To: seedB, Kind: graph.EdgeCalls, Confidence: 1}})
}

// What a repository mutation learns from its frontier joins the coupling even
// when the coupling changed while the mutation's frontier was read: another
// mutation queued a frontier of its own behind it, or the store read, whose
// snapshot predates the mutation's edge, landed meanwhile. A coupling that
// dropped it would let a later mutation of a keep the records of b, although
// an edge joins them.
func TestRepoCouplingKeepsWhatAMutationLearnedWhileItGrew(t *testing.T) {
	for _, tc := range []struct {
		name string
		// prepare sets the coupling up before the mutation of a starts; grow
		// grows it while that mutation's frontier read is parked.
		prepare, grow func(t *testing.T, store *learningCouplingStore)
	}{
		{
			name: "with another mutation's frontier queued behind it",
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
// Topology reports it and no published record is served, while repository
// mutations keep holding only what is known to be coupled with them. Once it
// lands, the repositories the frontier joined are retired together.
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

	if reads := Topology(store).FrontierReads; reads == nil || reads.InFlightFiles != 1 || !reflect.DeepEqual(reads.Repositories, []string{"b"}) {
		close(store.release)
		t.Fatalf("frontier reads beside the parked read of b = %+v, want one file in flight for b", reads)
	}

	finishA, ok := admitted(func() func(bool, []string) { return BeginRepoTopologyMutation(store, "a") })
	if !ok {
		close(store.release)
		t.Fatal("a mutation of a waited for the frontier read of b")
	}
	want := []RepositoryTopologyGate{{Repo: "a", TopologyGate: TopologyGate{Writers: 1}}, {Repo: "b"}}
	if status := Topology(store, "a", "b"); !reflect.DeepEqual(status.Repositories, want) {
		finishA(false, nil)
		close(store.release)
		t.Fatalf("gates beside a pending frontier read of b = %+v, want a mutation of a holding a alone", status.Repositories)
	}
	finishA(false, nil)

	close(store.release)
	awaitCouplingLearned(t, store)
	if reads := Topology(store).FrontierReads; reads != nil {
		t.Fatalf("frontier reads after the read landed = %+v, want none", reads)
	}
	if _, _, _, hit, _ := LookupCached(store, seedA); hit {
		t.Fatal("the records of a were kept after the frontier read of b found an edge joining them")
	}
}

// A burst of frontiers is read in batches of at most frontierReadBatchFiles
// files, each within its own budget, and every file is read.
func TestFrontierReadsAreBatched(t *testing.T) {
	store := newFrontierStore(t, "")
	awaitRepoCoupling(t, store)
	var frontier []string
	for i := range 2*frontierReadBatchFiles + 3 {
		frontier = append(frontier, fmt.Sprintf("b/f%03d.go", i))
	}
	finish := BeginRepoTopologyMutation(store, "b")
	finish(true, frontier)
	awaitCouplingLearned(t, store)

	store.mu.Lock()
	defer store.mu.Unlock()
	var read []string
	for _, batch := range store.batches {
		if len(batch) > frontierReadBatchFiles {
			t.Fatalf("a frontier read covered %d files, want at most %d", len(batch), frontierReadBatchFiles)
		}
		read = append(read, batch...)
	}
	slices.Sort(read)
	if !slices.Equal(read, frontier) {
		t.Fatalf("frontier reads covered %d files, want all %d once", len(read), len(frontier))
	}
}
