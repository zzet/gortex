package reach

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// topologyScopeWait bounds the positive assertion below. The happy path never
// spends it — a writer that is not queued behind anything arrives at once.
const topologyScopeWait = 5 * time.Second

func openTopologyScopeStore(t *testing.T) *store_sqlite.Store {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "scope.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// Drain background frontier reads before the store closes.
	t.Cleanup(func() { AwaitFrontierReads(context.Background()) })
	return store
}

// TestWritesBaseTopologyFollowsThePinnedGeneration pins the property the gate
// now keys on. A handle that reports no generation is the base corpus, because
// taking the gate for a mutation that did not need it costs concurrency while
// skipping it for one that did costs correctness.
func TestWritesBaseTopologyFollowsThePinnedGeneration(t *testing.T) {
	store := openTopologyScopeStore(t)
	cases := []struct {
		name  string
		store graph.Store
		want  bool
	}{
		{"absent", nil, false},
		{"base corpus", store, true},
		{"base handle", store.AtGeneration(0), true},
		{"derived generation", store.AtGeneration(7), false},
		{"reports no generation", graph.New(), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WritesBaseTopology(tc.store); got != tc.want {
				t.Fatalf("WritesBaseTopology = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGenerationMutationLeavesTheWriterFree is the gate half: a mutation over a
// derived generation must not make a base writer queue, and must not retire the
// records a base reader is holding.
func TestGenerationMutationLeavesTheWriterFree(t *testing.T) {
	store := openTopologyScopeStore(t)
	before := BuildCounter()

	releaseGeneration := BeginTopologyMutation(store.AtGeneration(7))
	admitted := make(chan func(bool), 1)
	go func() { admitted <- BeginTopologyMutation(store) }()
	select {
	case releaseBase := <-admitted:
		releaseBase(false)
	case <-time.After(topologyScopeWait):
		releaseGeneration(true)
		t.Fatal("a base topology writer queued behind a generation mutation")
	}
	releaseGeneration(true)

	if after := BuildCounter(); after != before {
		t.Fatalf("a generation mutation moved the reach build counter from %d to %d", before, after)
	}
}

// TestLayerMutationTakesTheGateItsBaseNeeds: a layer over a fixed base takes no
// gate. One over a live base keeps base writers out and waits for them. Neither
// retires a record.
func TestLayerMutationTakesTheGateItsBaseNeeds(t *testing.T) {
	store := openTopologyScopeStore(t)
	fixed, live := graph.NewDeltaWriter(store, nil), graph.NewDeltaWriter(store, nil)
	fixed.SetFixedBase()
	begin := map[string]func(graph.Store) func(bool){
		"graph": BeginTopologyMutation,
		"repository": func(g graph.Store) func(bool) {
			finish := BeginRepoTopologyMutation(g, "repo")
			return func(changed bool) { finish(changed, nil) }
		},
	}
	admitted := func(begin func(graph.Store) func(bool), g graph.Store) <-chan func(bool) {
		out := make(chan func(bool), 1)
		go func() { out <- begin(g) }()
		return out
	}
	for name, begin := range begin {
		for _, tc := range []struct {
			name          string
			first, second graph.Store
			waits         bool
		}{
			{"fixed layer, base writer", fixed, store, false},
			{"base writer, fixed layer", store, fixed, false},
			{"live layer, base writer", live, store, true},
			{"base writer, live layer", store, live, true},
			{"live layer, live layer", live, live, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				before := BuildCounter()
				release := begin(tc.first)
				second := admitted(begin, tc.second)
				wait := topologyScopeWait
				if tc.waits {
					wait = 50 * time.Millisecond
				}
				var releaseSecond func(bool)
				select {
				case releaseSecond = <-second:
				case <-time.After(wait):
				}
				release(tc.first != graph.Store(store))
				if waited := releaseSecond == nil; waited != tc.waits {
					t.Errorf("the second mutation waited = %v, want %v", waited, tc.waits)
				}
				if releaseSecond == nil {
					releaseSecond = <-second
				}
				releaseSecond(tc.second != graph.Store(store))
				if after := BuildCounter(); after != before {
					t.Errorf("a layer mutation moved the build counter from %d to %d", before, after)
				}
			})
		}
	}
}
