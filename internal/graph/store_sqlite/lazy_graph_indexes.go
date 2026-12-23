package store_sqlite

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// edges_by_file_generation serves the by-recording-file reads of one
// generation (EdgeEndpointsRecordedAt, RecordedEdgesAt). edges_by_file
// (file_path, kind) carries no generation, so on a store that keeps many
// generations those reads visit a file's whole history: on the live store
// config.go's rows span 41 generations (53,336 rows) for the ~1,400 one
// generation holds, and a composed view pays that once per level.
//
// The index is additive, optional and existence-detected; it is not part of
// the schema version (it stays 29). An older binary opening a store that has
// it simply carries an extra index SQLite maintains on every write, so a
// binary rollback stays possible. It is NOT built inside Open: on a store of
// millions of edges a CREATE INDEX takes minutes, and Open gates the daemon's
// readiness. A store without it gets it from the lazy builder below, on the
// maintenance lane, after open; until then the readers use the legacy
// edges_by_file plan. A cold
// bulk window drops it with the other dense indexes and the builder restores
// it after the window closes.
const (
	edgesByFileGenerationIndexName        = "edges_by_file_generation"
	edgesByFileGenerationIndexDDL         = `CREATE INDEX IF NOT EXISTS edges_by_file_generation ON edges(file_path, view_gen)`
	edgesByFileGenerationIndexPresenceSQL = `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)`
)

// edges_by_kind_generation serves the by-kind reads of one generation
// (edge_kind_pages.go). edges_by_kind (kind) carries no generation, so on a
// store that keeps many generations a kind read of one generation walks that
// kind's rows of every generation and filters them; (kind, view_gen) seeks
// the generation's rows of the kind directly, still in edge id order. It is
// lazy, optional and version-neutral like edges_by_file_generation, built by
// the same builder and dropped by a cold bulk window the same way; until it
// exists the readers keep their edges_by_kind / edges_by_generation plans.
const (
	edgesByKindGenerationIndexName = "edges_by_kind_generation"
	edgesByKindGenerationIndexDDL  = `CREATE INDEX IF NOT EXISTS edges_by_kind_generation ON edges(kind, view_gen)`
)

// maintenanceLazyIndex is the lane job kind of the lazy index build.
const maintenanceLazyIndex maintenanceJob = "lazy_index"

// errLazyIndexYielded reports that a cancellable lazy index build
// (edges_by_kind_generation) rolled back and released the writer because an
// edit or build arrived while it was running.
var errLazyIndexYielded = errors.New("lazy index build yielded to interactive work")

// lazyIndexState values for storeCore.fileGenerationIndex.
const (
	lazyIndexUnknown int32 = iota
	lazyIndexPresent
)

// Vars, not consts, so the in-package cases can shorten the cadence.
var (
	lazyIndexInitialDelay = 30 * time.Second
	lazyIndexPollInterval = 60 * time.Second
	lazyIndexHeartbeat    = 15 * time.Second
	// lazyIndexMaxHold bounds a hold of the edges_by_kind_generation build
	// (holdKindGenerationIndexBuild); lazyIndexHoldLogEvery spaces the lines
	// a hold writes.
	lazyIndexMaxHold      = 30 * time.Minute
	lazyIndexHoldLogEvery = 10 * time.Minute
)

// lazyGraphIndexesEnabled is the kill switch: GORTEX_SQLITE_LAZY_INDEXES=off
// (or 0/false/no) never builds the index; the readers keep the legacy plan.
func lazyGraphIndexesEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GORTEX_SQLITE_LAZY_INDEXES"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// fileGenerationIndexPresent reports whether edges_by_file_generation exists.
func (s *Store) fileGenerationIndexPresent() bool {
	return s.lazyIndexPresent(edgesByFileGenerationIndexName, &s.fileGenerationIndex)
}

// kindGenerationIndexPresent reports whether edges_by_kind_generation exists.
func (s *Store) kindGenerationIndexPresent() bool {
	return s.lazyIndexPresent(edgesByKindGenerationIndexName, &s.kindGenerationIndex)
}

