package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// seedPaddedFiles writes files × perFile nodes carrying ~2 KiB of meta each,
// in one transaction.
func seedPaddedFiles(t *testing.T, s *Store, prefix string, files, perFile int) {
	t.Helper()
	pad := strings.Repeat("x", 2048)
	nodes := make([]*graph.Node, 0, files*perFile)
	for f := 0; f < files; f++ {
		path := fmt.Sprintf("%s/f%03d.go", prefix, f)
		for n := 0; n < perFile; n++ {
			nodes = append(nodes, &graph.Node{
				ID:       fmt.Sprintf("%s::N%d", path, n),
				Kind:     graph.KindFunction,
				Name:     fmt.Sprintf("N%d", n),
				FilePath: path,
				Meta:     map[string]any{"pad": pad},
			})
		}
	}
	if err := s.AddBatchChecked(nodes, nil); err != nil {
		t.Fatalf("seed %s: %v", prefix, err)
	}
}

// writeLegacyAutoVacuumNoneFile creates a raw SQLite file whose page 1 says
// auto_vacuum=NONE, with the given user_version.
func writeLegacyAutoVacuumNoneFile(t *testing.T, path string, userVersion int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`PRAGMA auto_vacuum = 0`,
		`CREATE TABLE legacy_marker(a INTEGER)`,
		fmt.Sprintf(`PRAGMA user_version = %d`, userVersion),
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var mode int
	if err := db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil || mode != 0 {
		t.Fatalf("legacy fixture auto_vacuum = %d (err %v), want 0", mode, err)
	}
}

