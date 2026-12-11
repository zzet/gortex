package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// writeFileHistoryFixture writes one file's edges into several generations
// (a file with a long history, as on the live store) plus other files.
func writeFileHistoryFixture(t *testing.T, s *Store) []int64 {
	t.Helper()
	generations := []int64{0, 3, 4, 5, 6}
	for _, generation := range generations {
		var edges []*graph.Edge
		for f := 0; f < 40; f++ {
			file := fmt.Sprintf("repo/pkg/f%02d.go", f)
			for e := 0; e < 8; e++ {
				edges = append(edges, &graph.Edge{
					From: fmt.Sprintf("%s::S%d", file, e%3), To: fmt.Sprintf("repo/pkg/f%02d.go::T%d", (f+1)%40, e),
					Kind: []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences}[e%2], FilePath: file, Line: e + 1 + int(generation),
				})
			}
		}
		if err := s.AtGeneration(generation).AddBatchChecked(nil, edges); err != nil {
			t.Fatalf("write generation %d: %v", generation, err)
		}
	}
	return generations
}

func renderEndpointRows(rows []graph.EdgeEndpointRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%s|%s|%s|%s", r.From, r.To, r.Kind, r.FilePath))
	}
	sort.Strings(out)
	return out
}

func renderEdgeRows(edges []*graph.Edge) []string {
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%d", e.From, e.To, e.Kind, e.FilePath, e.Line))
	}
	sort.Strings(out)
	return out
}

// The lazy builder creates edges_by_file_generation after Open (never inside
// it), the by-file readers return the same rows before and after it exists,
// and a reader whose index vanished under it (a cold bulk window dropped it)
// falls back to the legacy plan with the same rows.
func TestLazyFileGenerationIndexIsBuiltAfterOpenAndReadsAreIdentical(t *testing.T) {
	prevDelay, prevPoll := lazyIndexInitialDelay, lazyIndexPollInterval
	lazyIndexInitialDelay, lazyIndexPollInterval = 200*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { lazyIndexInitialDelay, lazyIndexPollInterval = prevDelay, prevPoll })

	s, _ := openTempStore(t)
	if s.fileGenerationIndexPresent() && s.LazyIndexStats().Builds == 0 {
		// Open itself must not build it; only the builder may.
		var n int
		_ = s.db.QueryRow(`SELECT count(*) FROM edges`).Scan(&n)
		if n > 0 {
			t.Fatal("Open built edges_by_file_generation over existing rows")
		}
	}
	generations := writeFileHistoryFixture(t, s)
	paths := []string{"repo/pkg/f01.go", "repo/pkg/f07.go", "repo/pkg/missing.go"}

	// Force the legacy form for the reference answer.
	withIndexDropped := func(fn func()) {
		s.writeMu.Lock()
		s.forgetFileGenerationIndex()
		_, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByFileGenerationIndexName)
		s.writeMu.Unlock()
		if err != nil {
			t.Fatalf("drop: %v", err)
		}
		fn()
	}
	legacyEndpoints := map[int64][]string{}
	legacyEdges := map[int64][]string{}
	withIndexDropped(func() {
		for _, g := range generations {
			h := s.AtGeneration(g)
			legacyEndpoints[g] = renderEndpointRows(h.EdgeEndpointsRecordedAt(paths))
			legacyEdges[g] = renderEdgeRows(h.RecordedEdgesAt(paths))
			if len(legacyEndpoints[g]) != 16 || len(legacyEdges[g]) != 16 {
				t.Fatalf("generation %d: legacy read %d/%d rows, want 16", g, len(legacyEndpoints[g]), len(legacyEdges[g]))
			}
		}
	})

	deadline := time.Now().Add(20 * time.Second)
	for !s.fileGenerationIndexPresent() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if st := s.LazyIndexStats(); !st.Present || st.Builds < 1 {
		t.Fatalf("the lazy builder did not build the index: %+v", st)
	}
	for _, g := range generations {
		h := s.AtGeneration(g)
		if got := renderEndpointRows(h.EdgeEndpointsRecordedAt(paths)); !reflect.DeepEqual(got, legacyEndpoints[g]) {
			t.Fatalf("generation %d: pinned endpoints differ:\n got %v\nwant %v", g, got, legacyEndpoints[g])
		}
		if got := renderEdgeRows(h.RecordedEdgesAt(paths)); !reflect.DeepEqual(got, legacyEdges[g]) {
			t.Fatalf("generation %d: pinned full rows differ", g)
		}
	}

	// The index vanishes after a reader cached its presence: the reader falls
	// back instead of returning nothing.
	s.writeMu.Lock()
	_, err := s.writerDB.Exec(`DROP INDEX ` + edgesByFileGenerationIndexName)
	s.writeMu.Unlock()
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if s.fileGenerationIndex.Load() != lazyIndexPresent {
		t.Fatal("presence was not cached")
	}
	if got := renderEdgeRows(s.AtGeneration(4).RecordedEdgesAt(paths)); !reflect.DeepEqual(got, legacyEdges[4]) {
		t.Fatalf("after the index vanished the reader returned %d rows, want %d", len(got), len(legacyEdges[4]))
	}
	if got := renderEndpointRows(s.AtGeneration(5).EdgeEndpointsRecordedAt(paths)); !reflect.DeepEqual(got, legacyEndpoints[5]) {
		t.Fatalf("after the index vanished the endpoint reader returned %d rows", len(got))
	}
}

