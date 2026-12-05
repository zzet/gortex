package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The bound cases run the reclaim loop at a 2 MiB threshold with a 4 MiB
// bound: walBoundCaseBytes. One churn write appends about 1 MiB of frames.
const (
	walBoundCaseThresholdMB = 2
	walBoundCaseMB          = 4
	walBoundCaseBytes       = walBoundCaseMB << 20
)

// openWALBoundStore opens an on-disk store whose reclaim loop (and with it
// the bound) runs at the case threshold and attempts only when woken, seeds
// the churn table and resets the log the seed wrote. The store closes at
// cleanup.
func openWALBoundStore(t *testing.T) (*Store, string) {
	t.Helper()
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", strconv.Itoa(walBoundCaseThresholdMB))
	if _, set := os.LookupEnv("GORTEX_SQLITE_WAL_BOUND_MB"); !set {
		t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", strconv.Itoa(walBoundCaseMB))
	}
	// No periodic attempts: every attempt is one the bound's wake asked for,
	// so a reset under the load is the bound's, not a lucky ordinary one.
	setWALReclaimCadence(t, time.Hour, 10*time.Millisecond, 50*time.Millisecond)
	s, path := openWALReclaimStore(t)
	t.Cleanup(func() { _ = s.Close() })
	seedWALChurnTable(t, s)
	require.NoError(t, s.CheckpointWAL())
	require.Less(t, s.retirementLogBytes(), int64(walBoundCaseBytes))
	return s, path
}

