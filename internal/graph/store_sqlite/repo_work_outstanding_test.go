package store_sqlite

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func openWorkStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func workRow(t *testing.T, s *Store, prefix string, kind graph.RepoWorkKind) (graph.RepoWork, bool) {
	t.Helper()
	return graph.FindRepoWork(s.RepoWork(prefix), kind)
}

// tableWorkRows reads the durable rows straight from SQLite, bypassing the
// mirror, so a test can tell the two apart.
func tableWorkRows(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM repo_work_outstanding`).Scan(&n); err != nil {
		t.Fatalf("count repo_work_outstanding: %v", err)
	}
	return n
}

func sampleIndexState(prefix string) graph.RepoIndexState {
	return graph.RepoIndexState{
		RepoPrefix: prefix, IndexedSHA: "abc", IndexedAt: 1_700_000_000,
		NodeCount: 3, EdgeCount: 2, ExtractorVersions: `{"go":1}`,
	}
}

// The work-outstanding table is what tells a restart that a repository's
// graph is not what its freshness row claims. Every case here fails today
// because neither the table nor the API exists.
func TestRepoWorkOutstandingStore(t *testing.T) {
	t.Run("begin_keeps_start_and_attempts", func(t *testing.T) {
		s, _ := openWorkStore(t)
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseFirstIndex, StartedAt: 100}); err != nil {
			t.Fatalf("BeginRepoWork: %v", err)
		}
		if err := s.SetRepoWorkAttempts("repo", graph.RepoWorkRetrack, 2); err != nil {
			t.Fatalf("SetRepoWorkAttempts: %v", err)
		}
		// A second start of the same work (indexRepoRaw, then indexCtxRaw)
		// must not reset the start time or the recovery count.
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace, StartedAt: 200}); err != nil {
			t.Fatalf("BeginRepoWork again: %v", err)
		}
		got, ok := workRow(t, s, "repo", graph.RepoWorkRetrack)
		if !ok {
			t.Fatal("re-track row missing after begin")
		}
		if got.Phase != graph.RetrackPhaseReplace || got.StartedAt != 100 || got.Attempts != 2 {
			t.Fatalf("row after second begin = %+v, want phase replace, started 100, attempts 2", got)
		}
	})

	t.Run("one_row_per_kind", func(t *testing.T) {
		s, _ := openWorkStore(t)
		for _, w := range []graph.RepoWork{
			{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack, Phase: graph.RetrackPhaseReplace},
			{RepoPrefix: "repo", Kind: graph.RepoWorkDeferredPasses, Passes: []string{graph.DeferredPassResolve}},
		} {
			if err := s.BeginRepoWork(w); err != nil {
				t.Fatalf("BeginRepoWork(%s): %v", w.Kind, err)
			}
		}
		if rows := s.RepoWork("repo"); len(rows) != 2 {
			t.Fatalf("rows = %+v, want one re-track row and one deferred row", rows)
		}
		if n := tableWorkRows(t, s); n != 2 {
			t.Fatalf("table rows = %d, want 2", n)
		}
	})

	t.Run("publish_turns_retrack_into_deferred", func(t *testing.T) {
		s, _ := openWorkStore(t)
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseFirstIndex}); err != nil {
			t.Fatalf("BeginRepoWork: %v", err)
		}
		deferred := []string{graph.DeferredPassResolve, graph.DeferredPassEnrich, graph.DeferredPassContracts}
		if err := s.PublishRepoIndexState(sampleIndexState("repo"), deferred); err != nil {
			t.Fatalf("PublishRepoIndexState: %v", err)
		}
		if _, found, err := s.GetRepoIndexState("repo"); err != nil || !found {
			t.Fatalf("freshness row after publish: found=%v err=%v", found, err)
		}
		if _, ok := workRow(t, s, "repo", graph.RepoWorkRetrack); ok {
			t.Fatal("publish left the re-track row")
		}
		got, ok := workRow(t, s, "repo", graph.RepoWorkDeferredPasses)
		if !ok {
			t.Fatal("publish of a deferred run recorded no deferred passes")
		}
		want := []string{graph.DeferredPassContracts, graph.DeferredPassEnrich, graph.DeferredPassResolve}
		if !reflect.DeepEqual(got.Passes, want) {
			t.Fatalf("deferred passes = %v, want %v", got.Passes, want)
		}
	})

	t.Run("publish_without_deferred_ends_all_rows", func(t *testing.T) {
		s, _ := openWorkStore(t)
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkDeferredPasses,
			Passes: []string{graph.DeferredPassEnrich}}); err != nil {
			t.Fatalf("seed deferred row: %v", err)
		}
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace}); err != nil {
			t.Fatalf("BeginRepoWork: %v", err)
		}
		// A full index that ran every pass inline replaces the repository:
		// work owed by the content it replaced is owed no more.
		if err := s.PublishRepoIndexState(sampleIndexState("repo"), nil); err != nil {
			t.Fatalf("PublishRepoIndexState: %v", err)
		}
		if rows := s.RepoWork("repo"); len(rows) != 0 {
			t.Fatalf("rows after publish = %+v, want none", rows)
		}
		if n := tableWorkRows(t, s); n != 0 {
			t.Fatalf("table rows after publish = %d, want 0", n)
		}
	})

	t.Run("publish_after_purge_inserts_nothing", func(t *testing.T) {
		s, _ := openWorkStore(t)
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseFirstIndex}); err != nil {
			t.Fatalf("BeginRepoWork: %v", err)
		}
		if err := s.PurgeRepo("repo"); err != nil {
			t.Fatalf("PurgeRepo: %v", err)
		}
		if err := s.PublishRepoIndexState(sampleIndexState("repo"), []string{graph.DeferredPassResolve}); err != nil {
			t.Fatalf("PublishRepoIndexState: %v", err)
		}
		if rows := s.RepoWork("repo"); len(rows) != 0 {
			t.Fatalf("publish after untrack brought rows back: %+v", rows)
		}
		if n := tableWorkRows(t, s); n != 0 {
			t.Fatalf("table rows after untracked publish = %d, want 0", n)
		}
	})

	t.Run("passes_clear_one_at_a_time", func(t *testing.T) {
		s, _ := openWorkStore(t)
		all := []string{graph.DeferredPassResolve, graph.DeferredPassContracts, graph.DeferredPassEnrich}
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkDeferredPasses, Passes: all}); err != nil {
			t.Fatalf("seed deferred row: %v", err)
		}
		for i, pass := range all {
			if err := s.ClearRepoWorkPasses("repo", graph.RepoWorkDeferredPasses, pass); err != nil {
				t.Fatalf("ClearRepoWorkPasses(%s): %v", pass, err)
			}
			remaining := graph.NormalizeRepoWorkPasses(all[i+1:])
			got, ok := workRow(t, s, "repo", graph.RepoWorkDeferredPasses)
			if len(remaining) == 0 {
				if ok {
					t.Fatalf("row survived its last pass: %+v", got)
				}
				continue
			}
			if !ok || !reflect.DeepEqual(got.Passes, remaining) {
				t.Fatalf("after clearing %s: row = %+v (present %v), want passes %v", pass, got, ok, remaining)
			}
		}
		if n := tableWorkRows(t, s); n != 0 {
			t.Fatalf("table rows after the last pass = %d, want 0", n)
		}
	})

	t.Run("mirror_matches_table_after_reopen", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "store.sqlite")
		s, err := Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		want := []graph.RepoWork{
			{RepoPrefix: "", Kind: graph.RepoWorkGlobalPasses, Passes: []string{"a", "b"}, StartedAt: 5},
			{RepoPrefix: "a", Kind: graph.RepoWorkDeferredPasses, Passes: []string{graph.DeferredPassEnrich}, StartedAt: 6},
			{RepoPrefix: "b", Kind: graph.RepoWorkRetrack, Phase: graph.RetrackPhaseReplace, StartedAt: 7},
		}
		for _, w := range want {
			if err := s.BeginRepoWork(w); err != nil {
				t.Fatalf("BeginRepoWork(%+v): %v", w, err)
			}
		}
		if err := s.SetRepoWorkAttempts("b", graph.RepoWorkRetrack, 1); err != nil {
			t.Fatalf("SetRepoWorkAttempts: %v", err)
		}
		want[2].Attempts = 1
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		reopened, err := Open(path)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer reopened.Close()
		if got := reopened.AllRepoWork(); !reflect.DeepEqual(got, want) {
			t.Fatalf("mirror after reopen = %+v, want %+v", got, want)
		}
		if n := tableWorkRows(t, reopened); n != len(want) {
			t.Fatalf("table rows = %d, want %d", n, len(want))
		}
	})

	t.Run("purge_and_orphan_scan", func(t *testing.T) {
		s, _ := openWorkStore(t)
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "gone", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace}); err != nil {
			t.Fatalf("BeginRepoWork: %v", err)
		}
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "", Kind: graph.RepoWorkGlobalPasses,
			Passes: []string{"gone"}}); err != nil {
			t.Fatalf("BeginRepoWork(global): %v", err)
		}
		// A prefix whose only residue is a work row is still an orphan; the
		// workspace row's empty prefix never is.
		orphans := s.OrphanRepoPrefixes(nil)
		if !slices.Contains(orphans, "gone") || slices.Contains(orphans, "") {
			t.Fatalf("orphans = %v, want gone and never the empty prefix", orphans)
		}
		if err := s.PurgeRepo("gone"); err != nil {
			t.Fatalf("PurgeRepo: %v", err)
		}
		if rows := s.RepoWork("gone"); len(rows) != 0 {
			t.Fatalf("mirror kept purged rows: %+v", rows)
		}
		if _, ok := workRow(t, s, "", graph.RepoWorkGlobalPasses); !ok {
			t.Fatal("purging a repository removed the workspace row")
		}
		if n := tableWorkRows(t, s); n != 1 {
			t.Fatalf("table rows after purge = %d, want only the workspace row", n)
		}
	})

	t.Run("rekey_drops_old_rows", func(t *testing.T) {
		s, _ := openWorkStore(t)
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "old", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace}); err != nil {
			t.Fatalf("BeginRepoWork: %v", err)
		}
		// The re-mint re-index has already rebuilt the repository under the
		// new prefix; moving the old row would force a pointless re-track.
		if err := s.RekeyRepoPrefix("old", "new"); err != nil {
			t.Fatalf("RekeyRepoPrefix: %v", err)
		}
		if rows := s.AllRepoWork(); len(rows) != 0 {
			t.Fatalf("rows after rekey = %+v, want none", rows)
		}
		if n := tableWorkRows(t, s); n != 0 {
			t.Fatalf("table rows after rekey = %d, want 0", n)
		}
	})

	t.Run("generation_handles_share_the_mirror", func(t *testing.T) {
		s, _ := openWorkStore(t)
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseReplace}); err != nil {
			t.Fatalf("BeginRepoWork: %v", err)
		}
		for _, handle := range []*Store{s.AtGeneration(0), s.AtGeneration(7)} {
			if _, ok := graph.FindRepoWork(handle.RepoWork("repo"), graph.RepoWorkRetrack); !ok {
				t.Fatalf("generation %d handle does not see the row", handle.ViewGeneration())
			}
		}
		// A derived handle still writes the base row.
		if err := s.AtGeneration(7).EndRepoWork("repo", graph.RepoWorkRetrack); err != nil {
			t.Fatalf("EndRepoWork through a derived handle: %v", err)
		}
		if rows := s.RepoWork("repo"); len(rows) != 0 {
			t.Fatalf("rows after end = %+v, want none", rows)
		}
	})

	t.Run("publish_inside_coordinated_bulk_window", func(t *testing.T) {
		s, _ := openWorkStore(t)
		// The marker is written before the first destructive write, which on
		// a cold start is before the coordinated window opens. The cold probe
		// must not read it as a populated store.
		if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
			Phase: graph.RetrackPhaseFirstIndex}); err != nil {
			t.Fatalf("BeginRepoWork: %v", err)
		}
		if !s.BeginCoordinatedBulkLoad() {
			t.Fatal("a work row made the cold probe refuse the bulk window")
		}
		s.writeMu.Lock()
		pinned := s.bulkConn != nil
		s.writeMu.Unlock()
		if !pinned {
			t.Fatal("coordinated window did not pin the writer")
		}
		if err := s.PublishRepoIndexState(sampleIndexState("repo"), []string{graph.DeferredPassResolve}); err != nil {
			t.Fatalf("PublishRepoIndexState inside the window: %v", err)
		}
		if err := s.EndCoordinatedBulkLoad(); err != nil {
			t.Fatalf("EndCoordinatedBulkLoad: %v", err)
		}
		got, ok := workRow(t, s, "repo", graph.RepoWorkDeferredPasses)
		if !ok || !reflect.DeepEqual(got.Passes, []string{graph.DeferredPassResolve}) {
			t.Fatalf("deferred row after the window = %+v (present %v)", got, ok)
		}
		if _, found, err := s.GetRepoIndexState("repo"); err != nil || !found {
			t.Fatalf("freshness row after the window: found=%v err=%v", found, err)
		}
	})
}

// The read-only side door used by `gortex repos` reports the rows without
// opening the store, and a store that predates the table reports none.
func TestReadRepoWorkOutstanding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseReplace}); err != nil {
		t.Fatalf("BeginRepoWork: %v", err)
	}
	got, err := ReadRepoWorkOutstanding(path)
	if err != nil {
		t.Fatalf("ReadRepoWorkOutstanding: %v", err)
	}
	if _, ok := graph.FindRepoWork(got["repo"], graph.RepoWorkRetrack); !ok {
		t.Fatalf("read-only rows = %+v, want the re-track row", got)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	withRawDB(t, path, func(db *sql.DB) {
		if _, err := db.Exec(`DROP TABLE repo_work_outstanding`); err != nil {
			t.Fatalf("drop table: %v", err)
		}
	})
	got, err = ReadRepoWorkOutstanding(path)
	if err != nil || len(got) != 0 {
		t.Fatalf("store without the table: rows=%v err=%v, want none and no error", got, err)
	}
	missing, err := ReadRepoWorkOutstanding(filepath.Join(t.TempDir(), "absent.sqlite"))
	if err != nil || len(missing) != 0 {
		t.Fatalf("absent store: rows=%v err=%v, want none and no error", missing, err)
	}
}

// A store written by the previous schema gains the table in place and keeps
// its data. The previous version is read from the registry so the test does
// not change when the migration is renumbered.
func TestMigrateSchemaAddsRepoWorkOutstanding(t *testing.T) {
	previous := 0
	found := false
	for _, m := range schemaMigrations {
		if m.version == repoWorkOutstandingSchemaVersion {
			found = true
			if m.rebuild || m.inPlace == nil || !m.preserveAnalysis {
				t.Fatalf("migration v%d = %+v, want an in-place step that preserves analysis", m.version, m)
			}
			break
		}
		previous = m.version
	}
	if !found {
		t.Fatalf("no migration registered at v%d", repoWorkOutstandingSchemaVersion)
	}

	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.SetRepoIndexState(sampleIndexState("repo")); err != nil {
		t.Fatalf("seed freshness row: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	withRawDB(t, path, func(db *sql.DB) {
		useTextEdges(t, db)
		if _, err := db.Exec(`DROP TABLE repo_work_outstanding`); err != nil {
			t.Fatalf("drop table: %v", err)
		}
		if _, err := db.Exec(`PRAGMA user_version = ` + strconv.Itoa(previous)); err != nil {
			t.Fatalf("stamp previous version: %v", err)
		}
	})

	migrated, err := Open(path)
	if err != nil {
		t.Fatalf("open previous-version store: %v", err)
	}
	defer migrated.Close()
	if migrated.NeedsRebuild() {
		t.Fatal("an additive table requested a rebuild")
	}
	if version, err := readUserVersion(migrated.db); err != nil || version != currentSchemaVersion {
		t.Fatalf("user_version = %d (err %v), want %d", version, err, currentSchemaVersion)
	}
	var tables int
	if err := migrated.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'repo_work_outstanding'`).Scan(&tables); err != nil {
		t.Fatalf("probe table: %v", err)
	}
	if tables != 1 {
		t.Fatalf("repo_work_outstanding tables = %d, want 1", tables)
	}
	if _, found, err := migrated.GetRepoIndexState("repo"); err != nil || !found {
		t.Fatalf("freshness row after migration: found=%v err=%v", found, err)
	}
	if err := migrated.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseReplace}); err != nil {
		t.Fatalf("write to the migrated table: %v", err)
	}
}