// lazyIndexPresent reports whether the lazy index name exists. Presence is
// cached in state once seen (only a cold bulk window drops the index, and it
// clears the cache first); absence is re-probed per call (one catalog lookup)
// so readers switch to the index as soon as the builder commits it.
func (s *Store) lazyIndexPresent(name string, state *atomic.Int32) bool {
	if s.coreless() {
		return false
	}
	if state.Load() == lazyIndexPresent {
		return true
	}
	var present bool
	if err := s.db.QueryRow(edgesByFileGenerationIndexPresenceSQL, name).Scan(&present); err != nil || !present {
		return false
	}
	state.Store(lazyIndexPresent)
	return true
}

// The builder already owns writeMu. Its metadata probe must use the writer
// pool too: long readers can occupy every s.db connection and otherwise keep
// the application's writer parked before any index work starts.
func (s *Store) lazyIndexPresentLocked(ctx context.Context, name string, state *atomic.Int32) (bool, error) {
	if state.Load() == lazyIndexPresent {
		return true, nil
	}
	var present bool
	if err := s.writerDB.QueryRowContext(ctx, edgesByFileGenerationIndexPresenceSQL, name).Scan(&present); err != nil {
		return false, fmt.Errorf("probe lazy index %s: %w", name, err)
	}
	if present {
		state.Store(lazyIndexPresent)
	}
	return present, nil
}

// forgetFileGenerationIndex clears the presence cache before the index is
// dropped, and after a reader found it missing.
func (s *Store) forgetFileGenerationIndex() {
	if !s.coreless() {
		s.fileGenerationIndex.Store(lazyIndexUnknown)
	}
}

// forgetKindGenerationIndex is forgetFileGenerationIndex for
// edges_by_kind_generation.
func (s *Store) forgetKindGenerationIndex() {
	if !s.coreless() {
		s.kindGenerationIndex.Store(lazyIndexUnknown)
	}
}

// isNoSuchIndexErr reports an INDEXED BY naming an index that is gone (a cold
// bulk window dropped it between a reader's probe and its statement).
func isNoSuchIndexErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such index")
}

// LazyIndexStats is the lazy builder's telemetry.
type LazyIndexStats struct {
	Present               bool
	KindGenerationPresent bool
	Builds                int64
	Deferrals             int64
	Failures              int64
	LastBuild             time.Duration
	LastError             string
}

type lazyIndexCounters struct {
	builds, deferrals, failures atomic.Int64
	lastBuildNanos              atomic.Int64
	lastError                   atomic.Value // string
}

// LazyIndexStats reports whether edges_by_file_generation and
// edges_by_kind_generation are present and what the builder did (its counters
// cover every lazy index it builds).
func (s *Store) LazyIndexStats() LazyIndexStats {
	if s.coreless() {
		return LazyIndexStats{}
	}
	st := LazyIndexStats{
		Present:               s.fileGenerationIndexPresent(),
		KindGenerationPresent: s.kindGenerationIndexPresent(),
		Builds:                s.lazyIndex.builds.Load(),
		Deferrals:             s.lazyIndex.deferrals.Load(),
		Failures:              s.lazyIndex.failures.Load(),
		LastBuild:             time.Duration(s.lazyIndex.lastBuildNanos.Load()),
	}
	if msg, ok := s.lazyIndex.lastError.Load().(string); ok {
		st.LastError = msg
	}
	return st
}

// startLazyIndexBuilder runs the builder beside the checkpoint loop; the
// returned join waits for it after stopCheckpoint closes.
func (s *Store) startLazyIndexBuilder() (join func()) {
	if s.coreless() || s.stopCheckpoint == nil || s.db == s.writerDB || !lazyGraphIndexesEnabled() {
		return func() {}
	}
	done := make(chan struct{})
	go s.runLazyIndexBuilder(done)
	return func() { <-done }
}

func (s *Store) runLazyIndexBuilder(done chan<- struct{}) {
	defer close(done)
	wait := lazyIndexInitialDelay
	var hold lazyIndexHold
	for {
		timer := time.NewTimer(wait)
		select {
		case <-s.stopCheckpoint:
			timer.Stop()
			return
		case <-timer.C:
		}
		wait = lazyIndexPollInterval
		if rowCountersEnabled() && !s.rowCountersReady.Load() {
			// The writer-maintained row counts ride the same loop: installed
			// and seeded once, then verified at each open.
			if err := s.ensureRowCountersUntilStopped(); err != nil {
				log.Printf("store_sqlite: row counters deferred error=%q next_attempt_in=%s", err, wait)
			}
		}
		s.buildMissingLazyIndexes(&hold, time.Now(), wait)
	}
}