// TestFileGenerationReadPlansLockedAcrossStatisticsRegimes pins both pinned
// by-file reads to one (file_path, view_gen) seek — never edges_by_file's
// file-only prefix, never a generation scan — under no statistics, the live
// store's rows, and a fresh ANALYZE.
func TestFileGenerationReadPlansLockedAcrossStatisticsRegimes(t *testing.T) {
	s, _ := openTempStore(t)
	writeFileHistoryFixture(t, s)
	s.writeMu.Lock()
	_, err := s.writerDB.Exec(edgesByFileGenerationIndexDDL)
	s.writeMu.Unlock()
	if err != nil {
		t.Fatalf("create index: %v", err)
	}
	assertLocked := func(t *testing.T, ctx context.Context, conn *sql.Conn) {
		t.Helper()
		for _, generation := range []int64{0, 4} {
			for name, prefix := range map[string]string{"endpoints": edgeEndpointsRecordedAtPinnedPrefix, "recorded": recordedEdgesAtPinnedPrefix} {
				q := prefix + inPlaceholders(2) + recordedAtPinnedSuffix
				plan := strings.Join(explainOnConn(t, ctx, conn, q, "repo/pkg/f01.go", "repo/pkg/f02.go", generation), "\n")
				if !strings.Contains(plan, "INDEX "+edgesByFileGenerationIndexName+" (file_path=? AND view_gen=?)") {
					t.Errorf("%s generation %d: not a (file, generation) seek:\n%s", name, generation, plan)
				}
				for _, bad := range []string{"SCAN edges", "edges_by_generation", "edges_by_file (", "edges_by_to"} {
					if strings.Contains(plan, bad) {
						t.Errorf("%s generation %d: plan uses %q:\n%s", name, generation, bad, plan)
					}
				}
			}
		}
	}
	t.Run("no_stats", func(t *testing.T) {
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) { assertLocked(t, ctx, conn) })
	})
	t.Run("live_store_rows", func(t *testing.T) {
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
			if _, err := conn.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatalf("create sqlite_stat1: %v", err)
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM sqlite_stat1`); err != nil {
				t.Fatalf("clear stat rows: %v", err)
			}
			for _, row := range receiverMutationCallStatRows {
				if _, err := conn.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES (?, ?, ?)`, row[0], row[1], row[2]); err != nil {
					t.Fatalf("insert stat row %v: %v", row, err)
				}
			}
			if _, err := conn.ExecContext(ctx, `ANALYZE sqlite_schema`); err != nil {
				t.Fatalf("reload statistics: %v", err)
			}
			assertLocked(t, ctx, conn)
		})
	})
	t.Run("refreshed", func(t *testing.T) {
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
			if _, err := conn.ExecContext(ctx, `DELETE FROM sqlite_stat1`); err != nil {
				t.Fatalf("clear stat rows: %v", err)
			}
			if _, err := conn.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatalf("refresh statistics: %v", err)
			}
			assertLocked(t, ctx, conn)
		})
	})
}