// boundChurnWrite is one background write of about 1 MiB of frames through
// the active writer (the pinned connection inside a bulk window). It returns
// the frames' bytes, measured under the gate so no other write is counted.
func boundChurnWrite(s *Store, k int) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	before := s.WALWriteMark()
	tx, err := s.beginWriteContext(context.Background())
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE wal_churn SET payload = randomblob(1024) WHERE id % 16 = ?`, k%16); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return WALWrittenBetween(before, s.WALWriteMark()).Bytes, nil
}

// walBoundLoad is the production load shape: writer goroutines committing
// back to back and readers running short overlapping read transactions, so
// some reader is in flight at every instant while each one is short.
type walBoundLoad struct {
	s       *Store
	walPath string

	peak, written, commits atomic.Int64

	stop     chan struct{}
	stopOnce sync.Once
	writers  sync.WaitGroup
	readers  sync.WaitGroup

	errMu sync.Mutex
	err   error
}

func newWALBoundLoad(s *Store, path string) *walBoundLoad {
	return &walBoundLoad{s: s, walPath: path + "-wal", stop: make(chan struct{})}
}

func (l *walBoundLoad) observe() {
	size := walFileSize(l.walPath)
	for {
		old := l.peak.Load()
		if size <= old || l.peak.CompareAndSwap(old, size) {
			return
		}
	}
}

func (l *walBoundLoad) fail(err error) {
	l.errMu.Lock()
	defer l.errMu.Unlock()
	if l.err == nil {
		l.err = err
	}
}

func (l *walBoundLoad) firstErr() error {
	l.errMu.Lock()
	defer l.errMu.Unlock()
	return l.err
}

func (l *walBoundLoad) stopped() bool {
	select {
	case <-l.stop:
		return true
	default:
		return false
	}
}

// startWriters runs n writers until target bytes of frames are written (0:
// until stopped), sampling the -wal file after every commit.
func (l *walBoundLoad) startWriters(n int, target int64, write func(k int) (int64, error)) {
	var next atomic.Int64
	for range n {
		l.writers.Add(1)
		go func() {
			defer l.writers.Done()
			for !l.stopped() && (target <= 0 || l.written.Load() < target) {
				bytes, err := write(int(next.Add(1)))
				if err != nil {
					l.fail(err)
					return
				}
				l.written.Add(bytes)
				l.commits.Add(1)
				l.observe()
			}
		}()
	}
}

func (l *walBoundLoad) startReaders(n int) {
	for r := range n {
		l.readers.Add(1)
		go func() {
			defer l.readers.Done()
			time.Sleep(time.Duration(r) * time.Millisecond)
			for !l.stopped() {
				tx, err := l.s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
				if err != nil {
					l.fail(err)
					return
				}
				var c int
				err = tx.QueryRow(`SELECT count(*) FROM wal_churn WHERE id % 97 = ?`, r).Scan(&c)
				time.Sleep(3 * time.Millisecond)
				_ = tx.Rollback()
				if err != nil {
					l.fail(err)
					return
				}
				l.observe()
			}
		}()
	}
}

// waitWriters waits for writers that run to a target.
func (l *walBoundLoad) waitWriters(t *testing.T, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() { l.writers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		l.finish()
		t.Fatalf("writers did not finish within %s: written=%d commits=%d", timeout, l.written.Load(), l.commits.Load())
	}
}

func (l *walBoundLoad) finish() {
	l.stopOnce.Do(func() { close(l.stop) })
	l.writers.Wait()
	l.readers.Wait()
}

// pinWAL opens a read transaction that keeps its snapshot of the log until
// the returned release.
func pinWAL(t *testing.T, s *Store) func() {
	t.Helper()
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(`SELECT count(*) FROM wal_churn`).Scan(&n))
	var once sync.Once
	release := func() { once.Do(func() { _ = tx.Rollback() }) }
	t.Cleanup(release)
	return release
}

func testGoroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	fields := strings.Fields(strings.TrimPrefix(string(buf[:n]), "goroutine "))
	id, _ := strconv.ParseUint(fields[0], 10, 64)
	return id
}

func TestWALBoundKeepsLogBoundedUnderContinuousBackgroundWrites(t *testing.T) {
	s, path := openWALBoundStore(t)
	load := newWALBoundLoad(s, path)
	defer load.finish()
	load.startReaders(4)
	target := int64(16 * walBoundCaseBytes)
	load.startWriters(2, target, func(k int) (int64, error) { return boundChurnWrite(s, k) })
	load.waitWriters(t, 2*time.Minute)
	load.finish()
	require.NoError(t, load.firstErr())

	got := walBoundProbe(s)
	t.Logf("written=%d commits=%d peak=%d bound=%d parks=%d resets=%d misses=%d",
		load.written.Load(), load.commits.Load(), load.peak.Load(), walBoundCaseBytes, got.parks, got.resets, got.misses)
	require.GreaterOrEqual(t, load.written.Load(), target)
	require.LessOrEqual(t, load.peak.Load(), int64(3*walBoundCaseBytes), "the -wal file must stay within three times the bound")
	require.Positive(t, got.resets, "the reclaim must reset the log for the waiting writers")
	require.Zero(t, got.misses)
}

func TestWALBoundResetsInsideCoordinatedBulkWindow(t *testing.T) {
	s, path := openWALBoundStore(t)
	require.True(t, s.BeginCoordinatedBulkLoad(), "the cold window must engage")
	ended := false
	defer func() {
		if !ended {
			_ = s.EndCoordinatedBulkLoad()
		}
	}()
	pinnedPragmas := func() [4]int64 {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		require.NotNil(t, s.bulkConn)
		var out [4]int64
		for i, name := range []string{"synchronous", "cache_size", "wal_autocheckpoint", "journal_size_limit"} {
			v, err := pragmaInt(context.Background(), s.bulkConn, name)
			require.NoError(t, err)
			out[i] = v
		}
		return out
	}
	before := pinnedPragmas()
	require.Zero(t, before[0], "the pinned connection runs synchronous=OFF")
	require.Zero(t, before[2], "the pinned connection runs wal_autocheckpoint=0")

	const batches, perNodes, perEdges = 12, 400, 800
	nodes, edges := bulkFixture(batches*perNodes, batches*perEdges)
	var batch atomic.Int64
	addBatch := func(i int) {
		s.AddBatch(nodes[i*perNodes:(i+1)*perNodes], edges[i*perEdges:(i+1)*perEdges])
	}
	load := newWALBoundLoad(s, path)
	defer load.finish()
	load.startReaders(4)
	target := int64(8 * walBoundCaseBytes)
	load.startWriters(2, target, func(k int) (int64, error) {
		if k%3 == 0 {
			if i := int(batch.Add(1)) - 1; i < batches {
				addBatch(i)
			}
		}
		return boundChurnWrite(s, k)
	})
	load.waitWriters(t, 2*time.Minute)
	load.finish()
	require.NoError(t, load.firstErr())
	for i := int(batch.Load()); i < batches; i++ {
		addBatch(i)
	}

	got := walBoundProbe(s)
	t.Logf("written=%d peak=%d bound=%d parks=%d resets=%d misses=%d", load.written.Load(), load.peak.Load(), walBoundCaseBytes, got.parks, got.resets, got.misses)
	require.Positive(t, got.resets, "the reclaim must reset inside the cold window")
	require.LessOrEqual(t, load.peak.Load(), int64(3*walBoundCaseBytes))
	require.Equal(t, before, pinnedPragmas(), "a bound reset leaves the pinned connection's settings as it found them")

	ended = true
	require.NoError(t, s.EndCoordinatedBulkLoad())
	plain, _ := openTempStore(t)
	plain.AddBatch(nodes, edges)
	require.Equal(t, plain.NodeCount(), s.NodeCount())
	require.Equal(t, plain.EdgeCount(), s.EdgeCount())
	have := indexNames(t, s.db)
	for _, idx := range bulkDroppableIndexes {
		require.True(t, have[idx.name], "dense index %s must exist after the window", idx.name)
	}
	integrityOK(t, s.db)
}

func TestWALBoundResetsInsideGenerationBulkWindow(t *testing.T) {
	s, path := openWALBoundStore(t)
	engaged, err := s.BeginGenerationBulkLoad(77)
	require.NoError(t, err)
	require.True(t, engaged, "the generation window must open")
	ended := false
	defer func() {
		if !ended {
			_ = s.EndGenerationBulkLoadFor(77)
		}
	}()
	load := newWALBoundLoad(s, path)
	defer load.finish()
	load.startReaders(4)
	target := int64(8 * walBoundCaseBytes)
	load.startWriters(2, target, func(k int) (int64, error) { return boundChurnWrite(s, k) })
	load.waitWriters(t, 2*time.Minute)
	load.finish()
	require.NoError(t, load.firstErr())

	got := walBoundProbe(s)
	st := s.WALReclaimStats()
	t.Logf("written=%d peak=%d bound=%d parks=%d resets=%d lease_overrides=%d", load.written.Load(), load.peak.Load(), walBoundCaseBytes, got.parks, got.resets, st.LeaseOverrides)
	require.Positive(t, got.resets, "the reclaim must reset inside the generation window")
	require.LessOrEqual(t, load.peak.Load(), int64(3*walBoundCaseBytes))
	require.Zero(t, st.LeaseOverrides, "a bound attempt is not the over-ceiling lease override")

	s.backgroundCheckpoint.mu.Lock()
	lease, bound := s.backgroundCheckpoint.generationLease, s.backgroundCheckpoint.boundGeneration
	s.backgroundCheckpoint.mu.Unlock()
	require.NotZero(t, lease, "the window keeps its checkpoint lease")
	require.Equal(t, int64(77), bound, "the lease stays bound to the window's generation")
	ended = true
	require.NoError(t, s.EndGenerationBulkLoadFor(77))
}

type boundCheckpointCall struct {
	mode        string
	start, end  time.Time
	goroutineID uint64
}

func TestWALBoundNeverParksAnAnnouncedEdit(t *testing.T) {
	var callsMu sync.Mutex
	var calls []boundCheckpointCall
	prevObserver := walCheckpointCallObserver
	walCheckpointCallObserver = func(mode string, start time.Time, took time.Duration) {
		id := testGoroutineID()
		callsMu.Lock()
		calls = append(calls, boundCheckpointCall{mode: mode, start: start, end: start.Add(took), goroutineID: id})
		callsMu.Unlock()
	}
	t.Cleanup(func() { walCheckpointCallObserver = prevObserver })
	setWALBoundTiming(t, time.Minute, time.Minute)
	s, path := openWALBoundStore(t)
	unpin := pinWAL(t, s) // keeps the log over the bound: no reset can happen

	load := newWALBoundLoad(s, path)
	defer load.finish()
	defer unpin() // first, so a failed case never leaves writers waiting on the pinned log
	load.startWriters(2, 0, func(k int) (int64, error) { return boundChurnWrite(s, k) })
	waitParked := func(want int32) {
		t.Helper()
		require.Eventually(t, func() bool { return walBoundProbe(s).waiting == want }, 20*time.Second, time.Millisecond,
			"both background writers must wait on the bound (waiting=%d)", walBoundProbe(s).waiting)
	}
	waitParked(2)
	waitCommits := func(n int64) {
		t.Helper()
		from := load.commits.Load()
		require.Eventually(t, func() bool { return load.commits.Load() >= from+n }, 20*time.Second, time.Millisecond)
	}

	// An interactive read releases them, and nobody waits while it runs.
	parks := walBoundProbe(s).parks
	endRead := s.AnnounceInteractiveRead()
	waitCommits(4)
	require.Equal(t, parks, walBoundProbe(s).parks, "no background writer waits during an interactive read")
	endRead()
	waitParked(2)

	// The edit: announced, then the gate.
	parks = walBoundProbe(s).parks
	edit := testGoroutineID()
	announced := time.Now()
	release := s.AnnounceWrite()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, s.writeMu.LockContext(ctx))
	heldFrom := time.Now()
	var autocheckpoint int64
	require.NoError(t, s.writerDB.QueryRow(`PRAGMA wal_autocheckpoint`).Scan(&autocheckpoint))
	_, err := s.writerDB.Exec(`UPDATE wal_churn SET payload = x'00' WHERE id = 1`)
	heldTo := time.Now()
	s.writeMu.Unlock()
	release()
	require.NoError(t, err)
	require.Zero(t, autocheckpoint, "the edit's commit never runs SQLite's commit-hook checkpoint")
	require.Equal(t, parks, walBoundProbe(s).parks, "the edit's lock must not wait on the bound")

	// The announcement released the waiting writers, and inside the edit
	// session that followed they do not wait again.
	waitCommits(4)
	require.Equal(t, parks, walBoundProbe(s).parks, "no background writer waits inside an edit session")
	load.finish()
	unpin()
	require.NoError(t, load.firstErr())

	callsMu.Lock()
	defer callsMu.Unlock()
	for _, c := range calls {
		if c.end.Before(announced) {
			continue // the case's own setup checkpoint, on this goroutine
		}
		require.NotEqual(t, edit, c.goroutineID, "no checkpoint runs on the edit's goroutine (%s)", c.mode)
		if c.mode == "PASSIVE" {
			continue
		}
		overlaps := c.start.Before(heldTo) && c.end.After(heldFrom)
		require.False(t, overlaps, "%s ran inside the edit's writer hold", c.mode)
	}
}

func TestWALBoundIsOffInsideAnEditSession(t *testing.T) {
	setWALBoundTiming(t, time.Minute, time.Minute)
	s, path := openWALBoundStore(t)
	var busy atomic.Bool
	s.SetBuildLaneBusy(busy.Load)
	unpin := pinWAL(t, s)

	load := newWALBoundLoad(s, path)
	defer load.finish()
	defer unpin() // first, so a failed case never leaves writers waiting on the pinned log
	load.startWriters(1, 0, func(k int) (int64, error) { return boundChurnWrite(s, k) })
	require.Eventually(t, func() bool { return walBoundProbe(s).waiting == 1 }, 20*time.Second, time.Millisecond,
		"outside an edit session the background writer waits on the bound")

	// An edit cycle holds the lane, then lets it go: the store is now in an
	// edit session for walCopyEditSession.
	busy.Store(true)
	require.Eventually(t, func() bool { return walBoundProbe(s).waiting == 0 }, 20*time.Second, time.Millisecond)
	busy.Store(false)
	require.True(t, s.walCopy.editing(time.Now()))

	parks := walBoundProbe(s).parks
	from := load.commits.Load()
	require.Eventually(t, func() bool { return load.commits.Load() >= from+4 }, 20*time.Second, time.Millisecond)
	require.GreaterOrEqual(t, s.retirementLogBytes(), int64(walBoundCaseBytes), "the log is still over the bound")
	got := walBoundProbe(s)
	require.Equal(t, parks, got.parks, "inside an edit session no background writer waits")
	require.False(t, got.boundAttempt, "inside an edit session the reclaim classifies as it did before the bound")
	load.finish()
	require.NoError(t, load.firstErr())
}

func TestWALBoundReleasesWritersWhenAReaderPinsTheLog(t *testing.T) {
	// A miss comes from the reclaim's blocker report (a bound attempt whose
	// wait for old readers ran out) or from the park cap (an attempt already
	// in flight when the writer parked); either releases the writer.
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_READER_WAIT_MS", "300")
	setWALBoundTiming(t, 1500*time.Millisecond, 2*time.Second)
	logs := captureReclaimLog(t)
	s, path := openWALBoundStore(t)
	unpin := pinWAL(t, s)

	load := newWALBoundLoad(s, path)
	defer load.finish()
	defer unpin() // first, so a failed case never leaves writers waiting on the pinned log
	load.startWriters(1, 0, func(k int) (int64, error) {
		bytes, err := boundChurnWrite(s, k)
		time.Sleep(25 * time.Millisecond) // a paced producer: the cool-down must not grow a huge log
		return bytes, err
	})
	require.Eventually(t, func() bool { return walBoundProbe(s).misses == 1 }, 20*time.Second, time.Millisecond,
		"a pinned log must end the episode as a miss")

	// The cool-down: the writer goes on without waiting.
	parks := walBoundProbe(s).parks
	from := load.commits.Load()
	require.Eventually(t, func() bool { return load.commits.Load() >= from+3 }, 4*time.Second, time.Millisecond)
	require.Equal(t, parks, walBoundProbe(s).parks, "nobody waits during the miss cool-down")

	// The reader ends; after the cool-down the writer waits again and the
	// log is reset for it.
	unpin()
	resets := s.WALReclaimStats().Resets
	require.Eventually(t, func() bool {
		return walBoundProbe(s).parks > parks && s.WALReclaimStats().Resets > resets
	}, 30*time.Second, 5*time.Millisecond, "waiting resumes after the cool-down")
	load.finish()
	require.NoError(t, load.firstErr())
	require.Equal(t, int64(1), walBoundProbe(s).misses)
	lines := strings.Count(logs.String(), "wal bound missed")
	require.Equal(t, 1, lines, "one line per missed episode")
}

func TestWALBoundKeepsOrdinaryPolicyAboveLastResort(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", "1")
	setWALBoundTiming(t, 3*time.Second, time.Minute)
	shortenWALReclaimLaneReaderWait(t, 200*time.Millisecond)
	s, ckpt := f2CheckpointFixture(t)
	s.stopCheckpointLoop()
	manualStop := make(chan struct{})
	s.stopCheckpoint = manualStop
	defer close(manualStop)

	const query = `SELECT payload FROM wal_churn WHERE id = 1`
	pin, snapshot := f2Reader(t, s, query)
	growWAL(t, s, 4)
	cfg := walReclaimConfig{
		thresholdBytes: 1 << 20, ceilingBytes: 2 << 20, hardCapBytes: 3 << 20,
		readerWait: 200 * time.Millisecond, truncateBudget: walReclaimTruncateBudget, drainDeadline: walReclaimTruncateBudget,
	}
	path := s.dbPath + "-wal"
	require.GreaterOrEqual(t, s.walReclaimPolicyBytes(path), walReclaimLastResortBytes(cfg))
	s.installWALBound(cfg)
	s.walReclaim.interactive.lastResortDef.Store(walReclaimInteractiveOverrideAfter)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	writer := f2Async(t, func() error { return f2WritePayload(ctx, s, "after bound miss") })
	require.Eventually(t, func() bool { return walBoundProbe(s).waiting == 1 }, time.Second, time.Millisecond)

	res := s.reclaimWALOnce(cfg, ckpt, path)
	require.True(t, res.bound)
	require.Contains(t, res.openGateReport, "reason=older_readers_outlasted_wait", "the mark must not end the primary reader wait")
	require.Equal(t, walReclaimDeferred, res.outcome, res.reason)
	require.Contains(t, res.reason, "older_readers_in_flight", "the in-lane pass must report the reader")
	require.False(t, res.lastResort || res.interactiveOverride || res.pauseClosed)
	require.Zero(t, s.WALReclaimStats().LastResortRuns)
	require.EqualValues(t, 1, walBoundProbe(s).misses, "the reader miss must release the parked writer")
	require.NoError(t, writer())

	var value string
	require.NoError(t, pin.QueryRow(query).Scan(&value))
	require.Equal(t, snapshot, value)
	require.NoError(t, s.db.QueryRow(query).Scan(&value))
	require.Equal(t, "after bound miss", value)
}

// An episode ends with its last writer, however that writer leaves (here its
// context): a writer that waits later starts a fresh episode with its own park
// cap, rather than inheriting an old one that has already run out.
func TestWALBoundStartsAFreshEpisodeAfterTheLastWriterLeaves(t *testing.T) {
	setWALBoundTiming(t, time.Second, time.Minute)
	s, _ := openWALBoundStore(t)
	unpin := pinWAL(t, s) // no reset can end either episode
	defer unpin()
	for k := 0; s.retirementLogBytes() < int64(walBoundCaseBytes); k++ {
		_, err := boundChurnWrite(s, k)
		require.NoError(t, err)
	}
	waitParked := func(want int32) {
		t.Helper()
		require.Eventually(t, func() bool { return walBoundProbe(s).waiting == want }, 20*time.Second, time.Millisecond)
	}
	// The first writer waits, then gives up through its context.
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		err := s.writeMu.LockContext(ctx)
		if err == nil {
			s.writeMu.Unlock()
		}
		first <- err
	}()
	waitParked(1)
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)
	waitParked(0)
	// Longer than the park cap after the first episode began.
	time.Sleep(1200 * time.Millisecond)

	second := make(chan error, 1)
	go func() {
		err := s.writeMu.LockContext(context.Background())
		if err == nil {
			s.writeMu.Unlock()
		}
		second <- err
	}()
	waitParked(1)
	time.Sleep(200 * time.Millisecond)
	got := walBoundProbe(s)
	require.Zero(t, got.misses, "the second writer's episode is new: its park cap has not run out")
	require.Equal(t, int32(1), got.waiting)
	require.NoError(t, <-second) // its own cap releases it
	require.Equal(t, int64(1), walBoundProbe(s).misses)
}

func TestWALBoundWakeDoesNotOpenTheReclaimRequestWindow(t *testing.T) {
	s, path := openWALBoundStore(t)
	requestedBefore := s.walReclaimRequestedAt.Load()
	load := newWALBoundLoad(s, path)
	defer load.finish()
	load.startReaders(2)
	load.startWriters(2, int64(4*walBoundCaseBytes), func(k int) (int64, error) { return boundChurnWrite(s, k) })
	load.waitWriters(t, 2*time.Minute)
	load.finish()
	require.NoError(t, load.firstErr())
	got := walBoundProbe(s)
	require.Positive(t, got.parks)
	require.Positive(t, s.WALReclaimStats().Resets)
	require.Equal(t, requestedBefore, s.walReclaimRequestedAt.Load(), "the bound's wake is not a reclaim request")
	require.False(t, s.walReclaimRequestPending(time.Now()))
}

type boundResetObservation struct {
	mxFrame, nBackfill uint32
	pinned             bool
}

func TestWALBoundCopiesOnlyOnTheCheckpointConnection(t *testing.T) {
	var obsMu sync.Mutex
	var observed []boundResetObservation
	var target atomic.Pointer[Store]
	prevObserver := walResetCheckpointConnObserver
	walResetCheckpointConnObserver = func(_ context.Context, conn *sql.Conn) {
		s := target.Load()
		if s == nil {
			return
		}
		// The caller holds writeMu, which guards bulkConn.
		snap, ok := readWALIndexSnapshot(s.dbPath)
		if !ok {
			return
		}
		obsMu.Lock()
		observed = append(observed, boundResetObservation{mxFrame: snap.MxFrame, nBackfill: snap.NBackfill, pinned: conn == s.bulkConn})
		obsMu.Unlock()
	}
	t.Cleanup(func() { walResetCheckpointConnObserver = prevObserver })
	s, path := openWALBoundStore(t)
	require.True(t, s.BeginCoordinatedBulkLoad())
	defer func() { _ = s.EndCoordinatedBulkLoad() }()
	target.Store(s)

	load := newWALBoundLoad(s, path)
	defer load.finish()
	load.startReaders(4)
	load.startWriters(2, int64(6*walBoundCaseBytes), func(k int) (int64, error) { return boundChurnWrite(s, k) })
	load.waitWriters(t, 2*time.Minute)
	load.finish()
	target.Store(nil)
	require.NoError(t, load.firstErr())

	obsMu.Lock()
	defer obsMu.Unlock()
	require.NotEmpty(t, observed, "a bound reset must run inside the cold window")
	for _, o := range observed {
		require.True(t, o.pinned, "the reset runs on the window's pinned connection")
		require.Equal(t, o.mxFrame, o.nBackfill, "the checkpoint connection backfilled every frame before the writer-connection statement")
	}
}

// slowBoundCopyQueryer delays the return of a writer-credit copy (the PASSIVE
// a reset hold runs while it holds the writer).
type slowBoundCopyQueryer struct {
	walCheckpointQueryer
	delay  time.Duration
	copies *atomic.Int64
}

func (q slowBoundCopyQueryer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	row := q.walCheckpointQueryer.QueryRowContext(ctx, query, args...)
	q.copies.Add(1)
	time.Sleep(q.delay)
	return row
}

// A reset hold gives its copy half the hold as writer credit. A copy that
// outlives it hands the writer back and takes it again for the reset; inside
// a cold window that second acquisition must accept the pinned connection for
// a bound attempt too, or the window's writers wait out their cap.
func TestWALBoundResetsWhenTheHeldCopyOutlivesItsCredit(t *testing.T) {
	var copies atomic.Int64
	prevObserver := walReclaimCreditPassiveQueryerObserver
	walReclaimCreditPassiveQueryerObserver = func(_ context.Context, _ *Store, db *sql.DB) (walCheckpointQueryer, func()) {
		return slowBoundCopyQueryer{walCheckpointQueryer: db, delay: 3 * walReclaimResetHold / 2, copies: &copies}, nil
	}
	t.Cleanup(func() { walReclaimCreditPassiveQueryerObserver = prevObserver })
	setWALBoundTiming(t, 5*time.Second, time.Minute)
	s, path := openWALBoundStore(t)
	require.True(t, s.BeginCoordinatedBulkLoad())
	defer func() { _ = s.EndCoordinatedBulkLoad() }()

	load := newWALBoundLoad(s, path)
	defer load.finish()
	load.startWriters(2, int64(4*walBoundCaseBytes), func(k int) (int64, error) { return boundChurnWrite(s, k) })
	load.waitWriters(t, 2*time.Minute)
	load.finish()
	require.NoError(t, load.firstErr())
	got := walBoundProbe(s)
	t.Logf("copies=%d parks=%d resets=%d misses=%d peak=%d", copies.Load(), got.parks, got.resets, got.misses, load.peak.Load())
	require.Positive(t, copies.Load(), "the reset holds ran their writer-credit copy")
	require.Positive(t, got.resets, "a bound attempt must reset inside the cold window after a slow held copy")
	require.Zero(t, got.misses)
	require.LessOrEqual(t, load.peak.Load(), int64(3*walBoundCaseBytes))
}

// With the reclaim's default reader wait the park cap ends the episode first;
// its line still names the reader that kept the log from resetting.
func TestWALBoundParkCapMissNamesTheOldestReader(t *testing.T) {
	setWALBoundTiming(t, 500*time.Millisecond, time.Minute)
	logs := captureReclaimLog(t)
	s, _ := openWALBoundStore(t)
	unpin := pinWAL(t, s)
	defer unpin()
	for k := 0; s.retirementLogBytes() < int64(walBoundCaseBytes); k++ {
		_, err := boundChurnWrite(s, k)
		require.NoError(t, err)
	}
	_, err := boundChurnWrite(s, 0) // waits, then misses
	require.NoError(t, err)
	require.Equal(t, int64(1), walBoundProbe(s).misses)
	line := ""
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "wal bound missed") {
			line = l
		}
	}
	require.Contains(t, line, `blocker="SELECT count(*) FROM wal_churn (age `, "the miss names the pinning reader: %s", line)
}