// buildMissingLazyIndexes is one builder pass: each lazy index that is
// missing is built, one after the other; edges_by_kind_generation only when
// its hold and post-yield backoff let it.
func (s *Store) buildMissingLazyIndexes(hold *lazyIndexHold, now time.Time, wait time.Duration) {
	s.buildMissingLazyIndexesWith(hold, now, wait, s.buildKindGenerationIndexOnce)
}

func (s *Store) buildMissingLazyIndexesWith(hold *lazyIndexHold, now time.Time, wait time.Duration, buildKind func(context.Context) error) {
	if !s.fileGenerationIndexPresent() {
		_ = s.runLazyIndexBuild(edgesByFileGenerationIndexName, wait, s.buildLazyIndexOnce)
	}
	if s.kindGenerationIndexPresent() {
		*hold = lazyIndexHold{}
		return
	}
	if !hold.yieldUntil.IsZero() && now.Before(hold.yieldUntil) {
		return
	}
	if !s.holdKindGenerationIndexBuild(hold, now) {
		err := s.runLazyIndexBuild(edgesByKindGenerationIndexName, wait, buildKind)
		if err == nil {
			*hold = lazyIndexHold{}
		} else if errors.Is(err, errLazyIndexYielded) {
			next := hold.recordYield(now)
			log.Printf("store_sqlite: lazy index %s yield backoff next_attempt_in=%s", edgesByKindGenerationIndexName, next)
		}
	}
}

// The build of edges_by_kind_generation waits while it would compete with
// work the daemon is in the middle of. Its CREATE INDEX reads every edge and
// writes the whole index through the log while holding the writer, so it is
// held back:
//
//   - while the store's owner asks it to (SetLazyIndexBuildHold: the daemon
//     holds it until its startup warm-up is done);
//   - while the -wal file is over the reclaim threshold
//     (GORTEX_SQLITE_WAL_RECLAIM_MB, 256 MiB by default: the mark retirement
//     chunks wait at), so the build does not add to a log the reclaim is
//     trying to shrink. With the reclaim off there is no threshold and no
//     such hold.
//
// A hold is bounded: once one has lasted lazyIndexMaxHold the build runs
// anyway and says so. A log that never comes down, or an owner that never
// lets go, so costs the kind reads their (kind, view_gen) plan for that long
// and no longer; they are correct without it. The hold is logged when it
// starts and at most once per lazyIndexHoldLogEvery after that.
// edges_by_file_generation is not held: its build is as before.

// Post-yield backoff bounds for edges_by_kind_generation. On a busy large
// store, retrying every 60 s poll after a yield would repeatedly scan and sort
// edges only to discard the work on the next edit; doubling up to 30 minutes
// lets the store settle before trying again, and resets on a completed build.
const (
	lazyIndexYieldInitialBackoff = 2 * time.Minute
	lazyIndexYieldMaxBackoff     = 30 * time.Minute
)

// lazyIndexHold is the builder's state of one hold and its post-yield backoff.
type lazyIndexHold struct {
	since, logged time.Time
	yieldBackoff  time.Duration
	yieldUntil    time.Time
}

func (h *lazyIndexHold) clearHold() {
	h.since = time.Time{}
	h.logged = time.Time{}
}

func (h *lazyIndexHold) recordYield(now time.Time) time.Duration {
	if h.yieldBackoff <= 0 {
		h.yieldBackoff = lazyIndexYieldInitialBackoff
	} else {
		h.yieldBackoff = min(h.yieldBackoff*2, lazyIndexYieldMaxBackoff)
	}
	h.yieldUntil = now.Add(h.yieldBackoff)
	return h.yieldBackoff
}

// SetLazyIndexBuildHold installs the owner's hold on the
// edges_by_kind_generation build: while hold reports true the builder leaves
// it (up to lazyIndexMaxHold). It must be cheap and must not block. nil
// removes it.
func (s *Store) SetLazyIndexBuildHold(hold func() bool) {
	if s.coreless() {
		return
	}
	if hold == nil {
		s.lazyIndexBuildHold.Store(nil)
		return
	}
	s.lazyIndexBuildHold.Store(&hold)
}

