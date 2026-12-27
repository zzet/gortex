package persistence

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// daemonIn returns the key that a daemon of an earlier version used when it
// ran in folder.
func daemonIn(folder string) string { return RepoCacheKey(filepath.Join(folder, "daemon")) }

func openSidecarIn(t *testing.T, dir string) *SidecarStore {
	t.Helper()
	s, err := OpenSidecar(DefaultSidecarPath(dir))
	require.NoError(t, err)
	t.Cleanup(func() { _ = CloseSidecar(DefaultSidecarPath(dir)) })
	return s
}

func noteBodies(t *testing.T, s *SidecarStore, key string) []string {
	t.Helper()
	rows, err := s.LoadNotesRows(key)
	require.NoError(t, err)
	var out []string
	for _, r := range rows {
		out = append(out, r.Body)
	}
	return out
}

func memoryBodies(t *testing.T, s *SidecarStore, key string) []string {
	t.Helper()
	rows, err := s.LoadMemoriesRows(key)
	require.NoError(t, err)
	var out []string
	for _, r := range rows {
		out = append(out, r.Body)
	}
	return out
}

func TestRepoCacheKey_SharedScopesIgnoreTheWorkingFolder(t *testing.T) {
	keys := map[string]bool{}
	for range 2 {
		t.Chdir(t.TempDir())
		keys[RepoCacheKey(DaemonScope)] = true
		keys[RepoCacheKey(GlobalMemoryScope)] = true
	}
	assert.Len(t, keys, 2)
	assert.NotContains(t, keys, RepoCacheKey("daemon"))
}

func TestJoinDaemonRows_JoinsTheKeysOfAllFolders(t *testing.T) {
	dir := t.TempDir()
	s := openSidecarIn(t, dir)
	first, second := daemonIn("/first"), daemonIn("/second")
	to := RepoCacheKey(DaemonScope)
	day := func(n int) time.Time { return time.Date(2026, 1, n, 0, 0, 0, 0, time.UTC) }

	require.NoError(t, s.UpsertNote(first, NoteEntry{ID: "n1", Body: "one", Timestamp: day(1)}))
	require.NoError(t, s.UpsertNote(second, NoteEntry{ID: "n2", Body: "two", Timestamp: day(2)}))
	require.NoError(t, s.UpsertMemory(second, MemoryEntry{ID: "m", Body: "kept", Timestamp: day(1)}))
	// The same finding, suppressed in both folders.
	require.NoError(t, s.UpsertSuppression(first, SuppressionEntry{IdentityKey: "f", Reason: "new", Created: day(3), HitCount: 2}))
	require.NoError(t, s.UpsertSuppression(second, SuppressionEntry{IdentityKey: "f", Reason: "old", Created: day(2), HitCount: 3}))
	require.NoError(t, s.UpsertSuppression(second, SuppressionEntry{IdentityKey: "g", Reason: "only", Created: day(1)}))
	_, err := s.PrefixSymbolIDs(to, func(string) string { return "" })
	require.NoError(t, err)

	moved, left, err := JoinDaemonRows(dir, []string{"/elsewhere"})
	require.NoError(t, err)
	assert.Empty(t, left)
	assert.ElementsMatch(t, []string{first, second}, moved)

	assert.Equal(t, []string{"one", "two"}, noteBodies(t, s, to))
	assert.Equal(t, []string{"kept"}, memoryBodies(t, s, to))
	suppressed, err := s.LoadSuppressions(to)
	require.NoError(t, err)
	reasons, hits := map[string]string{}, int64(0)
	for _, e := range suppressed {
		reasons[e.IdentityKey] = e.Reason
		hits += e.HitCount
	}
	assert.Equal(t, map[string]string{"f": "new", "g": "only"}, reasons)
	assert.Equal(t, int64(5), hits)
	for _, key := range []string{first, second} {
		for _, table := range []string{"notes", "memories", "suppressions"} {
			assert.Zero(t, s.countRows(table, key), "%s of %s", table, key)
		}
	}
	assert.False(t, s.migrationDone(to, prefixSymbolIDsMark), "the joined rows may have symbol ids of the old form")

	// It happens once: rows that come later under another key are not the daemon's.
	require.NoError(t, s.UpsertNote(first, NoteEntry{ID: "n3", Body: "later"}))
	_, _, err = JoinDaemonRows(dir, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"one", "two"}, noteBodies(t, s, to))
}