// downgradeToAutoVacuumNone rewrites a closed store file with auto_vacuum=NONE,
// the page-1 state of every store created before this change.
func downgradeToAutoVacuumNone(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{`PRAGMA auto_vacuum = 0`, `VACUUM`, `PRAGMA wal_checkpoint(TRUNCATE)`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var mode int
	if err := db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil || mode != 0 {
		t.Fatalf("downgraded auto_vacuum = %d (err %v), want 0", mode, err)
	}
}

func TestFreshAndRebuiltStoresEnableIncrementalAutoVacuum(t *testing.T) {
	dir := t.TempDir()

	t.Run("fresh Open", func(t *testing.T) {
		s, err := Open(filepath.Join(dir, "fresh.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if got := s.AutoVacuumMode(); got != autoVacuumIncremental {
			t.Fatalf("fresh store auto_vacuum = %d, want %d", got, autoVacuumIncremental)
		}
	})

	t.Run("fresh openWith", func(t *testing.T) {
		s, err := openWith(filepath.Join(dir, "openwith.sqlite"), 1, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if got := s.AutoVacuumMode(); got != autoVacuumIncremental {
			t.Fatalf("openWith store auto_vacuum = %d, want %d", got, autoVacuumIncremental)
		}
	})

	t.Run("rebuilt legacy file", func(t *testing.T) {
		path := filepath.Join(dir, "rebuild.sqlite")
		writeLegacyAutoVacuumNoneFile(t, path, 2)
		s, err := Open(path, WithRebuild())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if !s.NeedsRebuild() {
			t.Fatal("a user_version=2 store must take the wipe-and-rebuild branch")
		}
		if got := s.AutoVacuumMode(); got != autoVacuumIncremental {
			t.Fatalf("rebuilt store auto_vacuum = %d, want %d", got, autoVacuumIncremental)
		}
	})

	t.Run("memory", func(t *testing.T) {
		s, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if got := s.AutoVacuumMode(); got != 0 {
			t.Fatalf(":memory: auto_vacuum = %d, want 0", got)
		}
	})

	t.Run("legacy current-version reopen", func(t *testing.T) {
		path := filepath.Join(dir, "legacy.sqlite")
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		downgradeToAutoVacuumNone(t, path)
		s, err = Open(path)
		if err != nil {
			t.Fatalf("reopening a legacy auto_vacuum=NONE store: %v", err)
		}
		defer s.Close()
		if got := s.AutoVacuumMode(); got != 0 {
			t.Fatalf("legacy reopen auto_vacuum = %d, want 0 (the DSN pragma must not convert an existing file)", got)
		}
	})
}

func TestCompactUpgradesLegacyAutoVacuumNoneToIncremental(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	downgradeToAutoVacuumNone(t, path)

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.AutoVacuumMode(); got != 0 {
		_ = s.Close()
		t.Fatalf("legacy auto_vacuum = %d, want 0", got)
	}
	ctx := context.Background()
	if err := s.CompactContext(ctx); err != nil {
		_ = s.Close()
		t.Fatalf("CompactContext: %v", err)
	}
	if got := s.AutoVacuumMode(); got != autoVacuumIncremental {
		_ = s.Close()
		t.Fatalf("auto_vacuum after VACUUM = %d, want %d without reopening", got, autoVacuumIncremental)
	}

	// The open handle's writer must slice immediately: its page-1 header was
	// refreshed under the write gate.
	seedPaddedFiles(t, s, "p", 20, 50)
	if err := s.CheckpointWAL(); err != nil {
		t.Fatal(err)
	}
	for f := 1; f < 20; f++ {
		s.EvictFile(fmt.Sprintf("p/f%03d.go", f))
	}
	if err := s.CheckpointWAL(); err != nil {
		t.Fatal(err)
	}
	reclaimed, _, err := s.IncrementalVacuumSliceContext(ctx, 0)
	if err != nil {
		_ = s.Close()
		t.Fatalf("slice after upgrade: %v", err)
	}
	if reclaimed <= 0 {
		_ = s.Close()
		t.Fatalf("slice after upgrade reclaimed %d bytes, want > 0", reclaimed)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.AutoVacuumMode(); got != autoVacuumIncremental {
		t.Fatalf("auto_vacuum after reopen = %d, want %d", got, autoVacuumIncremental)
	}
}

func TestIncrementalVacuumShrinksFileInPlaceAndPreservesData(t *testing.T) {
	// Default mmap, so the Windows mapped-view case is exercised even when
	// the host shell disables it.
	t.Setenv("GORTEX_SQLITE_MMAP_MB", "")
	path := filepath.Join(t.TempDir(), "shrink.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()

	const files, perFile = 60, 50
	seedPaddedFiles(t, s, "p", files, perFile)
	if err := s.CheckpointWAL(); err != nil {
		t.Fatal(err)
	}
	// Map the file on both pools and keep an idle checkpoint connection
	// open, as the passive checkpointer and the reclaim do in production.
	if got := s.NodeCount(); got != files*perFile {
		t.Fatalf("seeded %d nodes, want %d", got, files*perFile)
	}
	ckpt, err := openWALReclaimCheckpointDB(s.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ckpt.Close() })
	_, _ = checkpointWALOnceOn(ctx, ckpt, "PASSIVE")

	for f := 1; f < files; f++ {
		s.EvictFile(fmt.Sprintf("p/f%03d.go", f))
	}
	if err := s.CheckpointWAL(); err != nil {
		t.Fatal(err)
	}
	freeBefore, totalBefore := s.CompactStats()
	if freeBefore*2 < totalBefore {
		t.Fatalf("fixture freelist too small: free=%d total=%d", freeBefore, totalBefore)
	}
	physicalBefore := fileSize(t, path)

	lastTotal := totalBefore
	slices := 0
	for {
		reclaimed, remaining, err := s.IncrementalVacuumSliceContext(ctx, 256)
		if err != nil {
			t.Fatalf("slice %d: %v", slices, err)
		}
		slices++
		_, total := s.CompactStats()
		if total > lastTotal {
			t.Fatalf("slice %d grew the file: %d -> %d", slices, lastTotal, total)
		}
		lastTotal = total
		if reclaimed == 0 || remaining == 0 {
			break
		}
		if slices > 1000 {
			t.Fatal("slices never converged")
		}
	}
	physicalSliced := fileSize(t, path)
	if err := s.TruncateReclaimedFileContext(ctx); err != nil {
		t.Fatalf("TruncateReclaimedFileContext: %v", err)
	}
	t.Logf("physical size after slices=%d after truncation=%d", physicalSliced, fileSize(t, path))
	freeAfter, totalAfter := s.CompactStats()
	if totalAfter >= totalBefore/2 {
		t.Fatalf("logical size did not shrink: before=%d after=%d", totalBefore, totalAfter)
	}
	if freeAfter > totalBefore/10 {
		t.Fatalf("freelist left after slices: %d", freeAfter)
	}
	physicalAfter := fileSize(t, path)
	if physicalAfter >= physicalBefore/2 || physicalAfter > totalAfter {
		t.Fatalf("physical file did not shrink in place: before=%d after=%d logical=%d", physicalBefore, physicalAfter, totalAfter)
	}
	t.Logf("slices=%d physical %d -> %d logical %d -> %d", slices, physicalBefore, physicalAfter, totalBefore, totalAfter)

	if got := s.NodeCount(); got != perFile {
		t.Fatalf("surviving nodes = %d, want %d", got, perFile)
	}
	if n := s.GetNode("p/f000.go::N0"); n == nil || n.Meta["pad"] != strings.Repeat("x", 2048) {
		t.Fatal("kept row did not survive incremental vacuum intact")
	}
	if s.GetNode("p/f001.go::N0") != nil {
		t.Fatal("evicted row came back")
	}
	for _, pool := range s.readerPools() {
		stats := pool.Stats()
		if stats.MaxOpenConnections <= 0 {
			t.Fatalf("reader pool lost its limit: %+v", stats)
		}
	}
	s.AddNode(&graph.Node{ID: "p/new.go::After", Kind: graph.KindFunction, Name: "After", FilePath: "p/new.go"})
	if s.GetNode("p/new.go::After") == nil {
		t.Fatal("store not writable after reclamation")
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// openReclaimableStore opens a store with a freelist ready for slices.
func openReclaimableStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "reclaim.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	seedPaddedFiles(t, s, "p", 20, 50)
	for f := 1; f < 20; f++ {
		s.EvictFile(fmt.Sprintf("p/f%03d.go", f))
	}
	if err := s.CheckpointWAL(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestIncrementalVacuumYieldsToBulkBuildEditAndPriorityMaintenance(t *testing.T) {
	shortenMaintenanceBudget(t, 200*time.Millisecond)
	ctx := context.Background()

	t.Run("bulk window", func(t *testing.T) {
		s := openReclaimableStore(t)
		s.bulkWindowOpen.Store(true)
		defer s.bulkWindowOpen.Store(false)
		if _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("slice in a bulk window: %v, want ErrMaintenanceBusy", err)
		}
	})

	t.Run("payload build", func(t *testing.T) {
		s := openReclaimableStore(t)
		s.payloadBuildFlights.Store(int64(42), struct{}{})
		defer s.payloadBuildFlights.Delete(int64(42))
		start := time.Now()
		if _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("slice during a payload build: %v, want ErrMaintenanceBusy", err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("deferral took %s", took)
		}
	})

	t.Run("edit cycle", func(t *testing.T) {
		s := openReclaimableStore(t)
		s.SetBuildLaneBusy(func() bool { return true })
		defer s.SetBuildLaneBusy(nil)
		if _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("slice during an edit cycle: %v, want ErrMaintenanceBusy", err)
		}
	})

	t.Run("announced write", func(t *testing.T) {
		s := openReclaimableStore(t)
		release := s.AnnounceWrite()
		defer release()
		if _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("slice with a write announced: %v, want ErrMaintenanceBusy", err)
		}
	})

	t.Run("priority preemption while waiting for the writer", func(t *testing.T) {
		s := openReclaimableStore(t)
		s.writeMu.Lock()
		locked := true
		defer func() {
			if locked {
				s.writeMu.Unlock()
			}
		}()
		done := make(chan error, 1)
		go func() {
			_, _, err := s.IncrementalVacuumSliceContext(ctx, 0)
			done <- err
		}()
		waitForReclaim(t, func() bool { return s.writeMu.reclaimWaiters.Load() == 1 })
		if got := s.writeMu.waiting(); got != 0 {
			t.Fatalf("slice counted as a foreground writer: waiters=%d", got)
		}
		if s.writeWanted() {
			t.Fatal("a parked slice must not read as writer demand")
		}
		preemptionsBefore := s.maintenancePreemptions.Load()
		start := time.Now()
		release := s.beginPriorityMaintenance()
		select {
		case err := <-done:
			if !errors.Is(err, ErrMaintenanceBusy) {
				t.Fatalf("preempted slice: %v, want ErrMaintenanceBusy", err)
			}
		case <-time.After(walReclaimWriterWait / 2):
			t.Fatal("priority job did not pre-empt the slice promptly")
		}
		release()
		if took := time.Since(start); took >= walReclaimWriterWait/2 {
			t.Fatalf("preemption took %s", took)
		}
		if got := s.maintenancePreemptions.Load() - preemptionsBefore; got != 1 {
			t.Fatalf("preemptions = %d, want 1", got)
		}
		s.writeMu.Unlock()
		locked = false
	})

	t.Run("concurrent passes and per-handle accounting", func(t *testing.T) {
		s := openReclaimableStore(t)
		vacuumPreempted, statsPreempted := false, false
		inFn := make(chan struct{})
		vacuumDone := make(chan error, 1)
		go func() {
			vacuumDone <- s.runMaintenanceTracked(ctx, maintenanceIncrementalVacuum, false, &vacuumPreempted, func(runCtx context.Context) error {
				close(inFn)
				<-runCtx.Done()
				return runCtx.Err()
			})
		}()
		<-inFn
		statsDone := make(chan error, 1)
		go func() {
			statsDone <- s.runMaintenanceTracked(ctx, maintenancePlannerStats, false, &statsPreempted, func(context.Context) error { return nil })
		}()
		waitForReclaim(t, func() bool {
			s.maintenanceSched.Lock()
			defer s.maintenanceSched.Unlock()
			return len(s.maintenancePassesActive) == 2
		})
		release := s.beginPriorityMaintenance()
		for name, ch := range map[string]chan error{"vacuum": vacuumDone, "stats": statsDone} {
			select {
			case err := <-ch:
				if !errors.Is(err, ErrMaintenanceBusy) {
					t.Fatalf("%s pass: %v, want ErrMaintenanceBusy", name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s pass was not pre-empted", name)
			}
		}
		release()
		if !vacuumPreempted || !statsPreempted {
			t.Fatalf("preempted flags vacuum=%v stats=%v, want both", vacuumPreempted, statsPreempted)
		}

		// Pre-empting an incremental-vacuum pass alone must not make a
		// statistics pass that ran to completion report a pre-emption.
		vacuumPreempted, statsPreempted = false, false
		inFn = make(chan struct{})
		go func() {
			vacuumDone <- s.runMaintenanceTracked(ctx, maintenanceIncrementalVacuum, false, &vacuumPreempted, func(runCtx context.Context) error {
				close(inFn)
				<-runCtx.Done()
				return runCtx.Err()
			})
		}()
		<-inFn
		release = s.beginPriorityMaintenance()
		if err := <-vacuumDone; !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("vacuum pass: %v", err)
		}
		release()
		if err := s.runMaintenanceTracked(ctx, maintenancePlannerStats, false, &statsPreempted, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("stats pass: %v", err)
		}
		if !vacuumPreempted || statsPreempted {
			t.Fatalf("preempted flags vacuum=%v stats=%v, want true/false", vacuumPreempted, statsPreempted)
		}
	})
}

func waitForReclaim(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

// growWALPast appends committed frames until the -wal file exceeds bytes.
func growWALPast(t *testing.T, s *Store, bytes int64, prefix string) {
	t.Helper()
	for i := 0; walFileSize(s.dbPath+"-wal") <= bytes; i++ {
		seedPaddedFiles(t, s, fmt.Sprintf("%s%d", prefix, i), 2, 50)
		if i > 500 {
			t.Fatalf("wal never exceeded %d bytes", bytes)
		}
	}
}

func TestIncrementalVacuumDefersWhenWALExceedsBudgetUnderPinnedReader(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	t.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "0")
	previousBudget := incrementalVacuumWALBudgetBytes
	incrementalVacuumWALBudgetBytes = 512 << 10
	t.Cleanup(func() { incrementalVacuumWALBudgetBytes = previousBudget })
	s := openReclaimableStore(t)
	ctx := context.Background()

	reader, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ExecContext(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := reader.QueryRowContext(ctx, `SELECT count(*) FROM nodes`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	growWALPast(t, s, 2*incrementalVacuumWALBudgetBytes, "w")
	walBefore := walFileSize(s.dbPath + "-wal")

	if _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); !errors.Is(err, ErrMaintenanceBusy) {
		t.Fatalf("slice under a pinned reader: %v, want ErrMaintenanceBusy", err)
	}
	if walAfter := walFileSize(s.dbPath + "-wal"); walAfter > walBefore {
		t.Fatalf("deferred slice grew the WAL: %d -> %d", walBefore, walAfter)
	}

	if _, err := reader.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	// The slice resets the log first and then runs (its own moved pages go
	// to the fresh log, so the log size afterwards proves nothing).
	reclaimed, _, err := s.IncrementalVacuumSliceContext(ctx, 0)
	if err != nil {
		t.Fatalf("slice after the reader left: %v (the WAL must be reset, not deferred forever)", err)
	}
	if reclaimed <= 0 {
		t.Fatalf("slice after the WAL reset reclaimed %d bytes, want > 0", reclaimed)
	}
}

func TestIncrementalVacuumHandlesLargeWALInPlaceShrinkThreshold(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	t.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "0")
	previousShrink, previousBudget := walShrinkInPlaceBytes, incrementalVacuumWALBudgetBytes
	walShrinkInPlaceBytes, incrementalVacuumWALBudgetBytes = 2<<20, 512<<10
	t.Cleanup(func() {
		walShrinkInPlaceBytes, incrementalVacuumWALBudgetBytes = previousShrink, previousBudget
	})
	ctx := context.Background()

	t.Run("reclaim running", func(t *testing.T) {
		s := openReclaimableStore(t)
		wake := make(chan struct{}, 1)
		s.walReclaimWake.Store(&wake)
		t.Cleanup(func() { s.walReclaimWake.Store(nil) })
		growWALPast(t, s, walShrinkInPlaceBytes, "a")

		if _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("first slice: %v, want ErrMaintenanceBusy", err)
		}
		if got := s.WALReclaimStats().ShrinkInPlaceResets; got != 1 {
			t.Fatalf("ShrinkInPlaceResets = %d, want 1", got)
		}
		if !s.walShrinkPending.Load() {
			t.Fatal("in-place reset must leave the shrink pending")
		}
		select {
		case <-wake:
		default:
			t.Fatal("the reclaim was not woken for the pending shrink")
		}
		if _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("second slice: %v, want ErrMaintenanceBusy", err)
		}
		if got := s.WALReclaimStats().ShrinkInPlaceResets; got != 1 {
			t.Fatalf("redundant in-place reset: ShrinkInPlaceResets = %d", got)
		}
	})

	t.Run("reclaim disabled", func(t *testing.T) {
		s := openReclaimableStore(t)
		if s.walReclaimWake.Load() != nil {
			t.Fatal("fixture expects no reclaim loop")
		}
		growWALPast(t, s, walShrinkInPlaceBytes, "b")
		if _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("slice: %v, want ErrMaintenanceBusy", err)
		}
		if s.walShrinkPending.Load() {
			t.Fatal("no in-place reset may start without a reclaim to finish it")
		}
		conn, err := s.writerDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var limit int64
		if err := conn.QueryRowContext(ctx, `PRAGMA journal_size_limit`).Scan(&limit); err != nil {
			t.Fatal(err)
		}
		if limit != 67108864 {
			t.Fatalf("writer journal_size_limit = %d, want 67108864", limit)
		}
	})
}

func TestScheduleWALDrainIfOverRespectsShrinkThresholdAndPending(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	t.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "0")
	previousShrink := walShrinkInPlaceBytes
	walShrinkInPlaceBytes = 4 << 20
	t.Cleanup(func() { walShrinkInPlaceBytes = previousShrink })

	t.Run("at or below threshold", func(t *testing.T) {
		s := openReclaimableStore(t)
		wal := walFileSize(s.dbPath + "-wal")
		before := s.walDrainRequests.Load()
		s.ScheduleWALDrainIfOver("test", wal)
		s.ScheduleWALDrainIfOver("test", wal+1)
		if got := s.walDrainRequests.Load() - before; got != 0 {
			t.Fatalf("drain requests = %d, want 0", got)
		}
	})

	t.Run("between threshold and shrink size", func(t *testing.T) {
		s := openReclaimableStore(t)
		growWALPast(t, s, 512<<10, "m")
		before := s.walDrainRequests.Load()
		s.ScheduleWALDrainIfOver("test", 256<<10)
		if got := s.walDrainRequests.Load() - before; got != 1 {
			t.Fatalf("drain requests = %d, want 1", got)
		}
	})

	t.Run("owned by the reclaim", func(t *testing.T) {
		s := openReclaimableStore(t)
		wake := make(chan struct{}, 1)
		s.walReclaimWake.Store(&wake)
		t.Cleanup(func() { s.walReclaimWake.Store(nil) })
		growWALPast(t, s, 512<<10, "o")
		expectWake := func(name string) {
			t.Helper()
			before := s.walDrainRequests.Load()
			s.walReclaimNudged.Store(false)
			s.ScheduleWALDrainIfOver("test", 256<<10)
			if got := s.walDrainRequests.Load() - before; got != 0 {
				t.Fatalf("%s: drain requests = %d, want 0", name, got)
			}
			if !s.walReclaimNudged.Load() {
				t.Fatalf("%s: reclaim not nudged", name)
			}
			select {
			case <-wake:
			default:
				t.Fatalf("%s: reclaim not woken", name)
			}
		}
		s.walShrinkPending.Store(true)
		expectWake("shrink pending")
		s.walShrinkPending.Store(false)

		s.walLimitKept.Store(&walReclaimFrontier{})
		expectWake("limit kept")
		s.walLimitKept.Store(nil)

		growWALPast(t, s, walShrinkInPlaceBytes, "big")
		expectWake("over shrink size")
	})
}

// occupyPool checks out every connection the pool allows and returns them on
// cleanup.
func occupyPool(t *testing.T, pool *sql.DB) {
	t.Helper()
	for i := 0; i < pool.Stats().MaxOpenConnections; i++ {
		conn, err := pool.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
}

// Reclamation reads on the background pool, so interactive load does not
// stall it, and every probe ends with its context when that pool is full too:
// the daemon's shutdown joins the worker running them before closing the store.
func TestIncrementalReclaimProbesHonorCancellationWithPoolsOccupied(t *testing.T) {
	s := openReclaimableStore(t)

	occupyPool(t, s.db)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if free, total, err := s.CompactStatsContext(ctx); err != nil || free <= 0 || total <= 0 {
		t.Fatalf("stats with the interactive pool full: free=%d total=%d err=%v", free, total, err)
	}
	if mode, err := s.AutoVacuumModeContext(ctx); err != nil || mode != autoVacuumIncremental {
		t.Fatalf("mode with the interactive pool full: %d %v", mode, err)
	}

	occupyPool(t, s.backgroundDB)
	probes := map[string]func(context.Context) error{
		"stats": func(ctx context.Context) error { _, _, err := s.CompactStatsContext(ctx); return err },
		"mode":  func(ctx context.Context) error { _, err := s.AutoVacuumModeContext(ctx); return err },
		"slice": func(ctx context.Context) error { _, _, err := s.IncrementalVacuumSliceContext(ctx, 0); return err },
	}
	for name, probe := range probes {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- probe(ctx) }()
		time.Sleep(20 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: %v, want context.Canceled", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not end with its context while the pool was full", name)
		}
	}
}