// A current-schema store opens and serves identical by-file rows with and without
// edges_by_file_generation, and the index never moves the schema version: an
// older binary can open the same file (the index is just one more index to
// it), so a binary rollback stays possible.
func TestFileGenerationIndexIsVersionNeutral(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off") // this case controls the index itself
	path := filepath.Join(t.TempDir(), "neutral.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	generations := writeFileHistoryFixture(t, s)
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	paths := []string{"repo/pkg/f01.go", "repo/pkg/f07.go"}
	read := func(withIndex bool) (map[int64][]string, map[int64][]string) {
		t.Helper()
		s, err := Open(path)
		if err != nil {
			t.Fatalf("reopen (index=%v): %v", withIndex, err)
		}
		defer func() { _ = s.Close() }()
		if v, err := readUserVersion(s.writerDB); err != nil || v != currentSchemaVersion {
			t.Fatalf("user_version=%d (err %v), want %d", v, err, currentSchemaVersion)
		}
		if got := s.fileGenerationIndexPresent(); got != withIndex {
			t.Fatalf("index present=%v, want %v", got, withIndex)
		}
		endpoints, edges := map[int64][]string{}, map[int64][]string{}
		for _, g := range generations {
			h := s.AtGeneration(g)
			endpoints[g] = renderEndpointRows(h.EdgeEndpointsRecordedAt(paths))
			edges[g] = renderEdgeRows(h.RecordedEdgesAt(paths))
			if len(edges[g]) != 16 {
				t.Fatalf("generation %d: %d rows, want 16", g, len(edges[g]))
			}
		}
		return endpoints, edges
	}
	endpointsWithout, edgesWithout := read(false)

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	s.writeMu.Lock()
	_, err = s.writerDB.Exec(edgesByFileGenerationIndexDDL)
	s.writeMu.Unlock()
	if err != nil {
		t.Fatalf("create index: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	endpointsWith, edgesWith := read(true)
	if !reflect.DeepEqual(endpointsWith, endpointsWithout) || !reflect.DeepEqual(edgesWith, edgesWithout) {
		t.Fatal("the store serves different rows with the index than without it")
	}
}

// The builder builds edges_by_kind_generation beside edges_by_file_generation,
// and a cold bulk window drops it and clears its cached presence (so no reader
// names it inside the window) until the builder restores it.
func TestLazyKindGenerationIndexIsBuiltAndDroppedByABulkWindow(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off") // this case runs the builder pass itself
	s, _ := openTempStore(t)
	inSchema := func() bool {
		var present bool
		if err := s.db.QueryRow(edgesByFileGenerationIndexPresenceSQL, edgesByKindGenerationIndexName).Scan(&present); err != nil { // the window holds the writer
			t.Fatalf("probe: %v", err)
		}
		return present
	}
	if s.kindGenerationIndexPresent() || inSchema() {
		t.Fatal("Open built edges_by_kind_generation")
	}
	s.buildMissingLazyIndexes(&lazyIndexHold{}, time.Now(), time.Second)
	if !s.kindGenerationIndexPresent() || !s.fileGenerationIndexPresent() {
		t.Fatal("the builder pass did not build both lazy indexes")
	}

	s.BeginBulkLoad()
	if s.kindGenerationIndex.Load() != lazyIndexUnknown {
		t.Fatal("the bulk window kept the cached presence")
	}
	if inSchema() {
		t.Fatal("the bulk window kept edges_by_kind_generation")
	}
	if err := s.buildKindGenerationIndexOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "bulk window open") {
		t.Fatalf("a build inside the bulk window = %v, want it deferred", err)
	}
	if err := s.FlushBulk(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	s.buildMissingLazyIndexes(&lazyIndexHold{}, time.Now(), time.Second)
	if !s.kindGenerationIndexPresent() || !inSchema() {
		t.Fatal("the builder did not restore edges_by_kind_generation after the window")
	}
}

// The edges_by_kind_generation build waits while its owner holds it and while
// the -wal file is over the reclaim threshold, logs the hold when it starts and
// then at most once per lazyIndexHoldLogEvery, runs once the hold ends, and
// runs anyway once a hold has lasted lazyIndexMaxHold. edges_by_file_generation
// is never held.
func TestKindGenerationIndexBuildHold(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off") // this case runs the builder passes itself
	t.Setenv("GORTEX_SQLITE_WAL_RECLAIM_MB", "0") // and sets the reclaim threshold itself
	s, _ := openTempStore(t)
	writeFileHistoryFixture(t, s)
	var logs bulkAdmissionLogBuffer
	prior := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prior) })
	holdLines := func() int {
		return strings.Count(logs.text(), "lazy index "+edgesByKindGenerationIndexName+" build held")
	}
	setThreshold := func(bytes int64) {
		s.walReclaim.update(func(st *WALReclaimStats) { st.ThresholdBytes = bytes })
	}
	drop := func() {
		t.Helper()
		s.writeMu.Lock()
		_, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByKindGenerationIndexName)
		s.writeMu.Unlock()
		if err != nil {
			t.Fatalf("drop: %v", err)
		}
		s.forgetKindGenerationIndex()
	}
	var owner atomic.Bool
	s.SetLazyIndexBuildHold(owner.Load)

	t.Run("owner_hold", func(t *testing.T) {
		t.Cleanup(func() { owner.Store(false) })
		logs.reset()
		drop()
		s.writeMu.Lock()
		s.forgetFileGenerationIndex()
		_, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByFileGenerationIndexName)
		s.writeMu.Unlock()
		if err != nil {
			t.Fatalf("drop: %v", err)
		}
		owner.Store(true)
		var hold lazyIndexHold
		start := time.Now()
		for _, at := range []time.Duration{0, time.Minute, lazyIndexHoldLogEvery - time.Second} {
			s.buildMissingLazyIndexes(&hold, start.Add(at), time.Second)
			if s.kindGenerationIndexPresent() {
				t.Fatalf("built %s into the hold", at)
			}
		}
		if !s.fileGenerationIndexPresent() {
			t.Fatal("the hold kept edges_by_file_generation back too")
		}
		if n := holdLines(); n != 1 || !strings.Contains(logs.text(), "reason=owner_hold") {
			t.Fatalf("hold lines=%d, want 1 with reason=owner_hold:\n%s", n, logs.text())
		}
		s.buildMissingLazyIndexes(&hold, start.Add(lazyIndexHoldLogEvery), time.Second)
		if n := holdLines(); n != 2 {
			t.Fatalf("hold lines=%d after %s, want 2", n, lazyIndexHoldLogEvery)
		}
		owner.Store(false)
		s.buildMissingLazyIndexes(&hold, start.Add(lazyIndexHoldLogEvery+time.Minute), time.Second)
		if !s.kindGenerationIndexPresent() {
			t.Fatal("not built once the hold ended")
		}
	})

	t.Run("wal_over_the_reclaim_threshold_keeps_waiting", func(t *testing.T) {
		logs.reset()
		drop()
		if walFileSize(s.dbPath+"-wal") <= 1 {
			t.Fatal("precondition: the fixture left a -wal file")
		}
		setThreshold(1)
		t.Cleanup(func() { setThreshold(0) })
		var hold lazyIndexHold
		start := time.Now()
		s.buildMissingLazyIndexes(&hold, start, time.Second)
		if s.kindGenerationIndexPresent() || !strings.Contains(logs.text(), "reason=wal_over_reclaim_threshold") {
			t.Fatalf("a -wal over the threshold did not hold the build:\n%s", logs.text())
		}
		// Even past lazyIndexMaxHold, a WAL hold keeps waiting rather than
		// forcing a CREATE INDEX onto an oversized WAL.
		s.buildMissingLazyIndexes(&hold, start.Add(2*lazyIndexMaxHold), time.Second)
		if s.kindGenerationIndexPresent() {
			t.Fatal("WAL hold forced the build past lazyIndexMaxHold")
		}
		setThreshold(1 << 50)
		s.buildMissingLazyIndexes(&hold, start.Add(2*lazyIndexMaxHold+time.Minute), time.Second)
		if !s.kindGenerationIndexPresent() {
			t.Fatal("not built once the -wal was under the threshold")
		}
		if !s.LazyIndexStats().KindGenerationPresent {
			t.Fatal("LazyIndexStats().KindGenerationPresent did not report true after build")
		}
	})

	t.Run("build_lane_busy_and_writer_wanted_hold", func(t *testing.T) {
		logs.reset()
		drop()
		var laneBusy atomic.Bool
		s.SetBuildLaneBusy(laneBusy.Load)
		t.Cleanup(func() { s.SetBuildLaneBusy(nil) })

		laneBusy.Store(true)
		var hold lazyIndexHold
		start := time.Now()
		s.buildMissingLazyIndexes(&hold, start, time.Second)
		s.buildMissingLazyIndexes(&hold, start.Add(2*lazyIndexMaxHold), time.Second)
		if s.kindGenerationIndexPresent() || !strings.Contains(logs.text(), "reason=build_lane_busy") {
			t.Fatalf("build_lane_busy did not hold the build:\n%s", logs.text())
		}
		laneBusy.Store(false)

		logs.reset()
		endWrite := s.AnnounceWrite()
		s.buildMissingLazyIndexes(&hold, start.Add(2*lazyIndexMaxHold+lazyIndexHoldLogEvery), time.Second)
		if s.kindGenerationIndexPresent() || !strings.Contains(logs.text(), "reason=writer_wanted") {
			endWrite()
			t.Fatalf("writer_wanted did not hold the build:\n%s", logs.text())
		}
		endWrite()

		s.buildMissingLazyIndexes(&hold, start.Add(2*lazyIndexMaxHold+2*time.Minute), time.Second)
		if !s.kindGenerationIndexPresent() {
			t.Fatal("not built once interactive work ended")
		}
	})

	t.Run("bounded_owner_hold", func(t *testing.T) {
		logs.reset()
		drop()
		owner.Store(true)
		t.Cleanup(func() { owner.Store(false) })
		var hold lazyIndexHold
		start := time.Now()
		s.buildMissingLazyIndexes(&hold, start, time.Second)
		s.buildMissingLazyIndexes(&hold, start.Add(lazyIndexMaxHold-time.Second), time.Second)
		if s.kindGenerationIndexPresent() {
			t.Fatal("built before the hold reached its bound")
		}
		s.buildMissingLazyIndexes(&hold, start.Add(lazyIndexMaxHold), time.Second)
		if !s.kindGenerationIndexPresent() {
			t.Fatal("a hold past lazyIndexMaxHold still kept the build back")
		}
		if !strings.Contains(logs.text(), "building despite its hold reason=owner_hold") {
			t.Fatalf("the bounded build was not logged:\n%s", logs.text())
		}
	})
}

