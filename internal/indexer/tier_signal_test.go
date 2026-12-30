//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func signalled(changed <-chan struct{}) bool {
	select {
	case <-changed:
		return true
	default:
		return false
	}
}

func TestTierSignalCannotMissAChangeAfterSubscribing(t *testing.T) {
	signal := &tierSignal{}
	signal.notify() // nobody waits
	first, second := signal.changed(), signal.changed()
	require.False(t, signalled(first), "an earlier change must not wake a new reader")
	signal.notify()
	signal.notify()
	require.True(t, signalled(first))
	require.True(t, signalled(second), "every reader wakes")
	require.False(t, signalled(signal.changed()))

	var none *tierSignal
	none.notify()
	require.Nil(t, none.changed())
}

func TestEveryTierChangeSignalsItsReaders(t *testing.T) {
	const generation = 7
	for _, tc := range []struct {
		name   string
		change func(w *Watcher, path string)
	}{
		{"relations published", func(w *Watcher, path string) { w.markRelations(path, generation, generation) }},
		{"batch relations published", func(w *Watcher, path string) { w.markRelationsFrontier(map[string]uint64{path: generation}) }},
		{"relations refused", func(w *Watcher, path string) { w.markRefusedRelationTiers(path, generation, false) }},
		{"point finished", func(w *Watcher, path string) {
			w.completeMutationWaitersIfCurrent(path, generation, nil)
		}},
		{"point failed", func(w *Watcher, path string) {
			w.completeMutationWaitersIfCurrent(path, generation, errors.New("patch failed"))
		}},
		{"storm failed", func(w *Watcher, path string) {
			w.completeStormMutationWaiters(map[string]uint64{path: generation}, nil, errors.New("patch failed"))
		}},
		{"watcher stopped", func(w *Watcher, _ string) { w.failMutationWaiters(errors.New("stopped")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, w := inertTestWatcher(t, "main.go", "package main\n")
			path := filepath.Join(dir, "main.go")
			done := make(chan MutationResult, 1)
			w.mu.Lock()
			w.mutationWaiters = map[string]map[uint64]mutationWaiter{path: {
				generation: {done: done, ticket: newMutationTierTicket(path, generation, done)},
			}}
			w.mu.Unlock()
			changed, before := w.TiersChanged(), w.TierPaths()[path]
			tc.change(w, path)
			require.NotEqual(t, before, w.TierPaths()[path])
			require.True(t, signalled(changed))
		})
	}
}

// A reader woken by a batch must find all of it published, not one path of it.
func TestABatchPublishesEveryPathBeforeItWakesReaders(t *testing.T) {
	const generation = 7
	dir, _, w := inertTestWatcher(t, "main.go", "package main\n")
	frontier := map[string]uint64{}
	var tickets []*MutationTicket
	w.mu.Lock()
	w.mutationWaiters = map[string]map[uint64]mutationWaiter{}
	for _, name := range []string{"a.go", "b.go", "c.go"} {
		path, done := filepath.Join(dir, name), make(chan MutationResult, 1)
		ticket := newMutationTierTicket(path, generation, done)
		w.mutationWaiters[path] = map[uint64]mutationWaiter{generation: {done: done, ticket: ticket}}
		frontier[path], tickets = generation, append(tickets, ticket)
	}
	w.mu.Unlock()
	changed := w.TiersChanged()

	// Holding the signal's lock stops the batch at its first wake.
	w.tiersChanged.mu.Lock()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		w.markRelationsFrontier(frontier)
	}()
	published := assert.Eventually(t, func() bool {
		for _, ticket := range tickets {
			if ticket.TierState().RelationsAt.IsZero() {
				return false
			}
		}
		return true
	}, 5*time.Second, time.Millisecond)
	woken := signalled(changed)
	w.tiersChanged.mu.Unlock()
	<-finished
	require.True(t, published, "the first wake came before the batch was published")
	require.False(t, woken)
	require.True(t, signalled(changed))
}

func TestTierRepairsSignalTheirReaders(t *testing.T) {
	dir, _, w := inertTestWatcher(t, "main.go", "package main\n")
	path := filepath.Join(dir, "main.go")
	fail := func(state MutationTierState) {
		w.mu.Lock()
		w.failedPaths = map[string]MutationTierState{path: state}
		w.mu.Unlock()
	}

	fail(MutationTierState{Generation: 7, Failed: true, failedAt: time.Now()})
	repair, changed := w.CaptureTierRepair(path), w.TiersChanged()
	repair()
	require.Empty(t, w.TierPaths())
	require.True(t, signalled(changed), "an explicit reparse")

	fail(MutationTierState{Generation: 7, Partial: true, rebindRefused: true})
	changed = w.TiersChanged()
	w.markRepairedFailedPaths([]string{path}, false)
	require.Empty(t, w.TierPaths())
	require.True(t, signalled(changed), "a rebind that is no longer refused")
}

func TestSharedRelationBoundarySignalsEveryWatcher(t *testing.T) {
	mi := &MultiIndexer{}
	mw := &MultiWatcher{multi: mi, watchers: map[string]*Watcher{}}

	mi.relationsPending.Store(true)
	changed := mw.TiersChanged()
	mi.CompleteStartupRelations()
	require.True(t, signalled(changed), "startup finished")

	finish := mi.BeginRecoveryRelations()
	changed = mw.TiersChanged()
	finish()
	require.True(t, signalled(changed), "recovery finished")

	w := &Watcher{tiersChanged: mi.tierChanges()}
	changed = mw.TiersChanged()
	w.tiersChanged.notify()
	require.True(t, signalled(changed), "a repository's own watcher")
}