// A foreground commit can grow the log after the budget step and before the
// slice holds the writer. The slice must decide again under the writer and
// write nothing.
func TestIncrementalVacuumRechecksWALUnderWriterLock(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	t.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "0")
	previousBudget := incrementalVacuumWALBudgetBytes
	incrementalVacuumWALBudgetBytes = 512 << 10
	t.Cleanup(func() {
		incrementalVacuumWALBudgetBytes = previousBudget
		incrementalVacuumBeforeSliceLock = nil
	})
	ctx := context.Background()

	run := func(t *testing.T, s *Store, commit func()) (reclaimed, totalAtCommit int64, err error) {
		t.Helper()
		if err := s.CheckpointWAL(); err != nil {
			t.Fatal(err)
		}
		incrementalVacuumBeforeSliceLock = func() {
			commit()
			_, totalAtCommit = s.CompactStats()
		}
		defer func() { incrementalVacuumBeforeSliceLock = nil }()
		reclaimed, _, err = s.IncrementalVacuumSliceContext(ctx, 0)
		return reclaimed, totalAtCommit, err
	}

	t.Run("commit crosses the budget", func(t *testing.T) {
		s := openReclaimableStore(t)
		reclaimed, totalAtCommit, err := run(t, s, func() { growWALPast(t, s, 2*incrementalVacuumWALBudgetBytes, "c") })
		if !errors.Is(err, ErrMaintenanceBusy) || reclaimed != 0 {
			t.Fatalf("slice after a budget-crossing commit: reclaimed=%d err=%v, want 0/ErrMaintenanceBusy", reclaimed, err)
		}
		if _, total := s.CompactStats(); total != totalAtCommit {
			t.Fatalf("slice wrote past the budget: page bytes %d -> %d", totalAtCommit, total)
		}
	})

	t.Run("commit hands the log to the reclaim", func(t *testing.T) {
		s := openReclaimableStore(t)
		wake := make(chan struct{}, 1)
		s.walReclaimWake.Store(&wake)
		t.Cleanup(func() { s.walReclaimWake.Store(nil); s.walShrinkPending.Store(false) })
		reclaimed, totalAtCommit, err := run(t, s, func() { s.walShrinkPending.Store(true) })
		if !errors.Is(err, ErrMaintenanceBusy) || reclaimed != 0 {
			t.Fatalf("slice with a shrink pending: reclaimed=%d err=%v", reclaimed, err)
		}
		if _, total := s.CompactStats(); total != totalAtCommit {
			t.Fatalf("slice wrote while the reclaim owned the log: %d -> %d", totalAtCommit, total)
		}
		select {
		case <-wake:
		default:
			t.Fatal("the reclaim was not woken")
		}
	})

	t.Run("quiet log still slices", func(t *testing.T) {
		s := openReclaimableStore(t)
		reclaimed, _, err := run(t, s, func() {})
		if err != nil || reclaimed <= 0 {
			t.Fatalf("slice with no interleaved commit: reclaimed=%d err=%v", reclaimed, err)
		}
	})
}