// TestKindGenerationIndexBuildYieldsToArrivingWrite proves that once
// edges_by_kind_generation starts building, an arriving writer interrupts the
// CREATE INDEX transaction cleanly, rolls it back under writeMu without
// counting a failure, lets the edit proceed promptly, and a subsequent idle
// pass builds the index to completion.
func TestKindGenerationIndexBuildYieldsToArrivingWrite(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	s, _ := openTempStore(t)
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()

	if _, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByKindGenerationIndexName); err != nil {
		t.Fatal(err)
	}
	s.forgetKindGenerationIndex()
	// Seed enough edges so CREATE INDEX stays in flight long enough for the
	// concurrent write to arrive while writeMu is held.
	_, err := s.writerDB.Exec(`
WITH RECURSIVE cnt(i) AS (
	SELECT 0
	UNION ALL
	SELECT i + 1 FROM cnt WHERE i + 1 < 300000
)
INSERT INTO edges(from_id, to_id, kind, file_path, line, meta, view_gen)
SELECT 'f' || i, 't' || (i % 10000), 'CALLS', 'a.go', 1, '{}', i % 4 FROM cnt`)
	if err != nil {
		t.Fatal(err)
	}

	buildErrCh := make(chan error, 1)
	go func() {
		buildErrCh <- s.buildKindGenerationIndexOnce(context.Background())
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !s.writeMu.held() {
		if time.Now().After(deadline) {
			t.Fatal("buildKindGenerationIndexOnce did not acquire writeMu")
		}
		time.Sleep(time.Millisecond)
	}
	writeStart := time.Now()
	if err := s.AddBatchChecked([]*graph.Node{{
		ID: "repo/edit.go::Yielded", Name: "Yielded", Kind: graph.KindFunction,
		FilePath: "repo/edit.go", StartLine: 1, RepoPrefix: "repo",
	}}, nil); err != nil {
		t.Fatalf("concurrent write failed: %v", err)
	}
	writeWait := time.Since(writeStart)

	buildErr := <-buildErrCh
	if !errors.Is(buildErr, errLazyIndexYielded) {
		t.Fatalf("buildKindGenerationIndexOnce err = %v, want %v", buildErr, errLazyIndexYielded)
	}
	if s.kindGenerationIndexPresent() {
		t.Fatal("yielded build left edges_by_kind_generation present")
	}
	if st := s.LazyIndexStats(); st.Failures != 0 || st.KindGenerationPresent {
		t.Fatalf("yielded build counted as failure or present: %+v", st)
	}
	t.Logf("yielded write wait = %s", writeWait.Round(time.Millisecond))

	// Once writes stop, the next pass completes the build cleanly.
	if err := s.buildKindGenerationIndexOnce(context.Background()); err != nil {
		t.Fatalf("follow-up idle build failed: %v", err)
	}
	if !s.LazyIndexStats().KindGenerationPresent {
		t.Fatal("follow-up idle build did not build edges_by_kind_generation")
	}
}