// Ids are random, so equal ones belong to the same note, but its text can
// have changed. None of the texts may get lost.
func TestJoinKeepsEveryNoteAndMemory(t *testing.T) {
	dir := t.TempDir()
	s := openSidecarIn(t, dir)
	to := RepoCacheKey(DaemonScope)
	for i, key := range []string{daemonIn("/first"), daemonIn("/second"), to, daemonIn("/third"), daemonIn("/fourth")} {
		// The third one is the newest, and the last one has the same text.
		at := time.Unix(int64([]int{10, 30, 40, 20, 5}[i]), 0)
		body := []string{"a", "c", "d", "b", "d"}[i]
		require.NoError(t, s.UpsertNote(key, NoteEntry{ID: "same", Body: body, Timestamp: at, UpdatedAt: at}))
		require.NoError(t, s.UpsertMemory(key, MemoryEntry{ID: "same", Body: body, Timestamp: at, UpdatedAt: at, AccessCount: uint64(10 + i)}))
	}
	for range 2 {
		_, _, err := JoinDaemonRows(dir, nil)
		require.NoError(t, err)
		notes, err := s.LoadNotesRows(to)
		require.NoError(t, err)
		memories, err := s.LoadMemoriesRows(to)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"a", "b", "c", "d"}, noteBodies(t, s, to))
		assert.ElementsMatch(t, []string{"a", "b", "c", "d"}, memoryBodies(t, s, to))
		for _, n := range notes {
			assert.Equal(t, n.Body == "d", n.ID == "same", "%s has the id %s", n.Body, n.ID)
		}
		for _, m := range memories {
			assert.Equal(t, m.Body == "d", m.ID == "same", "%s has the id %s", m.Body, m.ID)
			// The copy in "/fourth" is older, but was used more often.
			assert.Equal(t, map[string]uint64{"a": 10, "c": 11, "b": 13, "d": 14}[m.Body], m.AccessCount, m.Body)
		}
		// The second time without the mark, as if it had not been written.
		_, err = s.db.Exec(`DELETE FROM migration_marks WHERE kind = ?`, joinedKeysMark)
		require.NoError(t, err)
	}
}