// kindGenerationIndexHoldReason returns why the build waits now, whether
// lazyIndexMaxHold bounds that hold, or ("", false) when clear.
// Interactive demand (writeWanted / buildLaneBusy) and WAL pressure keep
// waiting indefinitely: readers remain correct without the index, whereas
// forcing CREATE INDEX during an edit/build or while WAL reclaim is behind
// stalls edits or piles the whole index onto an already oversized WAL. Only
// the owner hold (warm-up) is bounded by lazyIndexMaxHold.
func (s *Store) kindGenerationIndexHoldReason() (reason string, bounded bool) {
	if s.writeWanted() {
		return "writer_wanted", false
	}
	if s.buildLaneBusy() {
		return "build_lane_busy", false
	}
	threshold, _ := s.walReclaimBounds()
	if threshold > 0 && s.dbPath != "" {
		if size := walFileSize(s.dbPath + "-wal"); size > threshold {
			return fmt.Sprintf("wal_over_reclaim_threshold wal_bytes=%d threshold=%d", size, threshold), false
		}
	}
	if hold := s.lazyIndexBuildHold.Load(); hold != nil && (*hold)() {
		return "owner_hold", true
	}
	return "", false
}

// holdKindGenerationIndexBuild reports whether this pass leaves the build.
func (s *Store) holdKindGenerationIndexBuild(hold *lazyIndexHold, now time.Time) bool {
	reason, bounded := s.kindGenerationIndexHoldReason()
	if reason == "" {
		hold.clearHold()
		return false
	}
	if hold.since.IsZero() {
		hold.since = now
	}
	held := now.Sub(hold.since)
	if bounded && held >= lazyIndexMaxHold {
		log.Printf("store_sqlite: lazy index %s building despite its hold reason=%s held=%s max_hold=%s",
			edgesByKindGenerationIndexName, reason, held.Round(time.Second), lazyIndexMaxHold)
		hold.clearHold()
		return false
	}
	if hold.logged.IsZero() || now.Sub(hold.logged) >= lazyIndexHoldLogEvery {
		hold.logged = now
		if bounded {
			log.Printf("store_sqlite: lazy index %s build held reason=%s held=%s builds_anyway_after=%s",
				edgesByKindGenerationIndexName, reason, held.Round(time.Second), lazyIndexMaxHold)
		} else {
			log.Printf("store_sqlite: lazy index %s build held reason=%s held=%s",
				edgesByKindGenerationIndexName, reason, held.Round(time.Second))
		}
	}
	return true
}

// runLazyIndexBuild runs one build, cancelled when the store closes.
func (s *Store) runLazyIndexBuild(name string, wait time.Duration, build func(context.Context) error) error {
	ctx, cancel := context.WithCancel(context.Background())
	stop := make(chan struct{})
	go func() {
		select {
		case <-s.stopCheckpoint:
			cancel()
		case <-stop:
		}
	}()
	err := build(ctx)
	close(stop)
	cancel()
	if err != nil && !errors.Is(err, errLazyIndexYielded) {
		log.Printf("store_sqlite: lazy index %s deferred error=%q next_attempt_in=%s", name, err, wait)
	}
	return err
}

// buildLazyIndexOnce builds edges_by_file_generation once.
func (s *Store) buildLazyIndexOnce(ctx context.Context) error {
	return s.buildLazyIndex(ctx, edgesByFileGenerationIndexName, edgesByFileGenerationIndexDDL, &s.fileGenerationIndex)
}

// buildKindGenerationIndexOnce builds edges_by_kind_generation once.
func (s *Store) buildKindGenerationIndexOnce(ctx context.Context) error {
	return s.buildLazyIndex(ctx, edgesByKindGenerationIndexName, edgesByKindGenerationIndexDDL, &s.kindGenerationIndex)
}