// A Windows reconciliation checkpoint can report success while leaving the
// main file's physical size unchanged (SQLite's winTruncate swallows
// ERROR_USER_MAPPED_FILE when another handle maps the file). Truncation must
// verify the physical size before returning nil so callers keep retry
// eligibility instead of clearing maintenance debt.
func TestTruncateReclaimedFileDefersWhenCheckpointLeavesFileUnshrunk(t *testing.T) {
	ctx := context.Background()

	t.Run("successful checkpoint with unchanged file size defers and retries", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_MMAP_MB", "0")
		path := filepath.Join(t.TempDir(), "unshrunk.sqlite")
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		seedPaddedFiles(t, s, "p", 20, 50)
		for f := 1; f < 20; f++ {
			s.EvictFile(fmt.Sprintf("p/f%03d.go", f))
		}
		if err := s.CheckpointWAL(); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		// Leave some freelist pages (matching the daemon's cushion) so the
		// reopened empty-WAL retry exercises the post-WAL-reset truncation path.
		reclaimed, remaining, err := s.IncrementalVacuumSliceContext(ctx, 128)
		if err != nil || reclaimed <= 0 || remaining <= 0 {
			_ = s.Close()
			t.Fatalf("seed slice: reclaimed=%d remaining=%d err=%v", reclaimed, remaining, err)
		}
		if err := s.CheckpointWAL(); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		_, logicalBytes := s.CompactStats()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		// Extend the closed database file past logicalBytes to model the
		// Windows post-slice state where the physical file has not shrunk yet.
		oversized := logicalBytes + 1<<20
		if err := os.Truncate(path, oversized); err != nil {
			t.Fatal(err)
		}
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		// A background worker still reading the store it just opened makes
		// truncateReclaimedFile defer before it reaches the checkpoint.
		stopStoreBackgroundReaders(s)
		if got := fileSize(t, path); got != oversized {
			t.Fatalf("fixture physical size = %d, want %d", got, oversized)
		}

		previousCkpt := incrementalVacuumTruncateCheckpoint
		t.Cleanup(func() { incrementalVacuumTruncateCheckpoint = previousCkpt })
		checkpointCalls := 0
		incrementalVacuumTruncateCheckpoint = func(ctx context.Context, q walCheckpointQueryer, mode string) (walCheckpointResult, error) {
			checkpointCalls++
			// Report a complete, successful checkpoint without actually
			// shrinking the file on disk.
			return walCheckpointResult{Busy: 0, WALFrames: 1, CheckpointedFrames: 1}, nil
		}

		err = s.runMaintenance(ctx, maintenanceIncrementalVacuum, true, func(runCtx context.Context) error {
			return s.truncateReclaimedFile(ctx, runCtx)
		})
		if checkpointCalls != 1 {
			t.Fatalf("checkpoint calls = %d, want 1 (err=%v)", checkpointCalls, err)
		}
		if !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("truncateReclaimedFile with unchanged file size = %v, want ErrMaintenanceBusy", err)
		}
		if got := fileSize(t, path); got != oversized {
			t.Fatalf("physical size changed unexpectedly: %d, want %d", got, oversized)
		}

		// Once the real checkpoint runs and physically shrinks the file,
		// retry succeeds and clears the debt.
		incrementalVacuumTruncateCheckpoint = previousCkpt
		err = s.runMaintenance(ctx, maintenanceIncrementalVacuum, true, func(runCtx context.Context) error {
			return s.truncateReclaimedFile(ctx, runCtx)
		})
		if err != nil {
			t.Fatalf("retry truncateReclaimedFile: %v", err)
		}
		if got := fileSize(t, path); got > logicalBytes {
			t.Fatalf("physical size after retry = %d, want <= %d", got, logicalBytes)
		}
	})

	t.Run("windows external mapped view keeps debt until released", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("NTFS ERROR_USER_MAPPED_FILE behavior is Windows-specific")
		}
		t.Setenv("GORTEX_SQLITE_MMAP_MB", "")
		path := filepath.Join(t.TempDir(), "mapped.sqlite")
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })

		seedPaddedFiles(t, s, "p", 30, 50)
		if err := s.CheckpointWAL(); err != nil {
			t.Fatal(err)
		}
		for f := 1; f < 30; f++ {
			s.EvictFile(fmt.Sprintf("p/f%03d.go", f))
		}
		if err := s.CheckpointWAL(); err != nil {
			t.Fatal(err)
		}
		for {
			reclaimed, remaining, err := s.IncrementalVacuumSliceContext(ctx, 256)
			if err != nil {
				t.Fatal(err)
			}
			if reclaimed == 0 || remaining == 0 {
				break
			}
		}
		_, logicalBytes := s.CompactStats()
		physicalBefore := fileSize(t, path)
		if physicalBefore <= logicalBytes {
			t.Fatalf("fixture physical size %d <= logical %d", physicalBefore, logicalBytes)
		}

		// Map the main file via an external connection outside the store's
		// reader pools and read gate, with no active SQLite transaction.
		extDB, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		extClosed := false
		t.Cleanup(func() {
			if !extClosed {
				_ = extDB.Close()
			}
		})
		extDB.SetMaxOpenConns(1)
		if _, err := extDB.ExecContext(ctx, `PRAGMA mmap_size = 268435456`); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := extDB.QueryRowContext(ctx, `SELECT count(*) FROM nodes`).Scan(&count); err != nil {
			t.Fatal(err)
		}

		err = s.TruncateReclaimedFileContext(ctx)
		if !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("TruncateReclaimedFileContext under external mmap = %v, want ErrMaintenanceBusy", err)
		}
		if got := fileSize(t, path); got != physicalBefore {
			t.Fatalf("physical size under external mmap = %d, want unchanged %d", got, physicalBefore)
		}
		if snap, ok := readWALIndexSnapshot(path); !ok || snap.PendingFrames() != 0 {
			t.Fatalf("expected checkpoint to succeed with 0 pending frames, got ok=%v pending=%d", ok, snap.PendingFrames())
		}

		if err := extDB.Close(); err != nil {
			t.Fatal(err)
		}
		extClosed = true

		if err := s.TruncateReclaimedFileContext(ctx); err != nil {
			t.Fatalf("retry TruncateReclaimedFileContext after releasing external mmap: %v", err)
		}
		if got := fileSize(t, path); got > logicalBytes {
			t.Fatalf("physical size after retry = %d, want <= %d", got, logicalBytes)
		}
	})
}