func TestKindGenerationIndexYieldBackoff(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")
	s, _ := openTempStore(t)
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()

	if _, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + edgesByKindGenerationIndexName); err != nil {
		t.Fatal(err)
	}
	s.forgetKindGenerationIndex()

	var attempts int
	var nextErr error
	buildStub := func(context.Context) error {
		attempts++
		return nextErr
	}

	var hold lazyIndexHold
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// First yield backs off for lazyIndexYieldInitialBackoff (2m).
	nextErr = errLazyIndexYielded
	s.buildMissingLazyIndexesWith(&hold, now, lazyIndexPollInterval, buildStub)
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	s.buildMissingLazyIndexesWith(&hold, now.Add(lazyIndexYieldInitialBackoff-time.Second), lazyIndexPollInterval, buildStub)
	if attempts != 1 {
		t.Fatalf("rebuilt before backoff elapsed: attempts = %d", attempts)
	}

	// Second yield doubles to 4m, then 8m, 16m, capped at 30m.
	now = now.Add(lazyIndexYieldInitialBackoff)
	wantBackoffs := []time.Duration{
		4 * time.Minute,
		8 * time.Minute,
		16 * time.Minute,
		lazyIndexYieldMaxBackoff,
		lazyIndexYieldMaxBackoff,
	}
	for i, want := range wantBackoffs {
		prev := attempts
		s.buildMissingLazyIndexesWith(&hold, now, lazyIndexPollInterval, buildStub)
		if attempts != prev+1 {
			t.Fatalf("step %d: expected attempt at backoff boundary", i)
		}
		if hold.yieldBackoff != want {
			t.Fatalf("step %d: yieldBackoff = %s, want %s", i, hold.yieldBackoff, want)
		}
		s.buildMissingLazyIndexesWith(&hold, now.Add(want-time.Second), lazyIndexPollInterval, buildStub)
		if attempts != prev+1 {
			t.Fatalf("step %d: attempted before %s elapsed", i, want)
		}
		now = now.Add(want)
	}

	// A completed build resets the backoff so a future yield starts at 2m again.
	nextErr = nil
	s.buildMissingLazyIndexesWith(&hold, now, lazyIndexPollInterval, buildStub)
	if hold.yieldBackoff != 0 || !hold.yieldUntil.IsZero() {
		t.Fatalf("backoff not reset after success: %+v", hold)
	}
	nextErr = errLazyIndexYielded
	s.buildMissingLazyIndexesWith(&hold, now.Add(time.Minute), lazyIndexPollInterval, buildStub)
	if hold.yieldBackoff != lazyIndexYieldInitialBackoff {
		t.Fatalf("after reset, yieldBackoff = %s, want %s", hold.yieldBackoff, lazyIndexYieldInitialBackoff)
	}
}
