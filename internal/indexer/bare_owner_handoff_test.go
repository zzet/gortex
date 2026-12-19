//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
)

// handoffWatcher is a replacement watcher whose start can fail or race a write to the target.
type handoffWatcher struct {
	mu       sync.Mutex
	fail     error
	onAdd    func()
	attached map[string]bool
}

func (w *handoffWatcher) AddRepo(prefix string, _ config.WatchConfig) error {
	w.mu.Lock()
	fail, onAdd := w.fail, w.onAdd
	w.onAdd = nil
	w.mu.Unlock()
	if onAdd != nil {
		onAdd()
	}
	if fail != nil {
		return fail
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.attached[prefix] = true
	return nil
}

func (w *handoffWatcher) RemoveRepo(prefix string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.attached, prefix)
	return nil
}

func (w *handoffWatcher) set(fail error, onAdd func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fail, w.onAdd = fail, onAdd
}

func (w *handoffWatcher) isAttached(prefix string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.attached[prefix]
}

func newBareHandoffFixture(t *testing.T) (legacyBareFixture, *handoffWatcher) {
	t.Helper()
	f := newLegacyBareFixture(t, false)
	w := &handoffWatcher{attached: map[string]bool{}}
	f.lc.SetWatcherSource(func() RepoWatcher { return w })
	f.lc.bareOwnerRetryDelays = []time.Duration{time.Hour}
	return f, w
}

// Readers stay pending until the replacement watcher is running; a watcher that cannot start keeps them pending.
func TestBareOwnerWatcherStartFailureKeepsTheTransferPending(t *testing.T) {
	f, w := newBareHandoffFixture(t)
	ctx := t.Context()
	w.set(errors.New("watch limit reached"), nil)
	_, err := f.lc.RecoverPublishedBareOwners(ctx)
	require.ErrorContains(t, err, "watch limit reached")
	pending := f.lc.PendingBareOwnerTransitions()
	require.Len(t, pending, 1, "readers were admitted without a running watcher")
	require.Contains(t, pending[0].Reason, "watch limit reached", "readers were not told why they wait")
	require.False(t, pending[0].OperatorRequired)
	require.False(t, w.isAttached("src"))

	w.set(nil, nil)
	_, err = f.lc.RecoverPublishedBareOwners(ctx)
	require.NoError(t, err)
	require.Empty(t, f.lc.PendingBareOwnerTransitions())
	require.True(t, w.isAttached("src"))
}

// A write between the final rebuild check and the watcher start is in the graph before readers see it.
func TestBareOwnerWriteDuringWatcherHandoffReachesTheGraphBeforeReaders(t *testing.T) {
	f, w := newBareHandoffFixture(t)
	ctx := t.Context()
	pendingAtStart := false
	w.set(nil, func() {
		pendingAtStart = len(f.lc.PendingBareOwnerTransitions()) == 1
		writeFile(t, filepath.Join(f.target, "dirty.go"), "package core\nfunc Handoff() { Native() }\n")
	})
	_, err := f.lc.RecoverPublishedBareOwners(ctx)
	require.NoError(t, err)
	require.True(t, pendingAtStart, "readers were admitted before the replacement watcher started")
	require.True(t, w.isAttached("src"))
	require.Empty(t, f.lc.PendingBareOwnerTransitions())
	require.NotEmpty(t, f.store.FindNodesByName("Handoff"), "a write made during the watcher handoff is missing from the graph")
	require.Empty(t, f.store.FindNodesByName("Dirty"))
}

// A forced second checkout of the HEAD branch leaves no unique target, so the transfer never starts.
func TestBareOwnerRefusesADuplicateHeadWorktree(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	ctx := t.Context()
	familyTestGit(t)(f.common, "worktree", "add", "-q", "-f", filepath.Join(f.dir, "duplicate"), "main")
	_, ok, err := f.lc.stageBareOwner(ctx, 0, f.cm.Global().ReposSnapshot()[0])
	require.ErrorIs(t, err, errBareOwnerMapping)
	require.ErrorContains(t, err, "several worktrees")
	require.False(t, ok)
	_, found, err := f.catalog.BareOwnerTransition(ctx, f.graphID)
	require.NoError(t, err)
	require.False(t, found, "a transfer was staged against an ambiguous target")
}

// An interrupted Git observation says nothing about the mapping, so it must not ask for the operator.
func TestBareOwnerInterruptedObservationStaysRetryable(t *testing.T) {
	f := newLegacyBareFixture(t, false)
	_, err := f.lc.bareOwnerMapping(t.Context(), f.bare, "src")
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		cause error
	}{{"canceled", canceled, context.Canceled}, {"deadline", expired, context.DeadlineExceeded}} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.lc.bareOwnerMapping(tc.ctx, f.bare, "src")
			require.ErrorIs(t, err, tc.cause)
			require.NotErrorIs(t, err, errBareOwnerMapping)
			require.True(t, retryableBareOwnerFailure(t.Context(), err))
		})
	}
}