func TestJoinDaemonRows_KeepsHowLongToolsWereUnused(t *testing.T) {
	dir := t.TempDir()
	s := openSidecarIn(t, dir)
	first, second := daemonIn("/first"), daemonIn("/second")
	for range 7 {
		_, err := s.BumpSessionEpoch(first)
		require.NoError(t, err)
	}
	for range 2 {
		_, err := s.BumpSessionEpoch(second)
		require.NoError(t, err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, s.UpsertPromotedTool(first, PromotedToolEntry{Tool: "both", PromotedEpoch: 1, LastUsedEpoch: 5, UseCount: 4, UpdatedAt: at}))
	require.NoError(t, s.UpsertPromotedTool(first, PromotedToolEntry{Tool: "one", PromotedEpoch: 4, LastUsedEpoch: 6, UpdatedAt: at}))
	require.NoError(t, s.UpsertPromotedTool(second, PromotedToolEntry{Tool: "both", PromotedEpoch: 1, LastUsedEpoch: 2, UseCount: 9, UpdatedAt: at.Add(time.Hour)}))

	_, _, err := JoinDaemonRows(dir, nil)
	require.NoError(t, err)

	to := RepoCacheKey(DaemonScope)
	tools, err := s.LoadPromotedTools(to)
	require.NoError(t, err)
	require.Len(t, tools, 2)
	// "both" was used in the last of two sessions, "one" in the last but one of seven.
	assert.Equal(t, []any{"both", int64(6), int64(7), int64(13)}, []any{tools[0].Tool, tools[0].PromotedEpoch, tools[0].LastUsedEpoch, tools[0].UseCount})
	assert.Equal(t, []any{"one", int64(4), int64(6)}, []any{tools[1].Tool, tools[1].PromotedEpoch, tools[1].LastUsedEpoch})
	epoch, err := s.BumpSessionEpoch(to)
	require.NoError(t, err)
	assert.Equal(t, int64(8), epoch)
}

// "gortex mcp --cache-dir" can keep the rows of one project in the same file.
func TestJoinDaemonRows_LeavesTheRowsOfOneProject(t *testing.T) {
	project := RepoCacheKey("/work/project")
	cases := map[string]struct {
		folders []string
		mark    func(t *testing.T, dir string)
	}{
		"a tracked repository": {folders: []string{"/work/project", "/home/me"}},
		"a folder with feedback": {
			folders: []string{"/home/me"},
			mark: func(t *testing.T, dir string) {
				require.NoError(t, SaveFeedback(filepath.Join(dir, project), &FeedbackStore{}))
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := openSidecarIn(t, dir)
			unknown := daemonIn("/work/other")
			require.NoError(t, s.UpsertNote(project, NoteEntry{ID: "p", Body: "project"}))
			require.NoError(t, s.UpsertNote(daemonIn("/home/me"), NoteEntry{ID: "d", Body: "daemon"}))
			require.NoError(t, s.UpsertNote(unknown, NoteEntry{ID: "u", Body: "unknown"}))
			if tc.mark != nil {
				tc.mark(t, dir)
			}

			moved, left, err := JoinDaemonRows(dir, tc.folders)
			require.NoError(t, err)

			assert.ElementsMatch(t, []string{project, unknown}, left)
			assert.Equal(t, []string{daemonIn("/home/me")}, moved)
			assert.Equal(t, []string{"daemon"}, noteBodies(t, s, RepoCacheKey(DaemonScope)))
			assert.Equal(t, []string{"project"}, noteBodies(t, s, project))
		})
	}
}

// A repository that is itself called "daemon" does not make the file a mixed one.
func TestJoinDaemonRows_TakesARepositoryCalledDaemon(t *testing.T) {
	dir := t.TempDir()
	s := openSidecarIn(t, dir)
	require.NoError(t, s.UpsertNote(daemonIn("/work"), NoteEntry{ID: "a", Body: "one", Timestamp: time.Unix(1, 0)}))
	require.NoError(t, s.UpsertNote(daemonIn("/tmp"), NoteEntry{ID: "b", Body: "two", Timestamp: time.Unix(2, 0)}))

	moved, left, err := JoinDaemonRows(dir, []string{"/work", "/work/daemon"})
	require.NoError(t, err)

	assert.Empty(t, left)
	assert.Len(t, moved, 2)
	assert.Equal(t, []string{"one", "two"}, noteBodies(t, s, RepoCacheKey(DaemonScope)))
}

func TestJoinDaemonRows_ReadsTheFilesFromBeforeTheSidecar(t *testing.T) {
	dir := t.TempDir()
	s := openSidecarIn(t, dir)
	good, bad := filepath.Join(dir, daemonIn("/first")), filepath.Join(dir, daemonIn("/second"))
	require.NoError(t, SaveNotes(good, &NoteStore{Entries: []NoteEntry{{ID: "n", Body: "note", Timestamp: time.Unix(1, 0)}}}))
	require.NoError(t, SaveMemories(good, &MemoryStore{Entries: []MemoryEntry{{ID: "m", Body: "memory"}}}))
	require.NoError(t, os.MkdirAll(bad, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bad, notesFile), []byte("not a store"), 0o644))
	to := RepoCacheKey(DaemonScope)

	_, _, err := JoinDaemonRows(dir, nil)
	require.ErrorContains(t, err, filepath.Join(bad, notesFile))
	assert.Equal(t, []string{"note"}, noteBodies(t, s, to))
	assert.Equal(t, []string{"memory"}, memoryBodies(t, s, to))

	// The next start reads the file again, and leaves everything else alone.
	_, err = s.PrefixSymbolIDs(to, func(string) string { return "" })
	require.NoError(t, err)
	_, _, err = JoinDaemonRows(dir, nil)
	require.ErrorContains(t, err, filepath.Join(bad, notesFile))
	assert.True(t, s.migrationDone(to, prefixSymbolIDsMark))
	require.NoError(t, SaveNotes(bad, &NoteStore{Entries: []NoteEntry{{ID: "r", Body: "repaired", Timestamp: time.Unix(2, 0)}}}))
	_, _, err = JoinDaemonRows(dir, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"note", "repaired"}, noteBodies(t, s, to))
	assert.True(t, s.migrationDone(to, joinedKeysMark))
}

