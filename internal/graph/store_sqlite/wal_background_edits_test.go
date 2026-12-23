package store_sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// One background writer at full speed with short edits in between. Each edit
// lets it pass only while the edit runs, so the log stays near the bound.
func TestWALBoundHoldsBetweenEdits(t *testing.T) {
	s, path := openWALBoundStore(t)
	lane := &fakeBuildLane{}
	lane.install(s)
	load := newWALBoundLoad(s, path)
	defer load.finish()
	load.startReaders(2)
	load.startWriters(1, 0, func(k int) (int64, error) { return boundChurnWrite(s, k) })
	deadline := time.Now().Add(2 * time.Minute)
	for k := 0; k < 12 || load.written.Load() <= 8*walBoundCaseBytes; k++ {
		require.True(t, time.Now().Before(deadline), "the writer makes too little progress")
		release := s.AnnounceWrite()
		lane.held.Store(true)
		started := time.Now()
		_, err := boundChurnWrite(s, k)
		took := time.Since(started)
		lane.held.Store(false)
		release()
		require.NoError(t, err)
		require.Less(t, took, 2*time.Second, "an edit never waits for the bound")
		time.Sleep(150 * time.Millisecond)
		// Between two edits the writer waits again, so a reset gets through
		// however long it takes on a loaded machine.
		require.Eventually(t, func() bool { return s.retirementLogBytes() < walBoundCaseBytes }, 15*time.Second, 5*time.Millisecond)
	}
	load.finish()
	require.NoError(t, load.firstErr())
	b := walBoundProbe(s)
	t.Logf("peak=%d written=%d waits=%d resets=%d misses=%d", load.peak.Load(), load.written.Load(), b.parks, b.resets, b.misses)
	require.Positive(t, b.resets)
	require.Less(t, load.peak.Load(), int64(3*walBoundCaseBytes))
}

// A reader that never ends keeps the log from a reset. After the miss the
// writer goes on, but the log grows no faster than the pace.
func TestWALBoundPacesWritersBehindALongReader(t *testing.T) {
	setWALBoundTiming(t, 200*time.Millisecond, time.Hour)
	prev := walBoundPaceBytesPerSecond
	walBoundPaceBytesPerSecond = 4 << 20
	defer func() { walBoundPaceBytesPerSecond = prev }()
	s, path := openWALBoundStore(t)
	unpin := pinWAL(t, s)
	load := newWALBoundLoad(s, path)
	defer load.finish()
	defer unpin()
	load.startWriters(1, 0, func(k int) (int64, error) { return boundChurnWrite(s, k) })
	require.Eventually(t, func() bool { return walBoundProbe(s).misses > 0 }, 20*time.Second, time.Millisecond)
	from, began := s.retirementLogBytes(), time.Now()
	time.Sleep(3 * time.Second)
	grown, allowed := s.retirementLogBytes()-from, int64(time.Since(began).Seconds()*(4<<20))
	require.Positive(t, grown, "a paced writer makes progress")
	require.Less(t, grown, allowed+(4<<20))
	require.Positive(t, s.WALReclaimStats().BoundPaced)
	load.finish()
	require.NoError(t, load.firstErr())

	// A paced writer holds nothing, and the end of its context ends the wait.
	walBoundPaceBytesPerSecond = 1
	s.walBound.mu.Lock()
	s.walBound.paceAt, s.walBound.paceFrom = time.Now(), WALWriteMark{Valid: true, Salt: s.WALWriteMark().Salt}
	s.walBound.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, s.writeMu.LockContext(ctx), context.DeadlineExceeded)
}

// Edits that keep ending the wait do not keep the blocked reset quiet.
func TestWALBoundReportsALongReaderBetweenEdits(t *testing.T) {
	setWALBoundTiming(t, 400*time.Millisecond, time.Hour)
	s, path := openWALBoundStore(t)
	unpin := pinWAL(t, s)
	load := newWALBoundLoad(s, path)
	defer load.finish()
	defer unpin()
	load.startWriters(1, 0, func(k int) (int64, error) { return boundChurnWrite(s, k) })
	require.Eventually(t, func() bool {
		time.Sleep(150 * time.Millisecond)
		release := s.AnnounceWrite()
		time.Sleep(20 * time.Millisecond)
		release()
		return walBoundProbe(s).misses > 0
	}, 20*time.Second, time.Millisecond)
	load.finish()
	require.NoError(t, load.firstErr())
}

// The bulk load of a first index waits for a reset like any writer, but after a
// miss it is not paced. The writers after it are.
func TestWALBoundDoesNotPaceAFirstBulkLoad(t *testing.T) {
	setWALBoundTiming(t, 200*time.Millisecond, time.Hour)
	s, _ := openWALBoundStore(t)
	write := func(over int64) {
		t.Helper()
		for k := 0; s.retirementLogBytes() < over; k++ {
			_, err := boundChurnWrite(s, k)
			require.NoError(t, err)
		}
	}
	s.BeginBulkLoad()
	require.True(t, s.bulkWindowOpen.Load(), "the first load must engage")
	unpin := pinWAL(t, s)
	write(8 * walBoundCaseBytes)
	require.Positive(t, walBoundProbe(s).misses)
	require.Zero(t, s.WALReclaimStats().BoundPaced)
	unpin()
	require.NoError(t, s.FlushBulk())

	pinWAL(t, s)
	write(2 * walBoundCaseBytes)
	require.Positive(t, s.WALReclaimStats().BoundPaced, "the limit applies again after the load")
}
