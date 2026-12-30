package persistence

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// legacyImportCase drives one legacy importer. The legacy store of each
// holds the entries "a" and "b".
type legacyImportCase struct {
	name  string
	table string
	// write puts the valid legacy store under dir; corrupt replaces it.
	write   func(t *testing.T, dir string)
	corrupt func(t *testing.T, dir string)
	// path is what the error has to name.
	path    func(dir string) string
	migrate func(st *SidecarStore, dir string) error
	save    func(st *SidecarStore, id, text string) error
	// load returns the text of every stored entry by id.
	load func(t *testing.T, st *SidecarStore) map[string]string
}

func corruptFile(name string) func(t *testing.T, dir string) {
	return func(t *testing.T, dir string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("not a store"), 0o644))
	}
}

func legacyImportCases() []legacyImportCase {
	importMD := func(id, contents string) (NotebookRow, bool) {
		return NotebookRow{Body: contents}, contents != "not a store"
	}
	return []legacyImportCase{
		{
			name:  "notes",
			table: "notes",
			write: func(t *testing.T, dir string) {
				require.NoError(t, SaveNotes(dir, &NoteStore{Entries: []NoteEntry{{ID: "a", Body: "old a"}, {ID: "b", Body: "old b"}}}))
			},
			corrupt: corruptFile(notesFile),
			path:    func(dir string) string { return filepath.Join(dir, notesFile) },
			migrate: func(st *SidecarStore, dir string) error { return st.MigrateLegacyNotes("rk", dir) },
			save: func(st *SidecarStore, id, text string) error {
				return st.UpsertNote("rk", NoteEntry{ID: id, Body: text})
			},
			load: func(t *testing.T, st *SidecarStore) map[string]string {
				rows, err := st.LoadNotesRows("rk")
				require.NoError(t, err)
				out := map[string]string{}
				for _, r := range rows {
					out[r.ID] = r.Body
				}
				return out
			},
		},
		{
			name:  "memories",
			table: "memories",
			write: func(t *testing.T, dir string) {
				require.NoError(t, SaveMemories(dir, &MemoryStore{Entries: []MemoryEntry{{ID: "a", Body: "old a"}, {ID: "b", Body: "old b"}}}))
			},
			corrupt: corruptFile(memoriesFile),
			path:    func(dir string) string { return filepath.Join(dir, memoriesFile) },
			migrate: func(st *SidecarStore, dir string) error { return st.MigrateLegacyMemories("rk", dir) },
			save: func(st *SidecarStore, id, text string) error {
				return st.UpsertMemory("rk", MemoryEntry{ID: id, Body: text})
			},
			load: func(t *testing.T, st *SidecarStore) map[string]string {
				rows, err := st.LoadMemoriesRows("rk")
				require.NoError(t, err)
				out := map[string]string{}
				for _, r := range rows {
					out[r.ID] = r.Body
				}
				return out
			},
		},
		{
			name:  "scopes",
			table: "scopes",
			write: func(t *testing.T, dir string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "scopes.json"),
					[]byte(`[{"name":"a","description":"old a"},{"name":"b","description":"old b"}]`), 0o644))
			},
			corrupt: corruptFile("scopes.json"),
			path:    func(dir string) string { return filepath.Join(dir, "scopes.json") },
			migrate: func(st *SidecarStore, dir string) error {
				return st.MigrateLegacyScopes(filepath.Join(dir, "scopes.json"))
			},
			save: func(st *SidecarStore, id, text string) error {
				return st.UpsertScope(ScopeRow{Name: id, Description: text})
			},
			load: func(t *testing.T, st *SidecarStore) map[string]string {
				rows, err := st.LoadScopes()
				require.NoError(t, err)
				out := map[string]string{}
				for _, r := range rows {
					out[r.Name] = r.Description
				}
				return out
			},
		},
		{
			name:  "notebook",
			table: "notebooks",
			write: func(t *testing.T, dir string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "a.md"), []byte("old a"), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "b.md"), []byte("old b"), 0o644))
			},
			corrupt: func(t *testing.T, dir string) {
				corruptFile("a.md")(t, dir)
				corruptFile("b.md")(t, dir)
			},
			path:    func(dir string) string { return dir },
			migrate: func(st *SidecarStore, dir string) error { return st.MigrateLegacyNotebook("rk", dir, importMD) },
			save: func(st *SidecarStore, id, text string) error {
				return st.UpsertNotebook("rk", NotebookRow{ID: id, Body: text})
			},
			load: func(t *testing.T, st *SidecarStore) map[string]string {
				rows, err := st.LoadNotebookRows("rk")
				require.NoError(t, err)
				out := map[string]string{}
				for _, r := range rows {
					out[r.ID] = r.Body
				}
				return out
			},
		},
	}
}

