package store_sqlite

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWarmupShrinkPermissionIsLiveAndDoesNotAuthorizeOtherCompletion(t *testing.T) {
	s, _ := finalBackfillFixture(t)
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer lane.held.Store(false)
	s.warmupWALWaiters.Store(1)
	defer s.warmupWALWaiters.Store(0)
	require.NoError(t, s.reclaimCompletionCause(t.Context(), &walReclaimResult{warmupShrink: true}))
	require.ErrorIs(t, s.reclaimCompletionCause(t.Context(), &walReclaimResult{}), errWALReclaimEditBurst, "blocked warmup cannot authorize reset/adaptive/closed-gate work")
	release := s.AnnounceInteractiveRead()
	require.ErrorIs(t, s.reclaimCompletionCause(t.Context(), &walReclaimResult{warmupShrink: true}), errWALReclaimInteractiveRead)
	release()
	release = s.AnnounceWrite()
	require.ErrorIs(t, s.reclaimCompletionCause(t.Context(), &walReclaimResult{warmupShrink: true}), s.writeDemandCause())
	release()
	s.warmupWALWaiters.Store(0)
	require.ErrorIs(t, s.reclaimCompletionCause(t.Context(), &walReclaimResult{warmupShrink: true}), errWALReclaimEditBurst)
}

// A refresh backing off may let shrink past a busy build lane, but an
// announced edit must still win, even if the shrink already queued.
func TestRefreshWALBackoffYieldsShrinkToAnnouncedEdit(t *testing.T) {
	s, db := f2CheckpointFixture(t)
	size := walShrinkKeepBytes + walShrinkMinSlice
	previous := walShrinkInPlaceBytes
	walShrinkInPlaceBytes = size
	defer func() { walShrinkInPlaceBytes = previous }()
	makeF2WALDeadTail(t, s, size)
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer lane.held.Store(false)
	defer s.AnnounceRefreshWALWait()()

	// Admit a shrink past the lane, but announce the edit before it gets
	// the writer. The announcement alone must prevent the truncate.
	s.writeMu.Lock()
	queued := f2Async(t, func() error {
		_, err := s.shrinkWALSliceOnce(t.Context(), db, walShrinkMinSlice)
		return err
	})
	var release func()
	func() {
		defer s.writeMu.Unlock()
		require.Eventually(t, func() bool { return s.writeMu.reclaimWaiters.Load() > 0 }, time.Second, time.Millisecond)
		release = s.AnnounceWrite()
	}()
	defer release()
	require.ErrorIs(t, queued(), walIntentDemand)
	require.Equal(t, size, walFileSize(s.dbPath+"-wal"))

	// The next pass sees the same edit before admission. It must leave the
	// writer available and the pending cleanup intact.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*walReclaimYieldPoll)
		defer cancel()
		slices, _, reason, err := s.shrinkWALBoundedWithReason(ctx, db, 0)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, "writer_waiting", reason)
		require.Zero(t, slices)
	})
	require.True(t, s.walShrinkPending.Load())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, f2WritePayload(ctx, s, "foreground edit"))
	release()

	// Keep the lane busy and the refresh backed off until shrink finishes.
	_, shrunk, err := s.shrinkWAL(ctx, db)
	require.NoError(t, err)
	require.Positive(t, shrunk)
	require.Equal(t, walShrinkKeepBytes, walFileSize(s.dbPath+"-wal"))
	require.False(t, s.walShrinkPending.Load())
}

func TestWarmupShrinkWithdrawnWhileWriterAdmissionQueued(t *testing.T) {
	s, _ := finalBackfillFixture(t)
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer lane.held.Store(false)
	s.warmupWALWaiters.Store(1)
	defer s.warmupWALWaiters.Store(0)
	s.writeMu.Lock()
	held := true
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	done := make(chan error, 1)
	joined := false
	defer func() {
		cancel()
		if held {
			s.writeMu.Unlock()
		}
		if !joined {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("owned shrink admission did not join")
			}
		}
	}()
	res := &walReclaimResult{warmupShrink: true}
	go func() {
		err := s.lockWALReclaimCompletion(ctx, res)
		if err == nil {
			s.writeMu.Unlock()
		}
		done <- err
	}()
	require.Eventually(t, func() bool { return s.writeMu.reclaimWaiters.Load() > 0 }, time.Second, time.Millisecond)
	s.warmupWALWaiters.Store(0)
	s.writeMu.Unlock()
	held = false
	err := <-done
	joined = true
	require.ErrorIs(t, err, errWALReclaimEditBurst, "entry-time warmup permission survived withdrawal")
	require.True(t, res.deferredEditBurst)
	require.True(t, s.writeMu.TryLock(), "refused completion retained the writer")
	s.writeMu.Unlock()
	require.EqualValues(t, 1, s.WALReclaimStats().EditBurstWriterHold.Count(), "an actual short admission check is still a burst hold")
}

func TestWarmupShrinkWithdrawalBeforeJournalRestoreRetainsPendingCleanup(t *testing.T) {
	s, db := finalBackfillFixture(t)
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer lane.held.Store(false)
	s.warmupWALWaiters.Store(1)
	defer s.warmupWALWaiters.Store(0)
	old := walShrinkBeforeRestore
	defer func() { walShrinkBeforeRestore = old }()
	walShrinkBeforeRestore = func() { s.warmupWALWaiters.Store(0) }
	_, _, err := s.shrinkWAL(t.Context(), db)
	require.ErrorIs(t, err, errWALReclaimEditBurst)
	require.True(t, s.walShrinkPending.Load(), "warmup returning after its first slice lost journal-limit cleanup")
	lane.held.Store(false)
	require.NoError(t, s.restoreWriterJournalLimit(t.Context()))
	require.False(t, s.walShrinkPending.Load())
}

// A reset in place frees the frames and leaves the file at its size. A checkout
// build refused on that size does not wait in the store, so the busy lane kept
// the shrink, and every retry, waiting until the edits stopped. Its request
// admits the shrink down to the size it needs; an edit still wins.
func TestRefusedCheckoutGetsItsShrinkInABusyLane(t *testing.T) {
	s, db := f2CheckpointFixture(t)
	size := walShrinkKeepBytes + 2*walShrinkMinSlice
	previous := walShrinkInPlaceBytes
	walShrinkInPlaceBytes = size
	defer func() { walShrinkInPlaceBytes = previous }()
	makeF2WALDeadTail(t, s, size)
	path := s.dbPath + "-wal"
	s.walReclaim.update(func(st *WALReclaimStats) { st.CeilingBytes = 2 * (size - 1) })
	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer lane.held.Store(false)
	defer s.AnnounceCheckoutRefresh()()
	shrink := func(wait time.Duration) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		_, _, _, _ = s.shrinkWALBoundedWithReason(ctx, db, 0)
	}

	shrink(3 * walReclaimYieldPoll)
	require.Equal(t, size, walFileSize(path), "nobody asked for a smaller file")

	s.RequestWALReclaim()
	release := s.AnnounceWrite()
	defer release()
	shrink(3 * walReclaimYieldPoll)
	require.Equal(t, size, walFileSize(path), "an announced edit wins")
	release()

	shrink(2 * time.Second)
	require.Less(t, walFileSize(path), size)
	require.False(t, s.walShrinkOwed(), "the file fits now")
	require.True(t, s.walShrinkPending.Load(), "the rest waits for a quiet lane")
}
