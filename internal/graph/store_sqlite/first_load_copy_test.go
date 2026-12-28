package store_sqlite

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// firstLoadBatches writes n loader batches of well under one threshold of log
// each and returns the largest log seen between them.
func firstLoadBatches(t *testing.T, s *Store, tag string, n int) (peak int64) {
	t.Helper()
	pad := strings.Repeat("x", 400)
	for b := range n {
		nodes := make([]*graph.Node, 0, 200)
		for i := range 200 {
			file := fmt.Sprintf("repo/%s/%d/%s.go", tag, b, pad)
			nodes = append(nodes, &graph.Node{
				ID: fmt.Sprintf("%s::F%d", file, i), Name: fmt.Sprintf("F%d", i),
				Kind: graph.KindFunction, FilePath: file, RepoPrefix: "repo",
			})
		}
		s.AddBatch(nodes, nil)
		peak = max(peak, s.retirementLogBytes())
	}
	return peak
}

// The loader of a first index keeps the log short on its own, and the
// background does not take the checkpoint lock from it.
func TestFirstLoadCheckpointsItsOwnLog(t *testing.T) {
	s, _ := openWALBoundStore(t)
	before := s.WALReclaimStats().Attempts
	s.BeginBulkLoad()
	require.True(t, s.firstLoadWindowOpen(), "the first load must engage")
	written := s.WALWriteMark()
	peak := firstLoadBatches(t, s, "a", 120)
	require.NotEqual(t, written.Salt, s.WALWriteMark().Salt, "the log started over")
	require.Less(t, peak, int64(walBoundCaseBytes))
	require.Zero(t, walBoundProbe(s).misses)
	_, err := s.beginBackgroundCheckpointAttempt(checkpointIgnoresCycle)
	require.ErrorIs(t, err, errWALCheckpointDeferredBulk)
	t.Logf("peak=%d reclaim attempts=%d", peak, s.WALReclaimStats().Attempts-before)

	// A loader that has stopped looking after a full log leaves it to the
	// background.
	unpin := pinWAL(t, s)
	firstLoadBatches(t, s, "b", 40)
	s.firstLoadCopy.seen.Store(time.Now().Add(-firstLoadCopyAbsent).UnixNano())
	attempt, err := s.beginBackgroundCheckpointAttempt(checkpointIgnoresCycle)
	require.NoError(t, err)
	s.finishBackgroundCheckpointAttempt(attempt)
	unpin()

	require.NoError(t, s.FlushBulk())
	require.False(t, s.firstLoadWindowOpen())
	attempt, err = s.beginBackgroundCheckpointAttempt(checkpointIgnoresCycle)
	require.NoError(t, err, "the background is back after the load")
	s.finishBackgroundCheckpointAttempt(attempt)
}

// A long reader keeps the log from starting over. The loader waits once, names
// it, goes on without being paced, and catches up when the reader ends.
func TestFirstLoadWaitsForALongReaderOnceAndNamesIt(t *testing.T) {
	setWALBoundTiming(t, 200*time.Millisecond, time.Hour)
	s, _ := openWALBoundStore(t)
	logs := captureReclaimLog(t)
	s.BeginBulkLoad()
	require.True(t, s.firstLoadWindowOpen(), "the first load must engage")
	firstLoadBatches(t, s, "a", 1)
	unpin := pinWAL(t, s)
	pinned := s.WALWriteMark()
	for b := 0; s.retirementLogBytes() < 3*walBoundCaseBytes; b++ {
		require.Less(t, b, 1000)
		firstLoadBatches(t, s, fmt.Sprintf("b%d", b), 1)
	}
	require.Equal(t, pinned.Salt, s.WALWriteMark().Salt)
	require.EqualValues(t, 1, walBoundProbe(s).misses)
	require.Zero(t, s.WALReclaimStats().BoundPaced)
	require.Regexp(t, `wal bound missed .*blocker="[^"]+ \(age `, logs.String())
	unpin()
	firstLoadBatches(t, s, "c", 2)
	require.Less(t, s.retirementLogBytes(), int64(walBoundCaseBytes))
	require.NoError(t, s.FlushBulk())

	pinWAL(t, s)
	for k := 0; s.retirementLogBytes() < 2*walBoundCaseBytes; k++ {
		_, err := boundChurnWrite(s, k)
		require.NoError(t, err)
	}
	require.Positive(t, s.WALReclaimStats().BoundPaced, "the limit applies again after the load")
}