func TestIncrementalVacuumSliceDetailAndPageStatsContext(t *testing.T) {
	ctx := context.Background()

	t.Run("exact page stats and slice accounting match SQLite PRAGMAs", func(t *testing.T) {
		s := openReclaimableStore(t)
		ps, totalBefore, freeBefore, err := s.CompactPageStatsContext(ctx)
		if err != nil {
			t.Fatalf("CompactPageStatsContext: %v", err)
		}
		if ps <= 0 || totalBefore <= 0 || freeBefore <= 0 {
			t.Fatalf("unexpected page stats: ps=%d total=%d free=%d", ps, totalBefore, freeBefore)
		}
		if sample := s.CachedFreelist(); sample == nil || sample.Bytes != freeBefore*ps || sample.SampledAtUnixMS <= 0 {
			t.Fatalf("cached freelist = %+v, want %d sampled bytes", sample, freeBefore*ps)
		}
		freeBytes, totalBytes, err := s.CompactStatsContext(ctx)
		if err != nil {
			t.Fatalf("CompactStatsContext: %v", err)
		}
		if freeBytes != freeBefore*ps || totalBytes != totalBefore*ps {
			t.Fatalf("CompactStatsContext=(%d,%d) != CompactPageStatsContext*(ps)=(%d,%d)",
				freeBytes, totalBytes, freeBefore*ps, totalBefore*ps)
		}

		res, err := s.IncrementalVacuumSliceDetailContext(ctx, 64, 0, true)
		if err != nil {
			t.Fatalf("IncrementalVacuumSliceDetailContext: %v", err)
		}
		if res.PageSize != ps || res.BeforeTotalPages != totalBefore || res.BeforeFreePages != freeBefore {
			t.Fatalf("before accounting mismatch: %+v vs ps=%d total=%d free=%d", res, ps, totalBefore, freeBefore)
		}
		if res.AfterTotalPages >= res.BeforeTotalPages || res.ReclaimedBytes != (res.BeforeTotalPages-res.AfterTotalPages)*ps {
			t.Fatalf("reclaimed accounting mismatch: %+v", res)
		}
		if res.RemainingFreeBytes != res.AfterFreePages*ps {
			t.Fatalf("remaining free mismatch: %+v", res)
		}
		if sample := s.CachedFreelist(); sample == nil || sample.Bytes != res.RemainingFreeBytes || sample.SampledAtUnixMS <= 0 {
			t.Fatalf("cached freelist = %+v, want %d sampled bytes", sample, res.RemainingFreeBytes)
		}
		_, totalAfter, freeAfter, err := s.CompactPageStatsContext(ctx)
		if err != nil {
			t.Fatalf("CompactPageStatsContext after slice: %v", err)
		}
		if totalAfter != res.AfterTotalPages || freeAfter != res.AfterFreePages {
			t.Fatalf("post-slice stats (%d,%d) != slice detail (%d,%d)",
				totalAfter, freeAfter, res.AfterTotalPages, res.AfterFreePages)
		}
		if s.GetNode("p/f000.go::N0") == nil {
			t.Fatal("surviving node unreadable after slice detail")
		}
	})

	t.Run("writer-locked minFreeBytes skips vacuum after concurrent reuse", func(t *testing.T) {
		s := openReclaimableStore(t)
		ps, _, freeBefore, err := s.CompactPageStatsContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		minFreeBytes := (freeBefore * ps) / 2
		t.Cleanup(func() { incrementalVacuumBeforeSliceLock = nil })
		incrementalVacuumBeforeSliceLock = func() {
			// Simulate concurrent writes consuming freelist pages right before writeMu.
			seedPaddedFiles(t, s, "reuse", 18, 50)
		}
		res, err := s.IncrementalVacuumSliceDetailContext(ctx, 128, minFreeBytes, true)
		incrementalVacuumBeforeSliceLock = nil
		if err != nil {
			t.Fatalf("IncrementalVacuumSliceDetailContext: %v", err)
		}
		if res.ReclaimedBytes != 0 || res.BeforeTotalPages != res.AfterTotalPages {
			t.Fatalf("slice must skip vacuum when freelist dropped <= minFreeBytes: %+v (min=%d)", res, minFreeBytes)
		}
		if res.RemainingFreeBytes > minFreeBytes {
			t.Fatalf("remainingFreeBytes=%d, want <= %d", res.RemainingFreeBytes, minFreeBytes)
		}
		if sample := s.CachedFreelist(); sample == nil || sample.Bytes != res.RemainingFreeBytes || sample.SampledAtUnixMS <= 0 {
			t.Fatalf("cached freelist = %+v, want %d sampled bytes", sample, res.RemainingFreeBytes)
		}
		if _, totalAfter, _, err := s.CompactPageStatsContext(ctx); err != nil || totalAfter != res.AfterTotalPages {
			t.Fatalf("totalAfter=%d err=%v, want %d", totalAfter, err, res.AfterTotalPages)
		}
		if s.GetNode("reuse/f000.go::N0") == nil || s.GetNode("p/f000.go::N0") == nil {
			t.Fatal("graph data unreadable after skipped slice")
		}
	})

	t.Run("physical truncation deferral stays separate from logical page counts and write activity is lock-free", func(t *testing.T) {
		t.Setenv("GORTEX_SQLITE_MMAP_MB", "0")
		path := filepath.Join(t.TempDir(), "detail-trunc.sqlite")
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		seedPaddedFiles(t, s, "p", 20, 50)
		for f := 1; f < 20; f++ {
			s.EvictFile(fmt.Sprintf("p/f%03d.go", f))
		}
		if err := s.CheckpointWAL(); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		res, err := s.IncrementalVacuumSliceDetailContext(ctx, 128, 0, true)
		if err != nil || res.ReclaimedBytes <= 0 {
			_ = s.Close()
			t.Fatalf("slice: %+v err=%v", res, err)
		}
		if err := s.CheckpointWAL(); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		logicalBytes := res.AfterTotalPages * res.PageSize
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		oversized := logicalBytes + 1<<20
		if err := os.Truncate(path, oversized); err != nil {
			t.Fatal(err)
		}
		s, err = Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })

		prev := incrementalVacuumTruncateCheckpoint
		t.Cleanup(func() { incrementalVacuumTruncateCheckpoint = prev })
		incrementalVacuumTruncateCheckpoint = func(ctx context.Context, q walCheckpointQueryer, mode string) (walCheckpointResult, error) {
			return walCheckpointResult{Busy: 0, WALFrames: 1, CheckpointedFrames: 1}, nil
		}
		err = s.runMaintenance(ctx, maintenanceIncrementalVacuum, true, func(runCtx context.Context) error {
			return s.truncateReclaimedFile(ctx, runCtx)
		})
		if !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("expected ErrMaintenanceBusy on unshrunk file, got %v", err)
		}
		ps, totalAfter, _, err := s.CompactPageStatsContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if totalAfter*ps > logicalBytes || fileSize(t, path) != oversized {
			t.Fatalf("logical=%d physical=%d want logical<=%d and physical==%d",
				totalAfter*ps, fileSize(t, path), logicalBytes, oversized)
		}

		if active, last := s.ForegroundWriteActivity(); active || !last.IsZero() {
			t.Fatalf("before AnnounceWrite: active=%v last=%v, want false/zero", active, last)
		}
		release := s.AnnounceWrite()
		if active, last := s.ForegroundWriteActivity(); !active || last.IsZero() {
			release()
			t.Fatalf("during AnnounceWrite: active=%v last=%v, want true/non-zero", active, last)
		}
		release()
		if active, last := s.ForegroundWriteActivity(); active || last.IsZero() {
			t.Fatalf("after release: active=%v last=%v, want false/non-zero", active, last)
		}
	})
}