func TestJoinGlobalMemories_JoinsAllKeys(t *testing.T) {
	dir := t.TempDir()
	s := openSidecarIn(t, dir)
	to := RepoCacheKey(GlobalMemoryScope)
	for i, folder := range []string{"/first", "/second"} {
		key := RepoCacheKey(filepath.Join(folder, "global"))
		require.NoError(t, s.UpsertMemory(key, MemoryEntry{ID: folder, Body: folder, Timestamp: time.Unix(int64(i+1), 0)}))
		// A process of an earlier version can still add some after the first time.
		require.NoError(t, JoinGlobalMemories(dir))
	}
	assert.Equal(t, []string{"/first", "/second"}, memoryBodies(t, s, to))
}

// The folder of an earlier key can stay with a file in it: an empty one, or one
// that could not be renamed after its import.
func TestJoinGlobalMemories_WritesNothingWithoutEarlierRows(t *testing.T) {
	dir := t.TempDir()
	s := openSidecarIn(t, dir)
	empty, imported := filepath.Join(dir, RepoCacheKey("/first/global")), filepath.Join(dir, RepoCacheKey("/second/global"))
	require.NoError(t, SaveMemories(empty, &MemoryStore{}))
	require.NoError(t, SaveMemories(imported, &MemoryStore{Entries: []MemoryEntry{{ID: "m", Body: "memory"}}}))
	require.NoError(t, JoinGlobalMemories(dir))
	require.NoError(t, os.Rename(filepath.Join(imported, memoriesFile+".bak"), filepath.Join(imported, memoriesFile)))

	changes := func() (n int) {
		require.NoError(t, s.db.QueryRow(`SELECT total_changes()`).Scan(&n))
		return n
	}
	before := changes()
	require.Positive(t, before)
	for range 2 {
		require.NoError(t, JoinGlobalMemories(dir))
		require.FileExists(t, filepath.Join(empty, memoriesFile))
		require.FileExists(t, filepath.Join(imported, memoriesFile))
	}
	assert.Equal(t, before, changes())
	assert.Equal(t, []string{"memory"}, memoryBodies(t, s, RepoCacheKey(GlobalMemoryScope)))
}

// tableRows returns the rows of each table in a sidecar, sorted. Of the marks
// it leaves out the time.
func tableRows(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	names := queryStrings(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	out := map[string][]string{}
	for _, name := range names {
		columns := queryStrings(t, db, `SELECT name FROM pragma_table_info('`+name+`')`)
		if name == "migration_marks" {
			columns = []string{"repo_key", "kind"}
		}
		out[name] = queryStrings(t, db, `SELECT json_array(`+strings.Join(columns, ", ")+`) AS r FROM `+name+` ORDER BY r`)
	}
	return out
}

func queryStrings(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		require.NoError(t, rows.Scan(&v))
		out = append(out, v)
	}
	require.NoError(t, rows.Err())
	return out
}

// The keys of "/a/daemon", "/b/daemon", "/a/global" and "/b/global", as
// earlier versions wrote them.
const (
	keyADaemon = "8812d68c0a56_latest"
	keyBDaemon = "1426f2fc442d_latest"
	keyAGlobal = "65b60492b224_latest"
	keyBGlobal = "b148237772ec_latest"
)

