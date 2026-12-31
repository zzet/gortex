//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// signalTierFixture is a watcher that signals each tier change, as the real
// ones do.
type signalTierFixture struct {
	watchedTierFixture
	signalMu sync.Mutex
	wake     chan struct{}
	silent   atomic.Bool
}

func (w *signalTierFixture) TiersChanged() <-chan struct{} {
	w.signalMu.Lock()
	defer w.signalMu.Unlock()
	if w.wake == nil {
		w.wake = make(chan struct{})
	}
	return w.wake
}

// set publishes one path's tiers; a nil state removes the path.
func (w *signalTierFixture) set(path string, state *indexer.MutationTierState) {
	w.mu.Lock()
	if state == nil {
		delete(w.paths, path)
	} else {
		w.paths[path] = *state
	}
	w.mu.Unlock()
	if w.silent.Load() {
		return
	}
	w.signalMu.Lock()
	if w.wake != nil {
		close(w.wake)
		w.wake = nil
	}
	w.signalMu.Unlock()
}

func newSignalFixture(t *testing.T, pending ...string) (*Server, *signalTierFixture, string) {
	t.Helper()
	s, root := newRelationFixture(t)
	w := &signalTierFixture{watchedTierFixture: watchedTierFixture{paths: map[string]indexer.MutationTierState{}}}
	for _, name := range pending {
		w.paths[filepath.Join(root, name)] = indexer.MutationTierState{Generation: 1, AckAt: time.Now()}
	}
	s.SetWatcher(w)
	return s, w, root
}

// startWait computes the scope and then waits with no useful timer: only a
// signal or ctx can end it.
func startWait(ctx context.Context, s *Server, ids []string) (label relationFreshness, done chan bool) {
	watch := s.watchFreshness(ctx)
	label = s.freshnessFor(ctx, "relations", ids, nil)
	done = make(chan bool, 1)
	go func() {
		done <- s.awaitFreshnessChange(ctx, watch, "relations", label, time.Now().Add(time.Hour), time.Hour)
	}()
	return label, done
}

func requireWaiting(t *testing.T, done chan bool) {
	t.Helper()
	select {
	case <-done:
		t.Fatal("the wait ended although nothing in its scope changed")
	case <-time.After(50 * time.Millisecond):
	}
}

func requireWoken(t *testing.T, done chan bool, want bool) {
	t.Helper()
	select {
	case got := <-done:
		require.Equal(t, want, got)
	case <-time.After(10 * time.Second):
		t.Fatal("the wait was not woken")
	}
}

func TestFreshnessWaitWakesOnlyForItsOwnScope(t *testing.T) {
	s, w, root := newSignalFixture(t, "caller.go", "other.go")
	label, done := startWait(t.Context(), s, []string{targetID(t, s)})
	require.Equal(t, []string{"caller.go"}, label.files)
	w.set(filepath.Join(root, "other.go"), nil)
	w.set(filepath.Join(root, "namer.go"), &indexer.MutationTierState{Generation: 2, AckAt: time.Now()})
	requireWaiting(t, done)
	w.set(filepath.Join(root, "caller.go"), nil)
	requireWoken(t, done, true)
}

func TestFreshnessWaitWakesOnFailureAndSupersession(t *testing.T) {
	for name, state := range map[string]indexer.MutationTierState{
		"failure":      {Generation: 1, AckAt: time.Now(), Failed: true},
		"supersession": {Generation: 2, AckAt: time.Now()},
	} {
		t.Run(name, func(t *testing.T) {
			s, w, root := newSignalFixture(t, "caller.go")
			_, done := startWait(t.Context(), s, []string{targetID(t, s)})
			w.set(filepath.Join(root, "caller.go"), &state)
			requireWoken(t, done, true)
		})
	}
}

