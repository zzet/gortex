package store_sqlite

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLogWALShrinkYieldRateLimited(t *testing.T) {
	logs := captureReclaimLog(t)
	var yields walReclaimSkipLog
	base := time.Unix(1_700_000_000, 0)

	logWALShrinkYield("build_lane_busy", 0, 96<<20, &yields, base)
	require.Equal(t, 1, strings.Count(logs.String(), "wal shrink yielded"))
	require.Contains(t, logs.String(), `n=1 reason="build_lane_busy" slices=0`)

	// A second yield inside the one-minute window is counted without emitting.
	logWALShrinkYield("writer_waiting", 0, 96<<20, &yields, base.Add(30*time.Second))
	require.Equal(t, 1, strings.Count(logs.String(), "wal shrink yielded"))

	// Once the interval passes, the coalesced count and latest reason are logged.
	logWALShrinkYield("", 0, 96<<20, &yields, base.Add(time.Minute))
	require.Equal(t, 2, strings.Count(logs.String(), "wal shrink yielded"))
	require.Contains(t, logs.String(), `n=2 reason="pass_budget" slices=0`)
}

func TestShrinkWALZeroSliceYieldLogsInReclaimLoop(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_CHECKPOINT_CYCLE_DEFER_MS", "")
	previousBudget, previousMark := walShrinkPassBudget, walShrinkInPlaceBytes
	walShrinkPassBudget, walShrinkInPlaceBytes = 50*time.Millisecond, 80<<20
	t.Cleanup(func() { walShrinkPassBudget, walShrinkInPlaceBytes = previousBudget, previousMark })
	setWALReclaimCadence(t, 20*time.Millisecond, 20*time.Millisecond, 100*time.Millisecond)

	s, _ := f2CheckpointFixture(t)
	path := s.dbPath + "-wal"
	makeF2WALDeadTail(t, s, 96<<20)

	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	logs := captureReclaimLog(t)

	cfg := walReclaimConfig{thresholdBytes: 128 << 10, readerWait: time.Second, truncateBudget: walReclaimTruncateBudget}
	done := make(chan struct{})
	go s.runWALReclaimLoop(cfg, path, walReclaimPollInterval, done)
	stopLoop := func() {
		s.stopCheckpointLoop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("reclaim loop did not stop")
		}
	}
	t.Cleanup(stopLoop)

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "wal shrink yielded")
	}, 2*time.Second, 5*time.Millisecond, "zero-slice yielding shrink pass must emit a log line")

	// Additional yielded passes inside the one-minute window must not flood the log.
	time.Sleep(2 * (walShrinkPassBudget + walReclaimPollInterval))
	stopLoop()

	out := logs.String()
	require.Equal(t, 1, strings.Count(out, "wal shrink yielded"))
	require.Contains(t, out, `reason="build_lane_busy"`)
	require.Contains(t, out, "slices=0")
}

func TestPassiveReclaimOwnsUsesPolicyBytesAndLogsStandAside(t *testing.T) {
	previousMark := walShrinkInPlaceBytes
	walShrinkInPlaceBytes = 80 << 20
	t.Cleanup(func() { walShrinkInPlaceBytes = previousMark })

	s, db := f2CheckpointFixture(t)
	path := s.dbPath + "-wal"
	makeF2WALDeadTail(t, s, 96<<20)

	// Physical WAL (96 MiB) exceeds threshold (128 KiB), but live frames stay
	// below threshold: reclaim will not run, so PASSIVE must not stand aside.
	s.walReclaim.cycle.loopThreshold.Store(128 << 10)
	require.False(t, s.cycleLane().reclaimOwns(path), "dead tail above threshold must not cause PASSIVE to stand aside")

	logs := captureReclaimLog(t)
	now := time.Now().Add(-3 * time.Hour)
	schedule := newWALCheckpointSchedule(now, time.Hour, 1)
	schedule.passive = &s.walPassive
	checkpoint := passiveCheckpointer{store: s, db: db}

	schedule.attemptYielding(now.Add(time.Hour), path, s.cycleLane(), checkpoint.run)
	require.Zero(t, s.WALPassiveStats().StoodAsideReclaim)
	require.EqualValues(t, 1, s.WALPassiveStats().Attempts)

	// Once live bytes exceed threshold, reclaim owns the WAL and PASSIVE stands
	// aside with a rate-limited log line (at most once per minute).
	s.walReclaim.cycle.loopThreshold.Store(1)
	require.NoError(t, churnWriteOnce(s, 1))
	require.True(t, s.cycleLane().reclaimOwns(path))

	t0 := now.Add(2 * time.Hour)
	require.False(t, schedule.attemptYielding(t0, path, s.cycleLane(), checkpoint.run))
	require.EqualValues(t, 1, s.WALPassiveStats().StoodAsideReclaim)
	require.Equal(t, 1, strings.Count(logs.String(), "wal checkpoint stood aside mode=PASSIVE reason=reclaim_owns"))
	require.Contains(t, logs.String(), "n=1")

	require.False(t, schedule.attemptYielding(t0.Add(30*time.Second), path, s.cycleLane(), checkpoint.run))
	require.EqualValues(t, 2, s.WALPassiveStats().StoodAsideReclaim)
	require.Equal(t, 1, strings.Count(logs.String(), "wal checkpoint stood aside mode=PASSIVE reason=reclaim_owns"))

	require.False(t, schedule.attemptYielding(t0.Add(time.Minute), path, s.cycleLane(), checkpoint.run))
	require.EqualValues(t, 3, s.WALPassiveStats().StoodAsideReclaim)
	require.Equal(t, 2, strings.Count(logs.String(), "wal checkpoint stood aside mode=PASSIVE reason=reclaim_owns"))
	require.Contains(t, logs.String(), "n=2")
}