// A store that cannot be decoded once is imported as soon as it can be,
// also when the user has saved entries in the meantime. Those win over a
// legacy entry of the same id.
func TestLegacyImport_RepeatsAfterUnreadableStore(t *testing.T) {
	for _, tc := range legacyImportCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.corrupt(t, dir)
			st := openTempSidecar(t)

			require.ErrorContains(t, tc.migrate(st, dir), tc.path(dir))
			require.NoError(t, tc.save(st, "a", "new a"))
			require.NoError(t, tc.save(st, "c", "new c"))

			tc.write(t, dir)
			require.NoError(t, tc.migrate(st, dir))
			assert.Equal(t, map[string]string{"a": "new a", "b": "old b", "c": "new c"}, tc.load(t, st))

			// Done now: a store that shows up again is not read.
			tc.write(t, dir)
			require.NoError(t, st.deleteRowForTest(tc.table, "b"))
			require.NoError(t, tc.migrate(st, dir))
			assert.NotContains(t, tc.load(t, st), "b")
		})
	}
}

// An insert that fails halfway leaves no rows, and the import is repeated.
func TestLegacyImport_IsAtomic(t *testing.T) {
	for _, tc := range legacyImportCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.write(t, dir)
			st := openTempSidecar(t)
			_, err := st.db.Exec(`CREATE TRIGGER refuse_b BEFORE INSERT ON ` + tc.table +
				` WHEN NEW.` + idColumn(tc.table) + ` = 'b' BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
			require.NoError(t, err)

			require.ErrorContains(t, tc.migrate(st, dir), "disk full")
			assert.Empty(t, tc.load(t, st), "a failed import must not leave rows behind")

			_, err = st.db.Exec(`DROP TRIGGER refuse_b`)
			require.NoError(t, err)
			require.NoError(t, tc.migrate(st, dir))
			assert.Equal(t, map[string]string{"a": "old a", "b": "old b"}, tc.load(t, st))
		})
	}
}

// Without a legacy store there is nothing to repeat.
func TestLegacyImport_AbsentStoreIsDone(t *testing.T) {
	for _, tc := range legacyImportCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "absent")
			st := openTempSidecar(t)
			require.NoError(t, tc.migrate(st, dir))

			require.NoError(t, os.MkdirAll(dir, 0o755))
			tc.write(t, dir)
			require.NoError(t, tc.migrate(st, dir))
			assert.Empty(t, tc.load(t, st))
		})
	}
}

// One bad notebook file does not hold back the good ones.
func TestLegacyImport_NotebookKeepsOnlyBadFileDue(t *testing.T) {
	dir := t.TempDir()
	good, bad := filepath.Join(dir, "good.md"), filepath.Join(dir, "bad.md")
	require.NoError(t, os.WriteFile(good, []byte("good"), 0o644))
	require.NoError(t, os.WriteFile(bad, []byte("broken"), 0o644))
	importMD := func(id, contents string) (NotebookRow, bool) {
		return NotebookRow{Body: contents}, contents != "broken"
	}
	st := openTempSidecar(t)

	require.ErrorContains(t, st.MigrateLegacyNotebook("rk", dir, importMD), "bad.md")
	rows, err := st.LoadNotebookRows("rk")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "good", rows[0].ID)
	assert.FileExists(t, good+".bak")
	assert.FileExists(t, bad, "a file that was not imported stays in place")

	require.NoError(t, os.WriteFile(bad, []byte("repaired"), 0o644))
	require.NoError(t, st.MigrateLegacyNotebook("rk", dir, importMD))
	rows, err = st.LoadNotebookRows("rk")
	require.NoError(t, err)
	assert.Len(t, rows, 2)
	_, err = os.Stat(bad)
	assert.True(t, errors.Is(err, os.ErrNotExist))
}

func idColumn(table string) string {
	if table == "scopes" {
		return "name"
	}
	return "id"
}

func (s *SidecarStore) deleteRowForTest(table, id string) error {
	_, err := s.db.Exec(`DELETE FROM `+table+` WHERE `+idColumn(table)+` = ?`, id)
	return err
}