func TestIncrementalVacuumSliceDetailNoWALResetOverBudget(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0")
	t.Setenv("GORTEX_SQLITE_WAL_AUTOCHECKPOINT_PAGES", "0")
	previousBudget := incrementalVacuumWALBudgetBytes
	incrementalVacuumWALBudgetBytes = 512 << 10
	t.Cleanup(func() {
		incrementalVacuumWALBudgetBytes = previousBudget
		incrementalVacuumBeforeSliceLock = nil
	})
	ctx := context.Background()

	s := openReclaimableStore(t)
	wake := make(chan struct{}, 1)
	s.walReclaimWake.Store(&wake)
	t.Cleanup(func() { s.walReclaimWake.Store(nil); s.walShrinkPending.Store(false) })

	if s.IncrementalVacuumWALOverBudget() {
		t.Fatal("freshly checkpointed store must not report WAL over budget")
	}

	// Grow WAL past budget with NO pinned reader: allowWALReset=true would reset it,
	// while allowWALReset=false (pending mode) must refuse without resetting or waking reclaim.
	growWALPast(t, s, 2*incrementalVacuumWALBudgetBytes, "nobudget")
	if !s.IncrementalVacuumWALOverBudget() {
		t.Fatal("WAL above budget must report IncrementalVacuumWALOverBudget() == true")
	}
	walBefore := walFileSize(s.dbPath + "-wal")
	resetsBefore := s.WALReclaimStats().ShrinkInPlaceResets
	if _, err := s.IncrementalVacuumSliceDetailContext(ctx, 64, 0, false); !errors.Is(err, ErrMaintenanceBusy) {
		t.Fatalf("allowWALReset=false over budget: %v, want ErrMaintenanceBusy", err)
	}
	if walAfter := walFileSize(s.dbPath + "-wal"); walAfter < walBefore {
		t.Fatalf("allowWALReset=false unexpectedly reset WAL: %d -> %d", walBefore, walAfter)
	}
	if got := s.WALReclaimStats().ShrinkInPlaceResets; got != resetsBefore {
		t.Fatalf("allowWALReset=false triggered shrink-in-place reset: %d -> %d", resetsBefore, got)
	}
	select {
	case <-wake:
		t.Fatal("allowWALReset=false must not wake WAL reclaimer")
	default:
	}

	// TOCTOU window: WAL becomes reclaim-owned after initial check, before writeMu.
	if err := s.CheckpointWAL(); err != nil {
		t.Fatal(err)
	}
	incrementalVacuumBeforeSliceLock = func() {
		s.walShrinkPending.Store(true)
	}
	_, err := s.IncrementalVacuumSliceDetailContext(ctx, 64, 0, false)
	incrementalVacuumBeforeSliceLock = nil
	s.walShrinkPending.Store(false)
	if !errors.Is(err, ErrMaintenanceBusy) {
		t.Fatalf("allowWALReset=false TOCTOU shrinkPending: %v, want ErrMaintenanceBusy", err)
	}
	select {
	case <-wake:
		t.Fatal("allowWALReset=false TOCTOU must not wake WAL reclaimer")
	default:
	}

	// allowWALReset=true (boot/drain) still resets an unpinned over-budget WAL and slices.
	growWALPast(t, s, 2*incrementalVacuumWALBudgetBytes, "allowreset")
	res, err := s.IncrementalVacuumSliceDetailContext(ctx, 64, 0, true)
	if err != nil || res.ReclaimedBytes <= 0 {
		t.Fatalf("allowWALReset=true over budget: res=%+v err=%v, want reclaimed > 0", res, err)
	}
}

