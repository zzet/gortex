//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

type pointFailureWALSample struct {
	walBytes int64
	pins     int
	mark     store_sqlite.WALWriteMark
}

func TestPinnedGenerationsUnderForeverFailingPatch(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "main.go")
	writeTestFile(t, path, "package sample\nfunc Value() int { return 1 }\n")
	idx, store := newSQLiteIndexer(t)
	t.Cleanup(idx.Close)
	leases := graphview.NewLeaseManager()
	authority := NewOutputGenerationAuthority(leases)
	t.Cleanup(authority.Close)
	idx.SetRepoPrefix("fixture")
	idx.SetOutputGenerationAuthority(authority)
	require.Same(t, leases, idx.ResolvedOutputGenerationAuthority().ViewLeases())
	_, err = idx.Index(root)
	require.NoError(t, err)

	watcher, err := NewWatcher(idx, config.WatchConfig{DebounceMs: 1, StormThreshold: -1}, zap.NewNop())
	require.NoError(t, err)
	// Admit exactly one explicit tool write; there is no native event loop.
	watcher.degradedNoFsnotify = true
	t.Cleanup(func() {
		if !watcher.mutationAdmissionStopped() {
			require.NoError(t, watcher.Stop())
		}
	})
	const retryInterval = 10 * time.Millisecond
	const sampleInterval = 20 * time.Millisecond
	const window = 300 * time.Millisecond
	watcher.mutationRetryDelayFn = func(int) time.Duration { return retryInterval }
	var failures atomic.Int32
	var attemptGeneration atomic.Uint64
	var wrongAttempt atomic.Bool
	firstFailure := make(chan struct{})
	watcher.pointMutationPatch = func(gotPath string, kind ChangeKind, generation uint64) error {
		if gotPath != path || kind != ChangeModified {
			wrongAttempt.Store(true)
		}
		if failures.Add(1) == 1 {
			attemptGeneration.Store(generation)
			close(firstFailure)
		} else if generation != attemptGeneration.Load() {
			wrongAttempt.Store(true)
		}
		return context.DeadlineExceeded
	}

	sample := func() pointFailureWALSample {
		t.Helper()
		var walBytes int64
		info, statErr := os.Stat(store.Path() + "-wal")
		switch {
		case statErr == nil:
			walBytes = info.Size()
		case errors.Is(statErr, os.ErrNotExist):
			// A SQLite reset can remove the physical log entirely.
		default:
			require.NoError(t, statErr)
		}
		return pointFailureWALSample{walBytes: walBytes, pins: leases.Held(), mark: store.WALWriteMark()}
	}

	writeTestFile(t, path, "package sample\nfunc Value() int { return 2 }\n")
	beforeAdmission := sample()
	ticket, err := watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	require.Equal(t, path, ticket.Path)
	require.Positive(t, ticket.Generation)
	select {
	case <-firstFailure:
	case result := <-ticket.Done:
		t.Fatalf("ticket settled before a retryable failure: %+v", result)
	case <-time.After(2 * time.Second):
		t.Fatal("point patch did not start")
	}

	checkPending := func() {
		t.Helper()
		select {
		case result := <-ticket.Done:
			t.Fatalf("ticket settled during the failure window: %+v", result)
		default:
		}
		state := watcher.TierState(path)
		require.Equal(t, ticket.Generation, state.Generation)
		require.False(t, state.Failed)
		require.True(t, state.FileGraphAt.IsZero())
		require.True(t, state.RelationsAt.IsZero())
		require.True(t, state.DerivedAt.IsZero())
	}
	checkPending()
	start := sample()
	previous, end := start, start
	peakWAL, peakPins := start.walBytes, start.pins
	var samples, resets, unreadable int
	capture := func() {
		checkPending()
		end = sample()
		peakWAL = max(peakWAL, end.walBytes)
		peakPins = max(peakPins, end.pins)
		delta := store_sqlite.WALWrittenBetween(previous.mark, end.mark)
		if !delta.Valid {
			unreadable++
		}
		if delta.Reset {
			resets++
		}
		previous = end
		samples++
	}
	ticker := time.NewTicker(sampleInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(window)
	defer deadline.Stop()
observe:
	for {
		select {
		case result := <-ticket.Done:
			t.Fatalf("ticket settled during the failure window: %+v", result)
		case <-ticker.C:
			capture()
		case <-deadline.C:
			capture()
			break observe
		}
	}

	require.GreaterOrEqual(t, failures.Load(), int32(3), "the same ticket must experience repeated deadline failures")
	require.Equal(t, ticket.Generation, attemptGeneration.Load())
	require.False(t, wrongAttempt.Load())
	require.Empty(t, watcher.History(), "no failed attempt should announce a graph change")
	t.Logf("canonical point generation=%d failures=%d fixed_window=%s samples=%d before_admission={pins:%d wal_bytes:%d}",
		ticket.Generation, failures.Load(), window, samples, beforeAdmission.pins, beforeAdmission.walBytes)
	t.Logf("pinned_generations start=%d end=%d sampled_peak=%d; physical_wal_bytes start=%d end=%d sampled_peak=%d",
		start.pins, end.pins, peakPins, start.walBytes, end.walBytes, peakWAL)
	t.Logf("wal_mark start={valid:%t salt:%x frames:%d page_size:%d} end={valid:%t salt:%x frames:%d page_size:%d} sampled_resets=%d unreadable_intervals=%d delta=%+v",
		start.mark.Valid, start.mark.Salt, start.mark.MxFrame, start.mark.PageSize,
		end.mark.Valid, end.mark.Salt, end.mark.MxFrame, end.mark.PageSize,
		resets, unreadable, store_sqlite.WALWrittenBetween(start.mark, end.mark))

	require.NoError(t, watcher.Stop())
	select {
	case result := <-ticket.Done:
		require.ErrorIs(t, result.Err, errWatcherStopped)
		require.Equal(t, ticket.Generation, result.RequestedGeneration)
		require.False(t, result.Reindexed)
	case <-time.After(2 * time.Second):
		t.Fatal("watcher stop did not settle the admitted ticket")
	}
	require.Equal(t, beforeAdmission.pins, leases.Held(), "watcher cleanup must leave no extra scoped generation pins")
}