// buildLazyIndex builds one lazy index once, on the maintenance
// lane (after the in-flight publishes and builds, so an interactive build is
// not stalled behind it mid-write), holding the application writer. It skips
// while a bulk window is open. The CREATE INDEX holds SQLite's write lock for
// its whole duration; that is the one-time cost, logged with a heartbeat. Edge
// rebinds wait for its end instead of being dropped (sqliteWriteGate.lockWithin).
func (s *Store) buildLazyIndex(ctx context.Context, name, ddl string, state *atomic.Int32) error {
	err := s.runMaintenance(ctx, maintenanceLazyIndex, true, func(ctx context.Context) error {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return err
		}
		defer s.writeMu.Unlock()
		defer s.writeMu.beginIndexBuild()()
		if s.bulkConn != nil {
			return fmt.Errorf("bulk window open")
		}
		if name == edgesByKindGenerationIndexName && (s.writeWanted() || s.buildLaneBusy()) {
			return fmt.Errorf("%w: interactive demand active", errLazyIndexYielded)
		}
		present, err := s.lazyIndexPresentLocked(ctx, name, state)
		if err != nil {
			return err
		}
		if present {
			return nil
		}
		started := time.Now()
		log.Printf("store_sqlite: lazy index %s build started", name)
		beat := make(chan struct{})
		go func() {
			ticker := time.NewTicker(lazyIndexHeartbeat)
			defer ticker.Stop()
			for {
				select {
				case <-beat:
					return
				case <-ticker.C:
					log.Printf("store_sqlite: lazy index %s building elapsed=%s", name, time.Since(started).Round(time.Second))
				}
			}
		}()
		buildCtx, cancelBuild := context.WithCancelCause(ctx)
		defer cancelBuild(nil)
		stopYield, yieldJoined := make(chan struct{}), make(chan struct{})
		if name == edgesByKindGenerationIndexName {
			go func() {
				defer close(yieldJoined)
				ticker := time.NewTicker(chainFoldYieldPoll)
				defer ticker.Stop()
				for {
					select {
					case <-stopYield:
						return
					case <-buildCtx.Done():
						return
					case <-ticker.C:
						if s.writeWanted() || s.buildLaneBusy() {
							cancelBuild(errLazyIndexYielded)
							return
						}
					}
				}
			}()
		} else {
			close(yieldJoined)
		}
		err = s.createLazyIndex(buildCtx, name, ddl)
		close(stopYield)
		<-yieldJoined
		close(beat)
		if yielded := context.Cause(buildCtx); err != nil && errors.Is(yielded, errLazyIndexYielded) {
			err = yielded
		}
		elapsed := time.Since(started)
		if err != nil {
			if errors.Is(err, errLazyIndexYielded) {
				log.Printf("store_sqlite: lazy index %s yielded to interactive work elapsed=%s", name, elapsed)
				return err
			}
			s.lazyIndex.failures.Add(1)
			s.lazyIndex.lastError.Store(err.Error())
			log.Printf("store_sqlite: lazy index %s build failed elapsed=%s error=%q", name, elapsed, err)
			return err
		}
		s.lazyIndex.builds.Add(1)
		s.lazyIndex.lastBuildNanos.Store(int64(elapsed))
		state.Store(lazyIndexPresent)
		log.Printf("store_sqlite: lazy index %s built elapsed=%s", name, elapsed)
		return nil
	})
	if err != nil {
		s.lazyIndex.deferrals.Add(1)
	}
	return err
}

// createLazyIndex runs ddl. A planner index (plannerStatsIndexProbes) gets its
// sqlite_stat1 row in the same transaction: without one the default cost
// model can prefer it to a more selective index that has no row either
// (edges_by_kind_generation over edges_by_file for a read by file and kind),
// and a connection that loads the new schema loads the row with it.
func (s *Store) createLazyIndex(ctx context.Context, name, ddl string) error {
	if _, planner := plannerStatsIndexProbes[name]; !planner {
		_, err := s.writerDB.ExecContext(ctx, ddl)
		return err
	}
	conn, err := s.writerDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := preparePlannerStatsConn(ctx, conn); err != nil {
		return err
	}
	// Own the transaction's lifetime synchronously under writeMu so a
	// cancellation (yield to an arriving edit) finishes rolling back before
	// writeMu is released to the waiting writer.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ANALYZE `+quoteSQLiteIdentifier(name)); err != nil {
		return fmt.Errorf("analyze %s: %w", name, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}
