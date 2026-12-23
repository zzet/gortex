package store_sqlite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// starvationCall is one checkpoint the PASSIVE schedule ran, at its offset
// from the start of the drive.
type starvationCall struct {
	at     time.Duration
	forced bool
}

// driveHeldLane polls the schedule every second from 0 to until (exclusive),
// with explicit times, running before(at) ahead of each poll. The checkpoint
// reports incomplete with a retry and touches nothing, so it is no progress.
func driveHeldLane(sched *walCheckpointSchedule, start time.Time, walPath string, view cycleLane, until time.Duration, before func(at time.Duration)) []starvationCall {
	var calls []starvationCall
	for at := time.Duration(0); at < until; at += time.Second {
		if before != nil {
			before(at)
		}
		sched.attemptYielding(start.Add(at), walPath, view, func(forced bool) (bool, bool) {
			calls = append(calls, starvationCall{at: at, forced: forced})
			return false, true
		})
	}
	return calls
}

// WAL progress inside the episode restarts the starvation clock: a PASSIVE
// that advances the backfill, or a reset that restarts the log, at 6 s moves
// the forced run from the bound to 6 s + the bound.
func TestPassiveStarvationClockRestartsOnWALProgress(t *testing.T) {
	const bound = 10 * time.Second
	const progressAt = 6 * time.Second
	for _, kind := range []string{"backfill", "reset"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
			s, path := openWALReclaimStore(t)
			defer func() { _ = s.Close() }()
			seedWALChurnTable(t, s)
			growWAL(t, s, 4)
			walPath := path + "-wal"
			ckpt, err := openWALReclaimCheckpointDB(s.dbPath)
			require.NoError(t, err)
			defer func() { _ = ckpt.Close() }()

			lane := &fakeBuildLane{}
			lane.install(s)
			lane.held.Store(true)
			defer lane.held.Store(false)
			view := cycleLane{store: s, maxDeferral: bound}

			progressed := false
			progress := func(at time.Duration) {
				if at != progressAt {
					return
				}
				backfillBefore, before := passiveBackfillMark(s.dbPath)
				require.True(t, before.Valid)
				switch kind {
				case "backfill":
					_, err := checkpointWALOnceOn(t.Context(), ckpt, "PASSIVE")
					require.NoError(t, err)
				case "reset":
					_, err := checkpointWALOnceOn(t.Context(), ckpt, "TRUNCATE")
					require.NoError(t, err)
					growWAL(t, s, 1) // the log restarts and is over the gate again
				}
				backfillAfter, after := passiveBackfillMark(s.dbPath)
				require.True(t, backfillAfter != backfillBefore || after.Salt != before.Salt, "the fixture made no WAL progress")
				progressed = true
			}
			start := time.Now()
			sched := newWALCheckpointSchedule(start, time.Hour, 64)
			calls := driveHeldLane(&sched, start, walPath, view, progressAt+bound+time.Second, progress)
			require.True(t, progressed)
			require.Equal(t, []starvationCall{{at: progressAt + bound, forced: true}}, calls,
				"the forced PASSIVE must wait a full bound after the last WAL progress")
			require.EqualValues(t, 1, s.WALReclaimStats().CycleForced)
		})
	}
}

// Over the reclaim's threshold the PASSIVE stands aside for the reclaim — but
// on a busy lane the reclaim is refused, so once the lane has kept the log
// without progress for the bound the PASSIVE stops standing aside and runs
// forced. An idle lane still stands aside: the reclaim is free to run.
func TestPassiveStopsStandingAsideWhenReclaimStarved(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	s, path := openWALReclaimStore(t)
	defer func() { _ = s.Close() }()
	seedWALChurnTable(t, s)
	growWAL(t, s, 4)
	walPath := path + "-wal"

	// A running reclaim loop whose threshold the log is over: it owns it.
	s.walReclaim.cycle.loopThreshold.Store(1)
	defer s.walReclaim.cycle.loopThreshold.Store(0)
	lane := &fakeBuildLane{}
	lane.install(s)
	const bound = 10 * time.Second
	view := cycleLane{store: s, maxDeferral: bound}
	require.True(t, view.reclaimOwns(walPath))

	start := time.Now()
	idle := newWALCheckpointSchedule(start, time.Hour, 64)
	idle.passive = &s.walPassive
	require.Empty(t, driveHeldLane(&idle, start, walPath, view, 3*bound, nil), "an idle lane must leave an owned log to the reclaim")
	require.Positive(t, s.WALPassiveStats().StoodAsideReclaim)

	lane.held.Store(true)
	defer lane.held.Store(false)
	busy := newWALCheckpointSchedule(start, time.Hour, 64)
	busy.passive = &s.walPassive
	stoodBefore := s.WALPassiveStats().StoodAsideReclaim
	calls := driveHeldLane(&busy, start, walPath, view, bound+time.Second, nil)
	require.Equal(t, []starvationCall{{at: bound, forced: true}}, calls, "a starved stand-aside must end in one forced PASSIVE at the bound")
	require.Greater(t, s.WALPassiveStats().StoodAsideReclaim, stoodBefore, "before the bound the PASSIVE still stands aside")
	require.EqualValues(t, 1, s.WALReclaimStats().CycleForced)
}