// An edit that cuts a bound attempt short releases the waiting writers
// itself; the attempt's reader report afterwards is no miss.
func TestWALBoundEditCutAttemptIsNotAMiss(t *testing.T) {
	s, _ := openWALBoundStore(t)
	b := &s.walBound
	ep := b.join(time.Now()) // a writer waiting on the bound
	require.NotNil(t, ep)
	defer b.leave(ep)
	release := s.AnnounceWrite()
	defer release()
	s.noteWALBoundAttempt(walReclaimResult{bound: true, outcome: walReclaimDeferred, hasBlocker: true,
		blocker: activeReader{Label: "SELECT 1", Age: time.Second}})
	require.Zero(t, b.misses.Load(), "an attempt an edit cut short is not a reader miss")
	require.Zero(t, b.cooldown.Load(), "and starts no cool-down")
}

// A malformed override keeps the default bound and says so once.
func TestWALBoundWarnsOnceOnAMalformedOverride(t *testing.T) {
	prev := walBoundEnvWarned.Load()
	walBoundEnvWarned.Store(false)
	t.Cleanup(func() { walBoundEnvWarned.Store(prev) })
	logs := captureReclaimLog(t)
	cfg := walReclaimConfig{thresholdBytes: 2 << 20, ceilingBytes: 1 << 30}
	for _, raw := range []string{"lots", "-5"} {
		t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", raw)
		require.Equal(t, walBoundFactor*cfg.thresholdBytes, resolveWALBoundBytes(cfg), raw)
	}
	require.Equal(t, 1, strings.Count(logs.String(), "GORTEX_SQLITE_WAL_BOUND_MB="), "one warning per process")
	require.Contains(t, logs.String(), `GORTEX_SQLITE_WAL_BOUND_MB="lots"`)
}

