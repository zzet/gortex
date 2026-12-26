package store_sqlite

import (
	"context"
	"database/sql"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Admission, reader turnover and cancellation run through the real checkpoint
// lease policy; setting a result flag alone would not prove the bulk boundary.
func TestWALBulkCompletionAdmissionAndReaderTurnover(t *testing.T) {
	for _, kind := range []string{"below_ceiling", "reader_turnover", "lane_cancellation"} {
		t.Run(kind, func(t *testing.T) {
			s, db := finalBackfillFixture(t)
			engaged, err := s.BeginGenerationBulkLoad(77)
			require.NoError(t, err)
			require.True(t, engaged)
			defer func() { require.NoError(t, s.EndGenerationBulkLoadFor(77)) }()
			reader, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			defer func() { _ = reader.Rollback() }()
			var payload string
			require.NoError(t, reader.QueryRow(`SELECT payload FROM wal_churn WHERE id = 1`).Scan(&payload))
			s.writeMu.Lock()
			tx, err := s.beginWriteContext(t.Context())
			if err == nil {
				_, err = tx.Exec(`UPDATE wal_churn SET payload = 'bulk-after-reader' WHERE id = 1`)
				if err == nil {
					err = tx.Commit()
				} else {
					_ = tx.Rollback()
				}
			}
			s.writeMu.Unlock()
			require.NoError(t, err)
			size := walFileSize(s.dbPath + "-wal")
			require.Positive(t, size)
			cfg := walReclaimConfig{thresholdBytes: size, ceilingBytes: size / 2, readerWait: time.Second, truncateBudget: walReclaimTruncateBudget}
			var busy atomic.Bool
			if kind == "lane_cancellation" {
				s.SetBuildLaneBusy(busy.Load)
			}
			if kind == "below_ceiling" {
				cfg.ceilingBytes = size + 1
			}
			if kind == "below_ceiling" {
				res := s.reclaimWALAttempt(cfg, db, s.dbPath+"-wal")
				require.Equal(t, walReclaimSkipped, res.outcome)
				require.False(t, res.bulkCompletion)
				require.False(t, res.leaseOverride)
				require.Zero(t, res.writerHold)
				require.Zero(t, s.WALReclaimStats().LastResortRuns)
				return
			}
			// This qualifying bulk WAL is below the separate four-times-ceiling mark.
			// Urgency does not affect lease admission, but keeps waiting writes from
			// abandoning the reader-turnover completion we are exercising.
			cfg.thresholdBytes = 1
			heldCopy := make(chan struct{})
			var once sync.Once
			walCheckpointCallObserver = func(mode string, _ time.Time, _ time.Duration) {
				if mode == "PASSIVE" && s.writeMu.held() && bulkCompletionHeldCaller() {
					once.Do(func() { close(heldCopy) })
				}
			}
			defer func() { walCheckpointCallObserver = nil }()
			done := make(chan walReclaimResult, 1)
			go func() { done <- s.reclaimWALAttempt(cfg, db, s.dbPath+"-wal") }()
			// Always unblock and join the owned attempt before closing the store.
			joined := false
			defer func() {
				_ = reader.Rollback()
				if !joined {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("bulk completion did not join")
					}
				}
			}()
			select {
			case <-heldCopy:
			case <-time.After(5 * time.Second):
				t.Fatal("bulk completion never reached its held copy")
			}
			require.False(t, s.readGate.closed.Load(), "bulk completion must keep admitting readers")
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var count int
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM wal_churn`).Scan(&count))
			require.Positive(t, count)
			if kind == "lane_cancellation" {
				busy.Store(true)
			} else {
				require.NoError(t, reader.Rollback())
			}
			var res walReclaimResult
			select {
			case res = <-done:
				joined = true
			case <-time.After(5 * time.Second):
				t.Fatal("bulk completion did not finish")
			}
			require.True(t, res.bulkCompletion)
			require.True(t, res.leaseOverride)
			require.EqualValues(t, 1, s.WALReclaimStats().LeaseOverrides)
			require.False(t, res.lastResort)
			require.Zero(t, s.WALReclaimStats().LastResortRuns, "bulk completion is not a four-times-ceiling event")
			require.False(t, res.pauseClosed)
			require.Zero(t, res.pause)
			require.Less(t, res.writerHold, walReclaimMaxWriterHold+100*time.Millisecond)
			require.True(t, s.writeMu.TryLock(), "completion retained the application writer")
			s.writeMu.Unlock()
			if kind == "lane_cancellation" {
				require.Equal(t, walReclaimSkipped, res.outcome)
				require.Equal(t, "build_lane_busy", res.reason)
				require.False(t, res.openGate)
				require.Less(t, res.writerHold, time.Second)
			} else {
				require.Equal(t, walReclaimReset, res.outcome, res.reason)
				require.True(t, res.openGate)
				require.True(t, walLogIsReset(s.dbPath, s.dbPath+"-wal"))
			}
			_ = reader.Rollback()
			require.NoError(t, s.db.QueryRow(`SELECT payload FROM wal_churn WHERE id = 1`).Scan(&payload))
			require.Equal(t, "bulk-after-reader", payload)
		})
	}
}

func busyBulkPressureFixture(t *testing.T) (*Store, *sql.DB, walReclaimConfig) {
	t.Helper()
	s, ckpt := f2CheckpointFixture(t)
	// Discard the seed table's retained WAL allocation before measuring the
	// ceiling. Otherwise the storm only reuses pages in that allocation.
	_, err := checkpointWALOnceOn(t.Context(), ckpt, "TRUNCATE")
	require.NoError(t, err)
	engaged, err := s.BeginGenerationBulkLoad(77)
	require.NoError(t, err)
	require.True(t, engaged)
	t.Cleanup(func() { require.NoError(t, s.EndGenerationBulkLoadFor(77)) })
	require.NoError(t, f2WritePayload(t.Context(), s, "in bulk window"))
	s.SetBuildLaneBusy(func() bool { return true })
	size := s.walReclaimPolicyBytes(s.dbPath + "-wal")
	require.Positive(t, size)
	return s, ckpt, walReclaimConfig{
		thresholdBytes: 1, ceilingBytes: size, hardCapBytes: 64 << 20,
		readerWait: time.Second, drainDeadline: defaultWALReclaimDrainDeadline,
	}
}

func TestWALBulkPressureWhileBuildLaneBusy(t *testing.T) {
	for _, scenario := range []string{"at_ceiling", "in_place", "below_ceiling", "requested", "requested_idle_lane", "interactive_read", "announced_write"} {
		t.Run(scenario, func(t *testing.T) {
			s, ckpt, cfg := busyBulkPressureFixture(t)
			path := s.dbPath + "-wal"
			var before WALWriteMark
			var resetConn *sql.Conn
			switch scenario {
			case "in_place":
				previous, observer := walShrinkInPlaceBytes, walResetCheckpointConnObserver
				walShrinkInPlaceBytes = 1
				walResetCheckpointConnObserver = func(_ context.Context, conn *sql.Conn) { resetConn = conn }
				defer func() { walShrinkInPlaceBytes, walResetCheckpointConnObserver = previous, observer }()
				before = s.WALWriteMark()
			case "below_ceiling":
				cfg.ceilingBytes++
			case "requested", "requested_idle_lane": // a checkout build was refused on the log's size
				cfg.ceilingBytes++
				s.RequestWALReclaim()
				if scenario == "requested_idle_lane" {
					s.SetBuildLaneBusy(func() bool { return false })
				}
			case "interactive_read":
				defer s.AnnounceInteractiveRead()()
			case "announced_write":
				defer s.AnnounceWrite()()
			}

			res := s.reclaimWALAttempt(cfg, ckpt, path)
			require.Zero(t, s.WALReclaimStats().LastResortRuns)
			require.Zero(t, s.WALReclaimStats().CycleCeilingRuns, "must not use the hard cap")
			require.False(t, res.adaptiveUsed)
			require.False(t, res.pauseClosed)
			switch scenario {
			case "below_ceiling":
				require.Equal(t, "checkpoint_lease", res.reason)
				require.False(t, res.leaseOverride)
			case "interactive_read":
				require.True(t, res.deferredInteractiveRead, res.reason)
				require.Zero(t, res.writerHold)
				require.False(t, walLogIsReset(s.dbPath, path))
				require.True(t, s.leaseOverrideDue(time.Now()), "a refusal before writer admission must not spend spacing")
			default: // an announcement alone does not need the writer
				require.Equal(t, walReclaimReset, res.outcome, res.reason)
				require.True(t, res.pressure)
				require.EqualValues(t, 1, s.WALCopyStats().PressureLaneResets, "only the short pressure reset")
				require.True(t, res.leaseOverride)
				require.False(t, res.bulkCompletion, "must not borrow the bulk completion hold")
				if scenario == "in_place" {
					require.Same(t, s.bulkConn, resetConn)
					require.True(t, walInPlaceResetCompleted(before, s.WALWriteMark()))
					require.EqualValues(t, 1, s.WALReclaimStats().ShrinkInPlaceResets)
				} else {
					require.True(t, walLogIsReset(s.dbPath, path))
				}
				assertBulkPressureCooldown(t, s, ckpt, cfg)
			}
		})
	}
}

func assertBulkPressureCooldown(t *testing.T, s *Store, ckpt *sql.DB, cfg walReclaimConfig) {
	t.Helper()
	path := s.dbPath + "-wal"
	const chunk = "after reclaim "
	next := strings.Repeat(chunk, 1+int(cfg.ceilingBytes)/len(chunk))
	require.NoError(t, f2WritePayload(t.Context(), s, next))
	require.GreaterOrEqual(t, s.walReclaimPolicyBytes(path), cfg.ceilingBytes)
	repeat := s.reclaimWALAttempt(cfg, ckpt, path)
	require.Equal(t, walReclaimSkipped, repeat.outcome, repeat.reason)
	require.Equal(t, "checkpoint_lease", repeat.reason, "the first reset spent the lease override cooldown")
	var payload string
	require.NoError(t, s.db.QueryRow(`SELECT payload FROM wal_churn WHERE id = 1`).Scan(&payload))
	require.Equal(t, next, payload)
}

func TestWALBulkPressureYieldsToParkedWriter(t *testing.T) {
	s, ckpt, cfg := busyBulkPressureFixture(t)
	setPressureWriterWait(t, 100*time.Millisecond)
	s.writeMu.Lock()
	writer := f2Async(t, func() error { return f2WritePayload(t.Context(), s, "queued edit") })
	res := func() walReclaimResult {
		defer s.writeMu.Unlock()
		require.Eventually(t, func() bool { return s.writeMu.waiting() > 0 }, time.Second, time.Millisecond)
		return s.reclaimWALAttempt(cfg, ckpt, s.dbPath+"-wal")
	}()
	require.NoError(t, writer())
	require.Equal(t, "writer_waiting", res.reason)
	require.Zero(t, res.writerHold)
	require.True(t, s.leaseOverrideDue(time.Now()))
}

// setPressureWriterWait bounds an attempt's retries.
func setPressureWriterWait(t *testing.T, wait time.Duration) {
	t.Helper()
	previous := walReclaimPressureWriterWait
	walReclaimPressureWriterWait = wait
	t.Cleanup(func() { walReclaimPressureWriterWait = previous })
}

// Two background producers queue behind each other inside a bulk window, so
// every short hold finds a writer waiting. Once that has lasted for
// walReclaimWriterTurnAfter the override takes a turn on the pinned connection.
func TestWALBulkPressureTakesATurnBetweenProducers(t *testing.T) {
	setWriterTurn(t, 10*time.Second, 2*time.Second)
	s, ckpt, cfg := busyBulkPressureFixture(t)
	setPressureWriterWait(t, 100*time.Millisecond)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer func() { close(stop); wg.Wait() }()
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s.writeMu.Lock()
				time.Sleep(5 * time.Millisecond)
				s.writeMu.Unlock()
			}
		}()
	}
	require.Eventually(t, func() bool { return s.writeMu.waiting() == 2 }, 5*time.Second, time.Millisecond)
	path := s.dbPath + "-wal"
	res := s.reclaimWALOnce(cfg, ckpt, path)
	require.Equal(t, walReclaimDeferred, res.outcome)
	require.Equal(t, "writer_waiting", res.reason)
	require.True(t, s.leaseOverrideDue(time.Now()))

	s.walReclaim.starvation.since.Store(time.Now().Add(-walReclaimWriterTurnAfter).UnixNano())
	res = s.reclaimWALOnce(cfg, ckpt, path)
	require.Equal(t, walReclaimReset, res.outcome, res.reason)
	require.True(t, res.leaseOverride)
	require.True(t, walLogIsReset(s.dbPath, path))
	require.LessOrEqual(t, res.writerSpent, walReclaimWriterTurnHold+testTimingSlack(100*time.Millisecond))
	require.False(t, s.leaseOverrideDue(time.Now()), "a reset spends the spacing")
}

func TestWALBulkPressureCooldownAfterAdmission(t *testing.T) {
	for _, scenario := range []string{"writer", "interactive_read", "exhausted"} {
		t.Run(scenario, func(t *testing.T) {
			s, ckpt, cfg := busyBulkPressureFixture(t)
			path := s.dbPath + "-wal"
			setPressureWriterWait(t, 100*time.Millisecond)
			previous := walPressureResetHook
			var release func()
			var writers sync.WaitGroup
			walPressureResetHook = func(ctx context.Context) {
				switch scenario {
				case "writer":
					writers.Go(func() { s.writeMu.Lock(); s.writeMu.Unlock() }) //nolint:staticcheck // only the queueing matters
					<-ctx.Done()
				case "interactive_read":
					if release == nil {
						release = s.AnnounceInteractiveRead()
					}
				case "exhausted":
					<-ctx.Done()
				}
			}
			res := func() walReclaimResult {
				defer func() {
					walPressureResetHook = previous
					if release != nil {
						release()
					}
					writers.Wait()
				}()
				return s.reclaimWALAttempt(cfg, ckpt, path)
			}()
			require.Positive(t, res.writerHolds, "the interruption must follow admission")
			require.NotEqual(t, walReclaimReset, res.outcome)
			require.GreaterOrEqual(t, s.walReclaimPolicyBytes(path), cfg.ceilingBytes)
			retry := s.reclaimWALAttempt(cfg, ckpt, path)
			if scenario == "exhausted" {
				require.Equal(t, "checkpoint_lease", retry.reason)
				require.Zero(t, retry.writerHolds)
				return
			}
			require.Equal(t, walReclaimReset, retry.outcome, "first hold %s: %s; retry: %s", res.writerSpent, res.reason, retry.reason)
			require.True(t, walLogIsReset(s.dbPath, path))
		})
	}
}

// An open reader keeps an override from resetting the log, in its short holds
// and in a writer turn, and keeps its snapshot. The reset follows once it ends.
func TestWALBulkPressureWaitsForAnOpenReader(t *testing.T) {
	for _, tc := range []struct {
		name               string
		behindCommit, turn bool
	}{
		{name: "reader_at_the_end_of_the_log"},
		{name: "reader_behind_a_commit", behindCommit: true},
		{name: "writer_turn", behindCommit: true, turn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setWriterTurn(t, 10*time.Second, 100*time.Millisecond)
			s, ckpt, cfg := busyBulkPressureFixture(t)
			setPressureWriterWait(t, 100*time.Millisecond)
			path := s.dbPath + "-wal"
			payload := func(q interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			}) (got string) {
				t.Helper()
				require.NoError(t, q.QueryRowContext(t.Context(), `SELECT payload FROM wal_churn WHERE id = 1`).Scan(&got))
				return got
			}
			reader, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			defer func() { _ = reader.Rollback() }()
			require.Equal(t, "in bulk window", payload(reader))
			latest := "in bulk window"
			if tc.behindCommit {
				latest = "after the reader"
				require.NoError(t, f2WritePayload(t.Context(), s, latest))
			}
			if tc.turn {
				s.walReclaim.starvation.since.Store(time.Now().Add(-walReclaimWriterTurnAfter).UnixNano())
			}

			res := s.reclaimWALOnce(cfg, ckpt, path)
			require.True(t, res.leaseOverride)
			require.Positive(t, res.writerHolds, "the attempt must get as far as the writer")
			require.NotEqual(t, walReclaimReset, res.outcome)
			require.False(t, walLogIsReset(s.dbPath, path))
			require.Equal(t, tc.turn, s.walReclaim.starvation.turn.Load() != 0)
			require.Equal(t, "in bulk window", payload(reader), "the reader lost its snapshot")
			require.Equal(t, latest, payload(s.db), "a new read sees the last commit")

			require.NoError(t, reader.Rollback())
			s.walReclaim.cycle.lastLeaseOverride.Store(0) // not what this case is about
			res = s.reclaimWALOnce(cfg, ckpt, path)
			require.Equal(t, walReclaimReset, res.outcome, res.reason)
			require.True(t, res.leaseOverride)
			require.True(t, walLogIsReset(s.dbPath, path))
			require.Equal(t, latest, payload(s.db))
		})
	}
}

// Checkout builds refused on the log's size wake the loop past its backoff, so
// attempts can follow each other at once. What bounds them is the writer time
// of the cheap refusals together, not of each one.
func TestCheapRefusalsShareOneHoldPerSpacing(t *testing.T) {
	s, _ := finalBackfillFixture(t)
	refusal := walReclaimResult{pressure: true, leaseOverride: true, outcome: walReclaimDeferred,
		writerHold: walReclaimPressureHold / 10, writerSpent: walReclaimPressureHold / 5}
	for range 2 { // the budget is back once the spacing was spent
		s.walReclaim.cycle.lastLeaseOverride.Store(0)
		for n := range 5 {
			require.True(t, s.leaseOverrideDue(time.Now()), "attempt %d", n)
			s.spendLeaseOverride(&refusal, time.Now().UnixNano())
		}
		require.False(t, s.leaseOverrideDue(time.Now()))
	}

	s.walReclaim.cycle.lastLeaseOverride.Store(0)
	refusal.writerSpent = walReclaimPressureHold
	s.spendLeaseOverride(&refusal, time.Now().UnixNano())
	require.False(t, s.leaseOverrideDue(time.Now()), "one attempt's holds add up too")
}

func TestCheapPressureRefusal(t *testing.T) {
	s, _ := finalBackfillFixture(t)
	short, long := walReclaimPressureHold/10, walReclaimPressureHold/2
	for _, tc := range []struct {
		name  string
		res   walReclaimResult
		cheap bool
	}{
		{"short_holds", walReclaimResult{pressure: true, outcome: walReclaimDeferred, writerHold: short, writerSpent: 2 * short}, true},
		{"long_hold", walReclaimResult{pressure: true, outcome: walReclaimDeferred, writerHold: long, writerSpent: long}, false},
		{"reset", walReclaimResult{pressure: true, outcome: walReclaimReset, writerHold: short}, false},
		{"closed_read_gate", walReclaimResult{pressure: true, outcome: walReclaimDeferred, writerHold: short, pauseClosed: true}, false},
		{"bulk_completion", walReclaimResult{bulkCompletion: true, outcome: walReclaimDeferred, writerHold: short}, false},
	} {
		require.Equal(t, tc.cheap, s.cheapPressureRefusal(&tc.res), tc.name)
	}
}

func TestWALBulkPressureLaneGoesIdleDuringCopy(t *testing.T) {
	s, ckpt, cfg := busyBulkPressureFixture(t)
	entered, release := stallReclaimCheckpointSync(t, ckpt)
	unpark := sync.OnceFunc(func() { close(release) })
	defer unpark()
	attempt := f2Async(t, func() walReclaimResult { return s.reclaimWALOnce(cfg, ckpt, s.dbPath+"-wal") })
	f2Wait(t, entered, "writer-free copy under the bulk lease")
	s.SetBuildLaneBusy(func() bool { return false })
	unpark()
	res := attempt()
	require.Equal(t, walReclaimReset, res.outcome, res.reason)
	require.True(t, res.pressure && res.leaseOverride && res.openGate)
	require.Zero(t, s.WALCopyStats().PressureLaneResets, "the lane was idle at reset")
	assertBulkPressureCooldown(t, s, ckpt, cfg)
}

// Edits land during the copy and then every 10 ms. An edit cuts off the first
// two resets; that must not spend the cooldown, so the next attempt may follow
// at once. The third reset gets one gap between edits, for as long as this disk
// needs: how fast it syncs must not decide the test.
func TestWALBulkPressureResetsDuringWriteStorm(t *testing.T) {
	s, ckpt, cfg := busyBulkPressureFixture(t)
	path := s.dbPath + "-wal"
	cfg.ceilingBytes += 128 << 10
	payloads := [2]string{strings.Repeat("a", 16<<10), strings.Repeat("b", 16<<10)}
	commits := 0
	write := func() {
		t.Helper()
		require.NoError(t, f2WritePayload(t.Context(), s, payloads[commits%2]))
		commits++
		require.Less(t, walFileSize(path), cfg.hardCapBytes)
	}
	for s.walReclaimPolicyBytes(path) < cfg.ceilingBytes {
		require.Less(t, commits, 32, "producer did not cross the ceiling")
		write()
	}

	var storm sync.Mutex // held by a commit, and by the reset that has its gap
	resets, gap := 0, false
	var spent time.Duration // by attempts since the spacing was last spent
	previous := walPressureResetHook
	walPressureResetHook = func(ctx context.Context) {
		if resets++; resets <= 2 {
			defer s.AnnounceWrite()()
			<-ctx.Done()
			return
		}
		gap = gap || storm.TryLock()
	}
	defer func() { walPressureResetHook = previous }()

	// Hold the writer-free sync until more commits land.
	entered, release := stallReclaimCheckpointSync(t, ckpt)
	unpark := sync.OnceFunc(func() { close(release) })
	defer unpark()
	reclaim := func() (chan struct{}, func() walReclaimResult) {
		done := make(chan struct{})
		return done, f2Async(t, func() walReclaimResult {
			defer close(done)
			return s.reclaimWALOnce(cfg, ckpt, path)
		})
	}
	done, attempt := reclaim()
	f2Wait(t, entered, "pressure copy during the storm")
	write()
	write()
	unpark()
	edits := time.NewTicker(10 * time.Millisecond)
	defer edits.Stop()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-done:
			res := attempt()
			if gap {
				gap = false
				storm.Unlock()
			}
			if res.outcome != walReclaimReset {
				spent += res.writerSpent
				if !s.leaseOverrideDue(time.Now()) {
					// On a busy machine an edit can take so long to end the attempt
					// that it spends the cooldown. Ones that ended early must not.
					cause := walReclaimInterruption(res.attempt.reclaimInterruption.Load())
					require.Contains(t, []walReclaimInterruption{walReclaimWriterParked, walReclaimWriteIntent}, cause, "no edit ended the attempt: %s", res.reason)
					require.GreaterOrEqual(t, spent, s.walPressureHold()/2, "the attempts spent the cooldown: %s", res.reason)
					t.Logf("edits ended the attempts after %s of writer time", spent)
					spent = 0
					s.walReclaim.cycle.lastLeaseOverride.Store(0)
				}
				write()
				done, attempt = reclaim()
				continue
			}
			require.Greater(t, resets, 2, "an edit cuts off the first two resets")
			require.True(t, res.laneAtStart && res.laneAtEnd)
			require.EqualValues(t, 1, s.WALCopyStats().PressureLaneResets)
			require.Zero(t, s.WALReclaimStats().CycleCeilingRuns)
			require.False(t, res.adaptiveUsed || res.pauseClosed)
			write()
			return
		case <-edits.C:
			if storm.TryLock() {
				write()
				storm.Unlock()
			}
		case <-deadline.C:
			t.Fatal("no pressure reset during the storm")
		}
	}
}

// A pinned bulk connection without an admitted lease override still refuses
// the writer step; it cannot borrow the new completion policy.
func TestWALBulkCompletionRequiresLeaseOverride(t *testing.T) {
	s, db := finalBackfillFixture(t)
	engaged, err := s.BeginGenerationBulkLoad(77)
	require.NoError(t, err)
	require.True(t, engaged)
	defer func() { require.NoError(t, s.EndGenerationBulkLoadFor(77)) }()
	res := &walReclaimResult{urgent: true}
	_, err = s.reclaimWALResetHold(context.Background(), walReclaimConfig{}, db, res, false, false)
	require.ErrorIs(t, err, errWALCheckpointDeferredBulk)
	require.False(t, res.bulkCompletion)
	require.True(t, s.writeMu.TryLock())
	s.writeMu.Unlock()
}

func TestWALBulkCompletionBoundsPinnedReaderAndParentCancellation(t *testing.T) {
	for _, kind := range []string{"pinned_reader", "parent_cancel", "ordinary"} {
		t.Run(kind, func(t *testing.T) {
			s, db := finalBackfillFixture(t)
			reader, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			defer func() { _ = reader.Rollback() }()
			var payload string
			require.NoError(t, reader.QueryRow(`SELECT payload FROM wal_churn WHERE id = 1`).Scan(&payload))
			s.writeMu.Lock()
			_, err = s.writerDB.Exec(`UPDATE wal_churn SET payload = 'pinned-tail' WHERE id = 1`)
			s.writeMu.Unlock()
			require.NoError(t, err)
			cfg := walReclaimConfig{thresholdBytes: 1, readerWait: 100 * time.Millisecond, truncateBudget: walReclaimTruncateBudget}
			res := &walReclaimResult{urgent: true, bulkCompletion: kind != "ordinary", leaseOverride: kind != "ordinary"}
			entered := make(chan struct{})
			var once sync.Once
			walCheckpointCallObserver = func(mode string, _ time.Time, _ time.Duration) {
				if mode == "PASSIVE" {
					once.Do(func() { close(entered) })
				}
			}
			defer func() { walCheckpointCallObserver = nil }()
			ctx, cancel := context.WithCancel(t.Context())
			if kind == "ordinary" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
			}
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- s.reclaimWALInLane(ctx, cfg, db, res) }()
			joined := false
			defer func() {
				cancel()
				_ = reader.Rollback()
				if !joined {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("pinned-reader attempt did not join")
					}
				}
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("attempt never reached checkpoint")
			}
			if kind == "parent_cancel" {
				cancel()
			}
			select {
			case err = <-done:
				joined = true
			case <-time.After(5 * time.Second):
				t.Fatal("pinned-reader attempt exceeded completion cap")
			}
			require.Error(t, err)
			require.False(t, res.openGate)
			require.False(t, res.pauseClosed)
			require.Zero(t, res.pause)
			require.False(t, s.readGate.closed.Load())
			require.Zero(t, s.WALReclaimStats().LastResortRuns)
			limit := walReclaimMaxWriterHold + testTimingSlack(100*time.Millisecond)
			if kind == "ordinary" {
				limit = walReclaimResetHold + testTimingSlack(100*time.Millisecond)
			}
			if kind == "parent_cancel" {
				limit = time.Second
			}
			require.Less(t, res.writerHold, limit)
			if kind == "pinned_reader" {
				require.Greater(t, res.writerHold, walReclaimResetHold, "bulk completion never waited for the pinned reader")
			}
			require.True(t, s.writeMu.TryLock(), "refused reset retained writer")
			s.writeMu.Unlock()
			require.NoError(t, reader.Rollback())
			require.NoError(t, s.db.QueryRow(`SELECT payload FROM wal_churn WHERE id = 1`).Scan(&payload))
			require.Equal(t, "pinned-tail", payload)
		})
	}
}

// The physical write gate may also be owned by maintenance. Witness the
// current callback's completion stack, rather than merely any holder.
func bulkCompletionHeldCaller() bool {
	var pcs [16]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".reclaimWALInLane") {
			return true
		}
		if !more {
			return false
		}
	}
}

// A bulk completion resets on the pinned bulk connection, whose busy_timeout
// is the writer's 5 s. SQLite's wait for a reader holding the log never
// checks the interrupt, so that timeout, not the hold's deadline, bounded the
// reset: a reader that left after the cap kept the writer until it left. The
// cap is lowered to 200 ms; the reader stays until the attempt returns, or
// 1 s at most.
func TestWALBulkCompletionResetHoldsTheWriterAtMostTheCap(t *testing.T) {
	s, db := finalBackfillFixture(t)
	const holdCap = 200 * time.Millisecond
	s.walLaneHoldOverride = holdCap
	engaged, err := s.BeginGenerationBulkLoad(77)
	require.NoError(t, err)
	require.True(t, engaged)
	defer func() { require.NoError(t, s.EndGenerationBulkLoadFor(77)) }()
	s.writeMu.Lock()
	tx, err := s.beginWriteContext(t.Context())
	if err == nil {
		if _, err = tx.Exec(`UPDATE wal_churn SET payload = 'bulk' WHERE id = 1`); err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	s.writeMu.Unlock()
	require.NoError(t, err)
	// Begun after the last commit, the reader holds a WAL read mark at the
	// log's end: the copy completes, and only the reset waits for it.
	reader, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = reader.Rollback() }()
	var payload string
	require.NoError(t, reader.QueryRow(`SELECT payload FROM wal_churn WHERE id = 1`).Scan(&payload))
	leave := time.AfterFunc(time.Second, func() { _ = reader.Rollback() })
	defer leave.Stop()
	cfg := walReclaimConfig{thresholdBytes: 1, readerWait: time.Second, truncateBudget: walReclaimTruncateBudget}
	res := &walReclaimResult{urgent: true, bulkCompletion: true, leaseOverride: true}
	err = s.reclaimWALInLane(t.Context(), cfg, db, res)
	leave.Stop()
	require.Error(t, err, "the reader outlived the hold: the reset is deferred")
	require.True(t, strings.HasPrefix(res.reason, "writer_hold_cap"), "the hold ran to its cap: %s", res.reason)
	require.Less(t, res.writerHold, holdCap+100*time.Millisecond)
	var busy int
	s.writeMu.Lock()
	err = s.bulkConn.QueryRowContext(t.Context(), `PRAGMA busy_timeout`).Scan(&busy)
	s.writeMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, sqliteBusyTimeoutMillis, busy, "the bulk connection's busy_timeout is restored")
}