// The publication lands after the scope was computed and before the wait
// begins, the window a plain "check, then subscribe" would lose.
func TestFreshnessWaitSeesAPublicationBeforeItBegins(t *testing.T) {
	s, w, root := newSignalFixture(t, "caller.go")
	ids := []string{targetID(t, s)}
	watch := s.watchFreshness(t.Context())
	label := s.freshnessFor(t.Context(), "relations", ids, nil)
	require.Equal(t, "pending", label.state)
	w.set(filepath.Join(root, "caller.go"), nil)
	done := make(chan bool, 1)
	go func() {
		done <- s.awaitFreshnessChange(t.Context(), watch, "relations", label, time.Now().Add(time.Hour), time.Hour)
	}()
	requireWoken(t, done, true)
}

func TestFreshnessWaitEndsWithItsReader(t *testing.T) {
	s, w, root := newSignalFixture(t, "caller.go")
	ids := []string{targetID(t, s)}
	ctx, cancel := context.WithCancel(t.Context())
	_, cancelled := startWait(ctx, s, ids)
	waits := make([]chan bool, 8)
	for i := range waits {
		_, waits[i] = startWait(t.Context(), s, ids)
	}
	cancel()
	requireWoken(t, cancelled, false)
	requireWaiting(t, waits[0])
	w.set(filepath.Join(root, "caller.go"), nil)
	for _, done := range waits {
		requireWoken(t, done, true)
	}
}

// A wake proves nothing: the scope is computed again and a caller that is still
// pending, or became pending meanwhile, keeps the read waiting.
func TestFreshnessWaitRecomputesItsScopeAfterAWake(t *testing.T) {
	s, w, root := newSignalFixture(t, "caller.go")
	caller, target := filepath.Join(root, "caller.go"), filepath.Join(root, "target.go")
	step := 0
	s.freshnessWaitHook = func() {
		step++
		switch step {
		case 1: // the file is published, its relations are not
			w.set(caller, &indexer.MutationTierState{Generation: 1, AckAt: time.Now(), FileGraphAt: time.Now()})
		case 2: // another file of the scope starts before the first is done
			w.set(target, &indexer.MutationTierState{Generation: 2, AckAt: time.Now()})
			w.set(caller, nil)
		case 3:
			w.set(target, nil)
		}
	}
	label := s.awaitScopedFreshness(t.Context(), "relations", []string{targetID(t, s)}, nil, time.Now().Add(time.Minute))
	require.Empty(t, label.state)
	require.GreaterOrEqual(t, step, 3)
}

// The fallback answers when a producer changes a tier without a signal, and a
// pass over the deadline still labels what is pending.
func TestFreshnessWaitFallsBackWithoutASignal(t *testing.T) {
	s, w, root := newSignalFixture(t, "caller.go")
	ids := []string{targetID(t, s)}
	w.silent.Store(true)
	s.freshnessWaitHook = sync.OnceFunc(func() { w.set(filepath.Join(root, "caller.go"), nil) })
	require.Empty(t, s.awaitScopedFreshness(t.Context(), "relations", ids, nil, time.Now().Add(time.Minute)).state)

	w.set(filepath.Join(root, "caller.go"), &indexer.MutationTierState{Generation: 2, AckAt: time.Now()})
	label := s.awaitScopedFreshness(t.Context(), "relations", ids, nil, time.Now().Add(30*time.Millisecond))
	require.Equal(t, "pending", label.state)
	require.Equal(t, []string{"caller.go"}, label.files)
}

// A file held back by something the watcher does not signal keeps the short
// poll, also while another file of the scope is one it does.
func TestFreshnessWaitKnowsWhatIsSignalled(t *testing.T) {
	s, _, _ := newSignalFixture(t, "caller.go")
	ctx := t.Context()
	watch := s.watchFreshness(ctx)
	_, all := s.blockingTiers(ctx, watch, "relations", relationFreshness{state: "pending", files: []string{"caller.go"}})
	require.True(t, all)
	_, all = s.blockingTiers(ctx, watch, "relations", relationFreshness{state: "pending", files: []string{"caller.go", "target.go"}})
	require.False(t, all)
	_, all = s.blockingTiers(ctx, watch, "relations", relationFreshness{state: "pending"})
	require.False(t, all)
}
