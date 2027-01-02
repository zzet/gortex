package store_sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// interruptFirstLoad leaves the files that a process killed during the first
// index leaves, in a directory of their own.
func interruptFirstLoad(t *testing.T) string {
	t.Helper()
	store, path := openTempStore(t)
	store.BeginBulkLoad()
	nodes, edges := bulkFixture(500, 2000)
	store.AddBatch(nodes, edges)
	dst := filepath.Join(t.TempDir(), "killed.sqlite")
	for _, suffix := range []string{"", "-wal", ".first-load"} {
		if err := copyFileDurably(path+suffix, dst+suffix); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func simulateReboot(t *testing.T) {
	t.Helper()
	previous := firstLoadSameBoot
	firstLoadSameBoot = func(string) (bool, error) { return false, nil }
	t.Cleanup(func() { firstLoadSameBoot = previous })
}

func requireFirstLoadMark(t *testing.T, path string, want bool) {
	t.Helper()
	if _, err := os.Stat(firstLoadMarkPath(path)); (err == nil) != want {
		t.Fatalf("first load mark present = %v, want %v (%v)", err == nil, want, err)
	}
}

func TestFirstIndexContinuesAfterTheProcessWasKilled(t *testing.T) {
	path := interruptFirstLoad(t)
	store, err := Open(path, WithRebuild())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if got := store.NodeCount(); got != 500 {
		t.Fatalf("nodes after a restart of the process = %d, want 500", got)
	}
	// The checkpoint loop syncs what the killed process wrote, so a later power
	// cut can't cost the store any more.
	deadline := time.Now().Add(6 * walPressurePollInterval)
	for store.firstLoadMarked.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the checkpoint loop didn't settle the first index")
		}
		time.Sleep(50 * time.Millisecond)
	}
	requireFirstLoadMark(t, path, false)
}

func TestFirstIndexIsRebuiltAfterTheMachineRestarted(t *testing.T) {
	path := interruptFirstLoad(t)
	// The power cut: a page of the store never reached the disk, and neither
	// did the log. SQLite opens such a file without an error.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt(make([]byte, 4096), info.Size()/4096/2*4096); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(file.Close(), os.Remove(path+"-wal")); err != nil {
		t.Fatal(err)
	}
	simulateReboot(t)

	if _, err := Open(path); !errors.Is(err, ErrFirstLoadLost) {
		t.Fatalf("Open without WithRebuild = %v, want ErrFirstLoadLost", err)
	}
	requireFirstLoadMark(t, path, true)

	store, err := Open(path, WithRebuild())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	requireFirstLoadMark(t, path, false)
	if got := store.NodeCount(); got != 0 {
		t.Fatalf("nodes in the rebuilt store = %d, want 0", got)
	}
	var check string
	if err := store.writerDB.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check = %q, %v", check, err)
	}
	store.BeginBulkLoad()
	if store.bulkConn == nil {
		t.Fatal("the rebuilt store doesn't take the fast path of a first index")
	}
}

func TestFinishedFirstIndexSurvivesARestartOfTheMachine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		begin func(*Store)
		end   func(*Store) error
	}{
		{"standalone", (*Store).BeginBulkLoad, (*Store).FlushBulk},
		{"coordinated", func(s *Store) { s.BeginCoordinatedBulkLoad() }, (*Store).EndCoordinatedBulkLoad},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.sqlite")
			store, err := Open(path, WithRebuild())
			if err != nil {
				t.Fatal(err)
			}
			requireFirstLoadMark(t, path, false)
			tc.begin(store)
			requireFirstLoadMark(t, path, true)
			nodes, edges := bulkFixture(500, 2000)
			store.AddBatch(nodes, edges)
			// A settle inside the window must leave the mark alone.
			if err := store.settleFirstLoad(context.Background(), "PASSIVE"); err != nil {
				t.Fatal(err)
			}
			requireFirstLoadMark(t, path, true)
			if err := tc.end(store); err != nil {
				t.Fatal(err)
			}
			requireFirstLoadMark(t, path, false)
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			simulateReboot(t)
			store, err = Open(path, WithRebuild())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if got := store.NodeCount(); got != 500 {
				t.Fatalf("nodes after a restart of the machine = %d, want 500", got)
			}
		})
	}
}