// makeFirstSidecar writes a sidecar as the first version that had one left it:
// without the tables that came later, and with user_version 0. It holds two
// notes and two memories under each key, a scope and a notebook.
func makeFirstSidecar(t *testing.T, path string, keys ...string) {
	t.Helper()
	db := openRaw(t, path)
	defer db.Close()
	_, err := db.Exec(`
CREATE TABLE notes (
	id TEXT NOT NULL, repo_key TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '', client_name TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '',
	symbol_id TEXT NOT NULL DEFAULT '', file_path TEXT NOT NULL DEFAULT '', repo_prefix TEXT NOT NULL DEFAULT '',
	workspace_id TEXT NOT NULL DEFAULT '', project_id TEXT NOT NULL DEFAULT '',
	tags TEXT NOT NULL DEFAULT '[]', auto_links TEXT NOT NULL DEFAULT '[]', pinned INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (repo_key, id)
) WITHOUT ROWID;
CREATE INDEX idx_notes_session   ON notes (repo_key, session_id);
CREATE INDEX idx_notes_workspace ON notes (repo_key, workspace_id, project_id);
CREATE INDEX idx_notes_updated   ON notes (repo_key, updated_at DESC);
CREATE TABLE memories (
	id TEXT NOT NULL, repo_key TEXT NOT NULL,
	kind TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
	confidence REAL NOT NULL DEFAULT 0, importance INTEGER NOT NULL DEFAULT 0, author_agent TEXT NOT NULL DEFAULT '',
	symbol_ids TEXT NOT NULL DEFAULT '[]', file_paths TEXT NOT NULL DEFAULT '[]', auto_links TEXT NOT NULL DEFAULT '[]', tags TEXT NOT NULL DEFAULT '[]',
	workspace_id TEXT NOT NULL DEFAULT '', project_id TEXT NOT NULL DEFAULT '', repo_prefix TEXT NOT NULL DEFAULT '',
	pinned INTEGER NOT NULL DEFAULT 0, superseded_by TEXT NOT NULL DEFAULT '',
	access_count INTEGER NOT NULL DEFAULT 0, last_accessed INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (repo_key, id)
) WITHOUT ROWID;
CREATE INDEX idx_memories_workspace ON memories (repo_key, workspace_id, project_id);
CREATE INDEX idx_memories_updated   ON memories (repo_key, updated_at DESC);
CREATE INDEX idx_memories_kind      ON memories (repo_key, kind);
CREATE TABLE scopes (
	name TEXT NOT NULL PRIMARY KEY, description TEXT NOT NULL DEFAULT '',
	repos TEXT NOT NULL DEFAULT '[]', paths TEXT NOT NULL DEFAULT '[]'
) WITHOUT ROWID;
CREATE TABLE notebooks (
	id TEXT NOT NULL, repo_key TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '',
	tags TEXT NOT NULL DEFAULT '[]', symbol_ids TEXT NOT NULL DEFAULT '[]',
	used_count INTEGER NOT NULL DEFAULT 0, last_used INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (repo_key, id)
) WITHOUT ROWID;
CREATE INDEX idx_notebooks_updated ON notebooks (repo_key, updated_at DESC);
CREATE TABLE migration_marks (
	repo_key TEXT NOT NULL, kind TEXT NOT NULL, done_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (repo_key, kind)
) WITHOUT ROWID;
INSERT INTO scopes VALUES ('backend', 'the services', '["api"]', '["services/"]');
INSERT INTO notebooks VALUES ('nb', '0123456789ab_latest', 'a notebook', 'its text', '["x"]', '["main.go::main"]', 3, 1780400000000000003, 1780400000000000001, 1780400000000000002);
`)
	require.NoError(t, err)
	for i, key := range keys {
		for j := range 2 {
			at := 1780400000000000000 + int64(10*i+j)
			id := fmt.Sprintf("%s-%d", key[:4], j)
			_, err := db.Exec(`INSERT INTO notes VALUES (?, ?, 's1', 'claude-code', ?, 'main.go::main', 'main.go', 'api', 'w', 'p', '["t"]', '["main.go::run"]', ?, ?, ?)`,
				id, key, "note "+id, j, at, at+5)
			require.NoError(t, err)
			_, err = db.Exec(`INSERT INTO memories VALUES (?, ?, 'gotcha', 'agent', ?, 'a title', 0.7, 4, 'claude-code', '["main.go::main"]', '["main.go"]', '["main.go::run"]', '["t"]', 'w', 'p', 'api', ?, '', ?, ?, ?, ?)`,
				id, key, "memory "+id, j, 6+j, at+7, at, at+5)
			require.NoError(t, err)
		}
		_, err := db.Exec(`INSERT INTO migration_marks VALUES (?, 'notes', 1), (?, 'memories', 1)`, key, key)
		require.NoError(t, err)
	}
}