// A recovery is itself a full index that ends in PublishRepoIndexState. The
// deferred-passes record it writes must keep the recovery count, or a
// repository whose deferred passes kill the process restarts its count on
// every boot and never reaches the bound. An explicit index starts it over.
func TestPublishCarriesRecoveryCount(t *testing.T) {
	s, _ := openWorkStore(t)
	deferred := []string{graph.DeferredPassContracts, graph.DeferredPassResolve}
	if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkDeferredPasses,
		Passes: deferred}); err != nil {
		t.Fatalf("seed deferred row: %v", err)
	}
	if err := s.SetRepoWorkAttempts("repo", graph.RepoWorkDeferredPasses, 2); err != nil {
		t.Fatalf("SetRepoWorkAttempts: %v", err)
	}
	if err := s.BeginRepoWork(graph.RepoWork{RepoPrefix: "repo", Kind: graph.RepoWorkRetrack,
		Phase: graph.RetrackPhaseReplace}); err != nil {
		t.Fatalf("BeginRepoWork: %v", err)
	}
	if err := s.SetRepoWorkAttempts("repo", graph.RepoWorkRetrack, 1); err != nil {
		t.Fatalf("SetRepoWorkAttempts: %v", err)
	}
	if err := s.PublishRepoIndexState(sampleIndexState("repo"), deferred); err != nil {
		t.Fatalf("PublishRepoIndexState: %v", err)
	}
	row, ok := workRow(t, s, "repo", graph.RepoWorkDeferredPasses)
	if !ok || row.Attempts != 2 {
		t.Fatalf("deferred row after publish = %+v (found %v), want the larger count 2 carried", row, ok)
	}
	if err := s.ResetRepoWorkAttempts("repo"); err != nil {
		t.Fatalf("ResetRepoWorkAttempts: %v", err)
	}
	row, _ = workRow(t, s, "repo", graph.RepoWorkDeferredPasses)
	if row.Attempts != 0 {
		t.Fatalf("attempts after an explicit reset = %d, want 0", row.Attempts)
	}
	var stored int
	if err := s.db.QueryRow(`SELECT attempts FROM repo_work_outstanding WHERE repo_prefix = 'repo'`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("table attempts = %d (err %v), want 0", stored, err)
	}
}