// Only an incomplete index that a restart certainly cut off is thrown away.
func TestUncertainFirstIndexIsKept(t *testing.T) {
	boot, err := firstLoadBootID()
	if err != nil {
		t.Skip(err)
	}
	whole := fmt.Sprintf("%s\n%d\n", boot, currentSchemaVersion)
	type testCase struct {
		name, mark string
		done       bool
		sameErr    error
		report     bool
	}
	cases := []testCase{
		// The note is empty, so an interrupted write of it looks the same.
		{name: "finished", mark: whole, done: true, report: true},
		{name: "unknown boot", mark: fmt.Sprintf("unknown\n%d\n", currentSchemaVersion), report: true},
		{name: "boots can't be compared", mark: whole, sameErr: errors.New("no boot id"), report: true},
		{name: "no mark", mark: "-"},
	}
	for _, end := range []int{0, len(boot) / 2, len(boot), len(boot) + 1, len(boot) + 2, len(whole) - 1} {
		cases = append(cases, testCase{name: fmt.Sprintf("mark torn after %d bytes", end), mark: whole[:end], report: true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := interruptFirstLoad(t)
			var err error
			if tc.mark == "-" {
				err = os.Remove(firstLoadMarkPath(path))
			} else {
				err = os.WriteFile(firstLoadMarkPath(path), []byte(tc.mark), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.done {
				if err := writeFirstLoadFile(firstLoadDonePath(path), ""); err != nil {
					t.Fatal(err)
				}
			}
			simulateReboot(t)
			firstLoadSameBoot = func(string) (bool, error) { return false, tc.sameErr }
			var logged strings.Builder
			output := log.Writer()
			log.SetOutput(&logged)
			store, err := Open(path, WithRebuild())
			log.SetOutput(output)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if got := store.NodeCount(); got != 500 {
				t.Fatalf("nodes = %d, want 500", got)
			}
			if got := strings.Contains(logged.String(), "may be damaged"); got != tc.report {
				t.Fatalf("reported = %v, want %v: %s", got, tc.report, logged.String())
			}
		})
	}
}

func TestLostFirstIndexOfANewerVersionIsKept(t *testing.T) {
	for _, tc := range []struct {
		name string
		// damaged: the store can't tell its own version any more.
		damaged bool
	}{{"readable", false}, {"damaged", true}} {
		t.Run(tc.name, func(t *testing.T) {
			path := interruptFirstLoad(t)
			newer := currentSchemaVersion + 1
			if tc.damaged {
				if err := os.WriteFile(path, bytes.Repeat([]byte("damaged "), 1024), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path + "-wal"); err != nil {
					t.Fatal(err)
				}
			} else {
				db, err := sql.Open("sqlite", path+"?_pragma=wal_autocheckpoint(0)")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", newer)); err != nil {
					t.Fatal(err)
				}
				// Still open, so the newer version is only in the log.
				t.Cleanup(func() { _ = db.Close() })
			}
			boot, err := firstLoadBootID()
			if err != nil {
				t.Skip(err)
			}
			if err := os.WriteFile(firstLoadMarkPath(path), fmt.Appendf(nil, "%s\n%d\n", boot, newer), 0o600); err != nil {
				t.Fatal(err)
			}
			// Nothing reads these here; they stand for files that belong to the store.
			for _, suffix := range []string{".close-progress", ".close-rate"} {
				if err := os.WriteFile(path+suffix, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			contents := func() map[string]string {
				found := map[string]string{}
				for _, suffix := range []string{"", "-wal", ".close-progress", ".close-rate", ".first-load"} {
					if content, err := os.ReadFile(path + suffix); err == nil {
						found[suffix] = string(content)
					}
				}
				return found
			}
			before := contents()
			simulateReboot(t)
			for _, options := range [][]Option{nil, {WithRebuild()}} {
				store, err := Open(path, options...)
				if err == nil {
					_ = store.Close()
					t.Fatal("opened a store of a newer version")
				}
				if tc.damaged && len(options) == 0 {
					if !errors.Is(err, ErrFirstLoadLost) {
						t.Fatalf("error = %v, want ErrFirstLoadLost", err)
					}
				} else if !errors.Is(err, ErrSchemaTooNew) {
					t.Fatalf("error = %v, want ErrSchemaTooNew", err)
				}
				if after := contents(); !maps.Equal(before, after) {
					t.Fatalf("the refused open changed the files of the store (options: %d)", len(options))
				}
			}
		})
	}
}

// Whatever is left of a store when its removal is interrupted must still lead
// to a rebuild, also if the index was complete.
func TestInterruptedRemovalOfAFirstIndexIsRepeated(t *testing.T) {
	path := interruptFirstLoad(t)
	if err := writeFirstLoadFile(firstLoadDonePath(path), ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeStoreFiles(path); err == nil {
		t.Fatal("the removal should have been interrupted")
	}
	simulateReboot(t)
	if state, err := checkFirstLoadMark(path); err != nil || !state.lost {
		t.Fatalf("state = %+v, %v, want a lost store", state, err)
	}
}

// The checkpoint that removes the mark has to copy a page, or SQLite wouldn't
// sync the database file.
func TestSettlingAFirstIndexAlwaysCopiesAPage(t *testing.T) {
	var frames []int
	walCheckpointResultObserver = func(_ string, _ time.Time, _ time.Duration, result walCheckpointResult, _ error) {
		frames = append(frames, int(result.CheckpointedFrames))
	}
	store, path := openTempStore(t)
	t.Cleanup(func() { _ = store.Close(); walCheckpointResultObserver = nil })
	store.stopCheckpointLoop()
	if _, err := store.writerDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := markFirstLoad(path); err != nil {
		t.Fatal(err)
	}
	store.firstLoadMarked.Store(true)
	frames = nil
	if err := store.settleFirstLoad(context.Background(), "PASSIVE"); err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || frames[0] < 1 {
		t.Fatalf("checkpointed frames = %v, want one checkpoint with at least one", frames)
	}
	requireFirstLoadMark(t, path, false)
}

func TestReaderKeepsTheFirstLoadMarkUntilItLeaves(t *testing.T) {
	store, path := openTempStore(t)
	store.stopCheckpointLoop()
	store.BeginBulkLoad()
	nodes, edges := bulkFixture(50, 100)
	store.AddBatch(nodes, edges)
	reader, err := store.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := reader.QueryRow("SELECT COUNT(*) FROM nodes").Scan(&count); err != nil {
		t.Fatal(err)
	}
	store.writeMu.Lock()
	closeErr := store.closeBulkConnectionLocked()
	store.writeMu.Unlock()
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if err := store.settleFirstLoad(context.Background(), "PASSIVE"); !errors.Is(err, errSQLiteCheckpointIncomplete) {
		t.Fatalf("settle beside a reader = %v, want an incomplete checkpoint", err)
	}
	requireFirstLoadMark(t, path, true)
	if err := reader.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := store.settleFirstLoad(context.Background(), "PASSIVE"); err != nil {
		t.Fatal(err)
	}
	requireFirstLoadMark(t, path, false)
}

func TestOnlyAFinishedFirstIndexSaysSo(t *testing.T) {
	previous := firstLoadSameBoot
	t.Cleanup(func() { firstLoadSameBoot = previous })
	flush, end, abort := (*Store).FlushBulk, (*Store).EndCoordinatedBulkLoad, (*Store).AbortCoordinatedBulkLoad
	for _, tc := range []struct {
		name        string
		coordinated bool
		stop        func(*Store) error
		lost        bool
	}{
		{"standalone", false, flush, false},
		{"coordinated", true, end, false},
		{"flush inside a coordinated load", true, flush, true},
		{"aborted", true, abort, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			firstLoadSameBoot = previous
			store, path := openTempStore(t)
			store.stopCheckpointLoop()
			if tc.coordinated {
				store.BeginCoordinatedBulkLoad()
			}
			store.BeginBulkLoad()
			nodes, edges := bulkFixture(50, 100)
			store.AddBatch(nodes, edges)
			// The reader keeps the checkpoint, and with it the sync, from finishing.
			reader, err := store.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			var count int
			if err := reader.QueryRow("SELECT COUNT(*) FROM nodes").Scan(&count); err != nil {
				t.Fatal(err)
			}
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				_ = tc.stop(store)
			}()
			firstLoadSameBoot = func(string) (bool, error) { return false, nil }
			var state firstLoadState
			for done := false; !done && state.doubt == ""; {
				select {
				case <-stopped:
					done = true
				case <-time.After(5 * time.Millisecond):
				}
				state, err = checkFirstLoadMark(path)
			}
			_ = reader.Rollback()
			<-stopped
			if err != nil || !state.marked || state.lost != tc.lost || (state.doubt == "") != tc.lost {
				t.Fatalf("state = %+v, %v, want lost = %v", state, err, tc.lost)
			}
		})
	}
}

func TestNewFirstIndexForgetsAnEarlierEnd(t *testing.T) {
	store, path := openTempStore(t)
	if err := writeFirstLoadFile(firstLoadDonePath(path), ""); err != nil {
		t.Fatal(err)
	}
	store.BeginBulkLoad()
	simulateReboot(t)
	if state, err := checkFirstLoadMark(path); err != nil || !state.lost {
		t.Fatalf("state = %+v, %v, want the running index to count as incomplete", state, err)
	}
}

// A store can also be opened with a file: URI. Its marks lie next to the file,
// and a rebuild removes that file.
func TestFirstIndexOfAStoreOpenedByURI(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "with space # and 100%")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "a store #1 50%.sqlite")
	uri := sqliteDSN(path, "mode=rwc")
	load := func(nodeCount int) *Store {
		t.Helper()
		store, err := Open(uri, WithRebuild())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		store.stopCheckpointLoop()
		if !store.BeginCoordinatedBulkLoad() {
			t.Fatal("the coordinated load was refused")
		}
		nodes, edges := bulkFixture(nodeCount, 100)
		store.AddBatch(nodes, edges)
		requireFirstLoadMark(t, path, true)
		return store
	}

	// The files of a process that was killed during the load.
	store := load(50)
	killed := map[string][]byte{}
	for _, suffix := range []string{"", "-wal", firstLoadMarkSuffix} {
		content, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		killed[suffix] = content
	}
	if err := store.EndCoordinatedBulkLoad(); err != nil {
		t.Fatal(err)
	}
	requireFirstLoadMark(t, path, false)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := removeStoreFiles(uri); err != nil {
		t.Fatal(err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("files left after the removal: %v, %v", left, err)
	}

	for suffix, content := range killed {
		if err := os.WriteFile(path+suffix, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	simulateReboot(t)
	if _, err := Open(uri); !errors.Is(err, ErrFirstLoadLost) {
		t.Fatalf("open after a restart of the machine = %v, want ErrFirstLoadLost", err)
	}
	rebuilt := load(20)
	if got := rebuilt.NodeCount(); got != 20 {
		t.Fatalf("nodes after the rebuild = %d, want the 20 of the new index", got)
	}
}