func TestWALBoundKillSwitch(t *testing.T) {
	cases := []struct {
		env  string
		want int64
	}{
		{"", walBoundCaseBytes},
		{"default", walBoundFactor * walBoundCaseThresholdMB << 20},
		{"6", 6 << 20},
		{"1", walBoundCaseThresholdMB << 20}, // clamped up to the threshold
		{"999999", 1 << 30},                  // clamped down to the ceiling
		{"0", 0},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("bound_mb=%q", tc.env), func(t *testing.T) {
			switch tc.env {
			case "":
			case "default":
				// Empty reads as unset: the bound nothing overrides.
				t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", "")
			default:
				t.Setenv("GORTEX_SQLITE_WAL_BOUND_MB", tc.env)
			}
			s, path := openWALBoundStore(t)
			got := walBoundProbe(s)
			require.Equal(t, tc.want, got.bytes)
			require.Equal(t, tc.want > 0, got.hookInstalled)
			if tc.want != 0 {
				return
			}
			load := newWALBoundLoad(s, path)
			defer load.finish()
			load.startReaders(4)
			load.startWriters(2, int64(8*walBoundCaseBytes), func(k int) (int64, error) { return boundChurnWrite(s, k) })
			load.waitWriters(t, 2*time.Minute)
			load.finish()
			require.NoError(t, load.firstErr())
			require.Zero(t, walBoundProbe(s).parks, "with the bound off nobody waits")
		})
	}
}