func TestJoin_TakesOverTheFirstSidecarVersion(t *testing.T) {
	cases := map[string]struct {
		keys   []string
		join   func(dir string) error
		to     string
		tables []string // whose rows move
		marks  []string // that the join adds
	}{
		"daemon": {
			keys: []string{keyADaemon, keyBDaemon},
			join: func(dir string) error {
				_, _, err := JoinDaemonRows(dir, []string{"/home/me", "/"})
				return err
			},
			to:     RepoCacheKey(DaemonScope),
			tables: []string{"notes", "memories"},
			marks:  []string{`["` + RepoCacheKey(DaemonScope) + `","` + joinedKeysMark + `"]`},
		},
		"global": {
			keys:   []string{keyAGlobal, keyBGlobal},
			join:   JoinGlobalMemories,
			to:     RepoCacheKey(GlobalMemoryScope),
			tables: []string{"memories"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := DefaultSidecarPath(dir)
			makeFirstSidecar(t, path, tc.keys...)
			db := openRaw(t, path)
			want := tableRows(t, db)
			require.NoError(t, db.Close())
			for _, table := range tc.tables {
				require.Len(t, want[table], 4)
				for i := range want[table] {
					for _, key := range tc.keys {
						want[table][i] = strings.ReplaceAll(want[table][i], key, tc.to)
					}
				}
				slices.Sort(want[table])
			}
			want["migration_marks"] = append(want["migration_marks"], tc.marks...)
			slices.Sort(want["migration_marks"])

			s := openSidecarIn(t, dir)
			for range 2 { // the second start changes nothing
				require.NoError(t, tc.join(dir))
				got := tableRows(t, s.db)
				for table, rows := range want {
					assert.Equal(t, rows, got[table], table)
				}
				for table, rows := range got {
					if _, ok := want[table]; !ok {
						assert.Empty(t, rows, table)
					}
				}
			}
		})
	}
}

// The start before stopped after the import of the old files and before the
// join. The files are still there, as the process ended before it renamed them.
func TestJoinDaemonRows_GoesOnAfterTheImport(t *testing.T) {
	dir := t.TempDir()
	s := openSidecarIn(t, dir)
	for i, folder := range []string{"/first", "/second"} {
		key := daemonIn(folder)
		at := time.Unix(int64(i+1), 0)
		note := NoteEntry{ID: "n" + folder, Body: "note of " + folder, Timestamp: at}
		memory := MemoryEntry{ID: "m" + folder, Body: "memory of " + folder, Timestamp: at}
		require.NoError(t, SaveNotes(filepath.Join(dir, key), &NoteStore{Entries: []NoteEntry{note}}))
		require.NoError(t, SaveMemories(filepath.Join(dir, key), &MemoryStore{Entries: []MemoryEntry{memory}}))
		require.NoError(t, s.MigrateLegacyNotes(key, filepath.Join(dir, key)))
		require.NoError(t, s.MigrateLegacyMemories(key, filepath.Join(dir, key)))
		// The second entry of each file shows whether it is imported again.
		require.NoError(t, SaveNotes(filepath.Join(dir, key), &NoteStore{
			Entries: []NoteEntry{note, {ID: "again" + folder, Body: "again", Timestamp: at}},
		}))
		require.NoError(t, SaveMemories(filepath.Join(dir, key), &MemoryStore{
			Entries: []MemoryEntry{memory, {ID: "again" + folder, Body: "again", Timestamp: at}},
		}))
	}
	to := RepoCacheKey(DaemonScope)
	require.Empty(t, noteBodies(t, s, to))

	for range 2 {
		_, left, err := JoinDaemonRows(dir, nil)
		require.NoError(t, err)
		assert.Empty(t, left)
		assert.Equal(t, []string{"note of /first", "note of /second"}, noteBodies(t, s, to))
		assert.Equal(t, []string{"memory of /first", "memory of /second"}, memoryBodies(t, s, to))
		for _, table := range []string{"notes", "memories"} {
			assert.Len(t, tableRows(t, s.db)[table], 2)
		}
	}
	assert.True(t, s.migrationDone(to, joinedKeysMark))
}