func TestIncrementalVacuumMidSliceInteractiveDemandPreemption(t *testing.T) {
	ctx := context.Background()

	t.Run("cancelOnInteractiveDemand interrupts on AnnounceWrite and writeMu waiter without build lane", func(t *testing.T) {
		s := openReclaimableStore(t)
		s.SetBuildLaneBusy(nil) // primary checkout: no linked-checkout build lane predicate

		stepCtx, cancel := context.WithCancel(ctx)
		stopWatch, yielded := s.cancelOnInteractiveDemand(cancel)
		defer func() {
			stopWatch()
			cancel()
		}()
		select {
		case <-stepCtx.Done():
			t.Fatal("cancelOnInteractiveDemand fired before any interactive demand")
		case <-time.After(2 * walCheckpointCycleYieldPoll):
		}

		release := s.AnnounceWrite()
		select {
		case <-stepCtx.Done():
		case <-time.After(time.Second):
			release()
			t.Fatal("AnnounceWrite did not cancel in-flight watch promptly")
		}
		release()
		if !yielded.Load() {
			t.Fatal("yielded must be true after AnnounceWrite cancellation")
		}

		// Foreground waiter parked on writeMu also cancels without AnnounceWrite.
		s.writeMu.Lock()
		stepCtx2, cancel2 := context.WithCancel(ctx)
		stopWatch2, yielded2 := s.cancelOnInteractiveDemand(cancel2)
		waitCtx, cancelWait := context.WithCancel(ctx)
		waitDone := make(chan struct{})
		go func() {
			defer close(waitDone)
			if err := s.writeMu.LockContext(waitCtx); err == nil {
				s.writeMu.Unlock()
			}
		}()
		select {
		case <-stepCtx2.Done():
		case <-time.After(time.Second):
			cancelWait()
			s.writeMu.Unlock()
			<-waitDone
			stopWatch2()
			cancel2()
			t.Fatal("foreground writeMu waiter did not cancel in-flight watch promptly")
		}
		cancelWait()
		s.writeMu.Unlock()
		<-waitDone
		stopWatch2()
		cancel2()
		if !yielded2.Load() {
			t.Fatal("yielded must be true after foreground writeMu waiter cancellation")
		}
	})

	t.Run("concurrent primary AnnounceWrite completes promptly against active slice", func(t *testing.T) {
		s, err := Open(filepath.Join(t.TempDir(), "preempt-live.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		seedPaddedFiles(t, s, "big", 80, 50)
		for f := 1; f < 80; f++ {
			s.EvictFile(fmt.Sprintf("big/f%03d.go", f))
		}
		if err := s.CheckpointWAL(); err != nil {
			t.Fatal(err)
		}

		entered := make(chan struct{})
		t.Cleanup(func() { incrementalVacuumBeforeSliceLock = nil })
		incrementalVacuumBeforeSliceLock = func() { close(entered) }

		sliceDone := make(chan error, 1)
		go func() {
			_, err := s.IncrementalVacuumSliceDetailContext(ctx, 2048, 0, false)
			sliceDone <- err
		}()
		<-entered
		incrementalVacuumBeforeSliceLock = nil

		// Announce and execute a real primary-checkout write right as the slice takes writeMu.
		start := time.Now()
		release := s.AnnounceWrite()
		writeErr := s.AddBatchChecked([]*graph.Node{{
			ID:       "primary/edit.go::Saved",
			Kind:     graph.KindFunction,
			Name:     "Saved",
			FilePath: "primary/edit.go",
		}}, nil)
		release()
		writeWait := time.Since(start)
		if writeErr != nil {
			t.Fatalf("primary edit write failed: %v", writeErr)
		}
		if writeWait > 2*time.Second {
			t.Fatalf("primary edit waited %s behind slice, want bounded wait", writeWait)
		}
		if err := <-sliceDone; err != nil && !errors.Is(err, ErrMaintenanceBusy) {
			t.Fatalf("slice returned unexpected error: %v", err)
		}
		if s.GetNode("primary/edit.go::Saved") == nil || s.GetNode("big/f000.go::N0") == nil {
			t.Fatal("nodes unreadable after concurrent slice/edit")
		}
	})
}
