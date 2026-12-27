package persistence

import (
	"os"
	"path/filepath"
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
	require.NoError(t, s.UpsertSuppression(first, SuppressionEntry{IdentityKey: "f", Reason: "new", Created: day(3)}))
	require.NoError(t, s.UpsertSuppression(second, SuppressionEntry{IdentityKey: "f", Reason: "old", Created: day(2)}))
	require.NoError(t, s.UpsertSuppression(second, SuppressionEntry{IdentityKey: "g", Reason: "only", Created: day(1)}))
	_, err := s.PrefixSymbolIDs(to, func(string) string { return "" })
	require.NoError(t, err)

	left, err := JoinDaemonRows(dir, []string{"/elsewhere"})
	require.NoError(t, err)
	assert.Empty(t, left)

	assert.Equal(t, []string{"one", "two"}, noteBodies(t, s, to))
	assert.Equal(t, []string{"kept"}, memoryBodies(t, s, to))
	suppressed, err := s.LoadSuppressions(to)
	require.NoError(t, err)
	reasons := map[string]string{}
	for _, e := range suppressed {
		reasons[e.IdentityKey] = e.Reason
	}
	assert.Equal(t, map[string]string{"f": "new", "g": "only"}, reasons)
	for _, key := range []string{first, second} {
		for _, table := range []string{"notes", "memories", "suppressions"} {
			assert.Zero(t, s.countRows(table, key), "%s of %s", table, key)
		}
	}
	assert.False(t, s.migrationDone(to, prefixSymbolIDsMark), "the joined rows may have symbol ids of the old form")

	// It happens once: rows that come later under another key are not the daemon's.
	require.NoError(t, s.UpsertNote(first, NoteEntry{ID: "n3", Body: "later"}))
	_, err = JoinDaemonRows(dir, nil)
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
		require.NoError(t, s.UpsertMemory(key, MemoryEntry{ID: "same", Body: body, Timestamp: at, UpdatedAt: at}))
	}
	for range 2 {
		_, err := JoinDaemonRows(dir, nil)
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
	require.NoError(t, s.UpsertPromotedTool(first, PromotedToolEntry{Tool: "both", PromotedEpoch: 1, LastUsedEpoch: 5, UpdatedAt: at}))
	require.NoError(t, s.UpsertPromotedTool(first, PromotedToolEntry{Tool: "one", PromotedEpoch: 4, LastUsedEpoch: 6, UpdatedAt: at}))
	require.NoError(t, s.UpsertPromotedTool(second, PromotedToolEntry{Tool: "both", PromotedEpoch: 1, LastUsedEpoch: 2, UseCount: 9, UpdatedAt: at.Add(time.Hour)}))

	_, err := JoinDaemonRows(dir, nil)
	require.NoError(t, err)

	to := RepoCacheKey(DaemonScope)
	tools, err := s.LoadPromotedTools(to)
	require.NoError(t, err)
	require.Len(t, tools, 2)
	// "both" was used in the last of two sessions, "one" in the last but one of seven.
	assert.Equal(t, []any{"both", int64(6), int64(7), int64(9)}, []any{tools[0].Tool, tools[0].PromotedEpoch, tools[0].LastUsedEpoch, tools[0].UseCount})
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

			left, err := JoinDaemonRows(dir, tc.folders)
			require.NoError(t, err)

			assert.ElementsMatch(t, []string{project, unknown}, left)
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

	left, err := JoinDaemonRows(dir, []string{"/work", "/work/daemon"})
	require.NoError(t, err)

	assert.Empty(t, left)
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

	_, err := JoinDaemonRows(dir, nil)
	require.ErrorContains(t, err, filepath.Join(bad, notesFile))
	assert.Equal(t, []string{"note"}, noteBodies(t, s, to))
	assert.Equal(t, []string{"memory"}, memoryBodies(t, s, to))

	// The next start reads the file again.
	require.NoError(t, SaveNotes(bad, &NoteStore{Entries: []NoteEntry{{ID: "r", Body: "repaired", Timestamp: time.Unix(2, 0)}}}))
	_, err = JoinDaemonRows(dir, nil)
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