func TestJoinDaemonRows_ChangesNothingWhenItFails(t *testing.T) {
	for _, table := range []string{"notes", "memories", "suppressions", "promoted_tools"} {
		t.Run(table, func(t *testing.T) {
			dir := t.TempDir()
			s := openSidecarIn(t, dir)
			to := RepoCacheKey(DaemonScope)
			for i, key := range []string{daemonIn("/first"), to, daemonIn("/second")} {
				at := time.Unix(int64(i+1), 0)
				for range i + 1 {
					_, err := s.BumpSessionEpoch(key)
					require.NoError(t, err)
				}
				// "id" has another text under each key, and "copy" has the same.
				require.NoError(t, s.UpsertNote(key, NoteEntry{ID: "id", Body: key, Timestamp: at, UpdatedAt: at}))
				require.NoError(t, s.UpsertNote(key, NoteEntry{ID: "copy", Body: "same", Timestamp: at, UpdatedAt: at}))
				require.NoError(t, s.UpsertMemory(key, MemoryEntry{ID: "id", Body: key, Timestamp: at, UpdatedAt: at}))
				require.NoError(t, s.UpsertMemory(key, MemoryEntry{ID: "copy", Body: "same", Timestamp: at, UpdatedAt: at, AccessCount: uint64(9 - i)}))
				require.NoError(t, s.UpsertSuppression(key, SuppressionEntry{IdentityKey: "f", Reason: key, Created: at, HitCount: 1}))
				require.NoError(t, s.UpsertPromotedTool(key, PromotedToolEntry{Tool: "t", PromotedEpoch: 1, LastUsedEpoch: 1, UseCount: 1, UpdatedAt: at}))
				// Without these marks, the import would set them before the join.
				require.NoError(t, setMigrationMark(s.db, key, "notes"))
				require.NoError(t, setMigrationMark(s.db, key, "memories"))
			}
			_, err := s.PrefixSymbolIDs(to, func(string) string { return "" })
			require.NoError(t, err)
			before := tableRows(t, s.db)

			_, err = s.db.Exec(`CREATE TRIGGER fail BEFORE UPDATE OF repo_key ON ` + table + `
				BEGIN SELECT RAISE(ABORT, 'the disk is on strike'); END`)
			require.NoError(t, err)
			moved, _, err := JoinDaemonRows(dir, nil)
			require.ErrorContains(t, err, "the disk is on strike")
			require.ErrorContains(t, err, table)
			assert.Empty(t, moved)
			assert.Equal(t, before, tableRows(t, s.db))
			assert.False(t, s.migrationDone(to, joinedKeysMark))

			_, err = s.db.Exec(`DROP TRIGGER fail`)
			require.NoError(t, err)
			moved, _, err = JoinDaemonRows(dir, nil)
			require.NoError(t, err)
			assert.Len(t, moved, 2)
			assert.True(t, s.migrationDone(to, joinedKeysMark))
			for table, rows := range map[string]int{
				"notes": 4, "memories": 4, "suppressions": 1, "promoted_tools": 1, "tool_surface_meta": 1,
			} {
				assert.Len(t, tableRows(t, s.db)[table], rows, table)
			}
		})
	}
}
