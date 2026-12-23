package store_sqlite

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// startupWALOverMark is a store whose log is over the mark and which no
// reclaim loop serves, so only the test decides what runs.
func startupWALOverMark(t *testing.T, limit time.Duration) (*Store, *sql.DB) {
	t.Helper()
	s, db := warmupWALFixture(t)
	for k := 0; s.retirementLogBytes() <= 2<<20; k++ {
		_, err := boundChurnWrite(s, k)
		require.NoError(t, err)
	}
	prev := retirementWALWaitMax
	retirementWALWaitMax = limit
	t.Cleanup(func() { retirementWALWaitMax = prev })
	return s, db
}

// A checkpoint that outlasts the limit is progress, not a refusal. Without the
// startup mark the same wait still ends at the limit.
func TestStartupWALWaitOutlastsARunningCheckpoint(t *testing.T) {
	s, db := startupWALOverMark(t, 100*time.Millisecond)
	attempt, err := s.beginCheckpointAttempt(checkpointIgnoresCycle, true)
	require.NoError(t, err)
	defer s.finishBackgroundCheckpointAttempt(attempt)
	err = s.AwaitWarmupWAL(t.Context())
	require.ErrorIs(t, err, ErrWarmupWALPressure)
	require.ErrorContains(t, err, "running=reclaim age=")

	logs := captureReclaimLog(t)
	unpin := pinWAL(t, s)
	done := make(chan error, 1)
	go func() { done <- s.AwaitWarmupWAL(WithStartupWALWait(t.Context(), nil)) }()
	select {
	case err := <-done:
		require.Failf(t, "the wait ended while the copy ran", "err=%v", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.Regexp(t, `startup reconcile still waits .*running=reclaim age=\S+ reader="[^"]+ \(age `, logs.String())
	unpin()
	// The copy finishes and the next write starts the log over.
	_, err = checkpointWALOnceOn(t.Context(), db, "RESTART")
	require.NoError(t, err)
	s.writeMu.Lock()
	_, err = s.writerDB.Exec(`UPDATE wal_churn SET payload='after-the-copy' WHERE id=1`)
	s.writeMu.Unlock()
	require.NoError(t, err)
	s.finishBackgroundCheckpointAttempt(attempt)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the wait outlived the copy")
	}
}

// Nothing runs: the limit stands. A copy that never ends meets the cap.
func TestStartupWALWaitStillEnds(t *testing.T) {
	s, _ := startupWALOverMark(t, 100*time.Millisecond)
	ctx := WithStartupWALWait(t.Context(), nil)
	started := time.Now()
	err := s.AwaitWarmupWAL(ctx)
	require.ErrorIs(t, err, ErrWarmupWALPressure)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "reclaim_last=")
	require.GreaterOrEqual(t, time.Since(started), 100*time.Millisecond)

	prev := startupWALWaitCap
	startupWALWaitCap = 300 * time.Millisecond
	defer func() { startupWALWaitCap = prev }()
	attempt, err := s.beginCheckpointAttempt(checkpointIgnoresCycle, false)
	require.NoError(t, err)
	defer s.finishBackgroundCheckpointAttempt(attempt)
	err = s.AwaitWarmupWAL(ctx)
	require.ErrorIs(t, err, ErrWarmupWALPressure)
	require.ErrorContains(t, err, "running=checkpoint age=")

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.NotErrorIs(t, s.AwaitWarmupWAL(canceled), ErrWarmupWALPressure)
}

// An edit ends the wait at once and without a refusal, whether it is announced
// or queued for the repository's lane.
func TestStartupWALWaitEndsForAnEdit(t *testing.T) {
	s, _ := startupWALOverMark(t, time.Minute)
	var queued atomic.Bool
	for name, edit := range map[string]func() func(){
		"announced": s.AnnounceWrite,
		"queued": func() func() {
			queued.Store(true)
			return func() { queued.Store(false) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- s.AwaitWarmupWAL(WithStartupWALWait(t.Context(), queued.Load)) }()
			select {
			case err := <-done:
				require.Failf(t, "the wait ended before the edit", "err=%v", err)
			case <-time.After(100 * time.Millisecond):
			}
			defer edit()()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				require.Fail(t, "the wait held back an edit")
			}
		})
	}
}