func TestWALBoundAdmissionDoesNoIOForEdits(t *testing.T) {
	s, _ := openWALBoundStore(t)
	lockOnce := func() {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := s.writeMu.LockContext(context.Background()); err == nil {
				s.writeMu.Unlock()
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the gate acquisition did not return")
		}
	}
	reads := walBoundProbe(s).logReads
	lockOnce()
	require.Equal(t, reads+1, walBoundProbe(s).logReads, "a background acquisition reads the log position once")

	release := s.AnnounceWrite()
	reads = walBoundProbe(s).logReads
	lockOnce()
	require.Equal(t, reads, walBoundProbe(s).logReads, "an announced write reads nothing")
	release()

	// The announcement started an edit session.
	require.True(t, s.walCopy.editing(time.Now()))
	lockOnce()
	require.Equal(t, reads, walBoundProbe(s).logReads, "inside an edit session the hook reads nothing")

	// An interactive read on its own (no edit session).
	s.walCopy.lastBusy.Store(0)
	endRead := s.AnnounceInteractiveRead()
	lockOnce()
	require.Equal(t, reads, walBoundProbe(s).logReads, "an interactive read reads nothing")
	endRead()
	lockOnce()
	require.Equal(t, reads+1, walBoundProbe(s).logReads)
}

// BenchmarkWriteGateLockUncontended is one uncontended acquisition of the
// write gate on an on-disk store with the reclaim loop (and the bound) on:
// an edit's (announced) and a background writer's.
func BenchmarkWriteGateLockUncontended(b *testing.B) {
	b.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", strconv.Itoa(walBoundCaseThresholdMB))
	for _, announced := range []bool{true, false} {
		b.Run(fmt.Sprintf("announced=%t", announced), func(b *testing.B) {
			s, err := openPristine(b, b.TempDir()+"/bench.sqlite")
			require.NoError(b, err)
			defer func() { _ = s.Close() }()
			if announced {
				release := s.AnnounceWrite()
				defer release()
			}
			b.ResetTimer()
			for range b.N {
				if err := s.writeMu.LockContext(context.Background()); err != nil {
					b.Fatal(err)
				}
				s.writeMu.Unlock()
			}
		})
	}
}