// The forced PASSIVE (the real background producer) takes no writer — it
// completes while another holder keeps the write gate the whole time — and
// its copy runs as a paced pass: it waits on the editing copy budget and
// never pauses for the held lane.
func TestForcedPassiveTakesNoWriterAndIsPaced(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	s, path := openWALReclaimStore(t)
	defer func() { _ = s.Close() }()
	seedWALChurnTable(t, s)
	growWAL(t, s, 8)
	ckpt, err := openWALReclaimCheckpointDB(s.dbPath)
	require.NoError(t, err)
	defer func() { _ = ckpt.Close() }()

	lane := &fakeBuildLane{}
	lane.install(s)
	lane.held.Store(true)
	defer lane.held.Store(false)
	slowCopy(t, s, 120<<20) // 2 MiB/s with a 256 KiB bucket: a few seconds for this log

	copyBefore := s.WALCopyStats()
	passiveBefore := s.WALPassiveStats()
	backfillBefore, _ := passiveBackfillMark(path)

	s.writeMu.Lock()
	type outcome struct{ complete, retry bool }
	done := make(chan outcome, 1)
	go func() {
		checkpoint := passiveCheckpointer{store: s, db: ckpt}
		complete, retry := checkpoint.run(true)
		done <- outcome{complete, retry}
	}()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(60 * time.Second):
		s.writeMu.Unlock()
		<-done
		t.Fatal("the forced PASSIVE did not finish while a writer held the gate")
	}
	s.writeMu.Unlock()

	require.True(t, got.complete, "the forced PASSIVE must complete without the writer")
	require.False(t, got.retry)
	backfillAfter, _ := passiveBackfillMark(path)
	require.Greater(t, backfillAfter, backfillBefore, "the forced PASSIVE copied no frames")
	copyAfter := s.WALCopyStats()
	require.Equal(t, copyBefore.Passes+1, copyAfter.Passes, "the forced PASSIVE must run as a paced pass")
	require.Greater(t, copyAfter.BudgetWait, copyBefore.BudgetWait, "the forced PASSIVE must wait on the copy budget")
	require.Equal(t, copyBefore.PausedPasses, copyAfter.PausedPasses, "the forced PASSIVE must not pause for the held lane")
	require.Equal(t, passiveBefore.Complete+1, s.WALPassiveStats().Complete)
}

// GORTEX_SQLITE_WAL_CHECKPOINT_CYCLE_DEFER_MS sets the starvation bound: 10 s
// by default, an override moves the forced run, and 0 turns the lane yield
// off (the due attempt runs at once, unforced).
func TestCycleDeferralBoundSetting(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		want      time.Duration
		calls     []starvationCall
	}{
		{name: "default", env: "", want: 10 * time.Second, calls: []starvationCall{{at: 10 * time.Second, forced: true}}},
		{name: "override", env: "3000", want: 3 * time.Second, calls: []starvationCall{{at: 3 * time.Second, forced: true}, {at: 7 * time.Second, forced: true}}},
		{name: "off", env: "0", want: 0, calls: []starvationCall{{at: 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
			t.Setenv("GORTEX_SQLITE_WAL_CHECKPOINT_CYCLE_DEFER_MS", tc.env)
			s, path := openWALReclaimStore(t)
			defer func() { _ = s.Close() }()
			require.Equal(t, tc.want, s.maxCycleDeferral())
			seedWALChurnTable(t, s)
			growWAL(t, s, 2)

			lane := &fakeBuildLane{}
			lane.install(s)
			lane.held.Store(true)
			defer lane.held.Store(false)
			start := time.Now()
			sched := newWALCheckpointSchedule(start, time.Hour, 64)
			calls := driveHeldLane(&sched, start, path+"-wal", s.cycleLane(), 11*time.Second, nil)
			if tc.name == "off" {
				calls = calls[:1] // the yield is off: every poll runs; the first is enough
			}
			require.Equal(t, tc.calls, calls)
		})
	}
}
