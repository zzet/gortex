//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/persistence"
)

// TestNotesManager_MigratesLegacyGobGz proves a pre-existing
// notes.gob.gz is imported into the sidecar on first manager open and
// the legacy file is renamed to *.bak (never deleted).
func TestNotesManager_MigratesLegacyGobGz(t *testing.T) {
	cache := tempSidecarDir(t)
	repo := "/tmp/migrate-notes-repo"
	legacyDir := persistence.NotesDir(cache, repo)
	require.NoError(t, persistence.SaveNotes(legacyDir, &persistence.NoteStore{
		Entries: []persistence.NoteEntry{
			{ID: "nt-legacy", Body: "legacy note", SessionID: "s1", Pinned: true},
		},
	}))

	nm := newNotesManager(cache, repo, nil)
	require.True(t, nm.HasData(), "legacy note imported")
	got, ok := nm.Get("nt-legacy")
	require.True(t, ok)
	assert.Equal(t, "legacy note", got.Body)
	assert.True(t, got.Pinned)

	// Legacy gob.gz renamed to .bak.
	_, errOrig := os.Stat(filepath.Join(legacyDir, "notes.gob.gz"))
	assert.True(t, os.IsNotExist(errOrig), "legacy notes.gob.gz renamed away")
	_, errBak := os.Stat(filepath.Join(legacyDir, "notes.gob.gz.bak"))
	assert.NoError(t, errBak, ".bak preserved")

	// A fresh manager over the same cache sees the migrated note from
	// the sidecar and does not re-import (idempotent).
	nm2 := newNotesManager(cache, repo, nil)
	assert.Equal(t, 1, nm2.Count())
}

// TestMemoryManager_MigratesLegacyGobGz proves the same for memories.
func TestMemoryManager_MigratesLegacyGobGz(t *testing.T) {
	cache := tempSidecarDir(t)
	repo := "/tmp/migrate-mem-repo"
	legacyDir := persistence.MemoriesDir(cache, repo)
	require.NoError(t, persistence.SaveMemories(legacyDir, &persistence.MemoryStore{
		Entries: []persistence.MemoryEntry{
			{ID: "mem-legacy", Body: "legacy memory", Kind: "invariant", Importance: 5},
		},
	}))

	mm := newMemoryManager(cache, repo, nil)
	out := mm.Query(MemoryQueryFilter{})
	require.Len(t, out, 1)
	assert.Equal(t, "mem-legacy", out[0].ID)
	assert.Equal(t, "invariant", out[0].Kind)

	_, errBak := os.Stat(filepath.Join(legacyDir, "memories.gob.gz.bak"))
	assert.NoError(t, errBak)
}

// TestScopeStore_MigratesLegacyJSON proves a pre-existing scopes.json
// is imported into the sidecar and renamed to *.bak.
func TestScopeStore_MigratesLegacyJSON(t *testing.T) {
	dir := tempSidecarDir(t)
	legacyPath := filepath.Join(dir, "scopes.json")
	require.NoError(t, os.WriteFile(legacyPath,
		[]byte(`[{"name":"backend","description":"be","repos":["api","core"]}]`), 0o644))

	st := newScopeStore(legacyPath, nil)
	got, ok := st.get("backend")
	require.True(t, ok, "legacy scope imported")
	assert.Equal(t, []string{"api", "core"}, got.Repos)

	_, errBak := os.Stat(legacyPath + ".bak")
	assert.NoError(t, errBak, ".bak preserved")

	// A fresh store over the same dir reads from the sidecar.
	st2 := newScopeStore(legacyPath, nil)
	_, ok = st2.get("backend")
	assert.True(t, ok)
}

// TestNotebookManager_MigratesLegacyMarkdown proves pre-existing
// <repo>/.gortex/notebook/<id>.md files are imported into the sidecar
// and renamed to *.bak.
func TestNotebookManager_MigratesLegacyMarkdown(t *testing.T) {
	repo := tempNotebookRepo(t)
	mdDir := filepath.Join(repo, ".gortex", "notebook")
	require.NoError(t, os.MkdirAll(mdDir, 0o755))
	md := notebookMarshal(notebookEntry{
		ID:    "nbold",
		Title: "legacy nb",
		Tags:  []string{"design"},
		Body:  "legacy body\n",
	})
	require.NoError(t, os.WriteFile(filepath.Join(mdDir, "nbold.md"), []byte(md), 0o644))

	nm := newNotebookManager(repo, nil)
	got, ok := nm.Get("nbold")
	require.True(t, ok, "legacy markdown entry imported")
	assert.Equal(t, "legacy nb", got.Title)
	assert.Contains(t, got.Body, "legacy body")
	assert.Equal(t, []string{"design"}, got.Tags)

	_, errBak := os.Stat(filepath.Join(mdDir, "nbold.md.bak"))
	assert.NoError(t, errBak, ".bak preserved")
}

// TestNotebookManager_PersistsAcrossRestart proves notebook entries
// survive a manager restart (the sidecar is the durable store).
func TestNotebookManager_PersistsAcrossRestart(t *testing.T) {
	repo := tempNotebookRepo(t)
	nm1 := newNotebookManager(repo, nil)
	saved, err := nm1.Save(notebookEntry{Title: "t1", Body: "b1", Tags: []string{"x"}})
	require.NoError(t, err)

	nm2 := newNotebookManager(repo, nil)
	got, ok := nm2.Get(saved.ID)
	require.True(t, ok, "entry survives a manager restart via the sidecar")
	assert.Equal(t, "t1", got.Title)
	assert.Equal(t, "b1", got.Body)
}

// A legacy store that could not be imported is reported in the log and
// imported once it can be read again.
func TestInitMemories_LegacyImportFailureIsLoggedAndRepeated(t *testing.T) {
	cache := tempSidecarDir(t)
	repo := "/tmp/migrate-memories-broken"
	legacyDir := persistence.MemoriesDir(cache, repo)
	require.NoError(t, os.MkdirAll(legacyDir, 0o755))
	require.NoError(t, persistence.SaveMemories(legacyDir, &persistence.MemoryStore{
		Entries: []persistence.MemoryEntry{{ID: "mem-legacy", Body: "legacy memory"}},
	}))
	files, err := os.ReadDir(legacyDir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	legacy := filepath.Join(legacyDir, files[0].Name())
	valid, err := os.ReadFile(legacy)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(legacy, []byte("damaged"), 0o644))

	core, logs := observer.New(zap.WarnLevel)
	(&Server{logger: zap.New(core)}).InitMemories(cache, repo)
	var logged []string
	for _, entry := range logs.All() {
		logged = append(logged, fmt.Sprint(entry.ContextMap()["error"]))
	}
	require.Len(t, logged, 1)
	assert.Contains(t, logged[0], legacy)

	require.NoError(t, os.WriteFile(legacy, valid, 0o644))
	core, logs = observer.New(zap.WarnLevel)
	mm := newMemoryManager(cache, repo, zap.New(core))
	assert.Empty(t, logs.All())
	assert.True(t, mm.HasData(), "the repaired store is imported on the next start")
}

// When the first open fails, the retried open runs the import. A failed
// import there is logged and repeated like one at the start, and the note
// saved in the meantime does not stop the repeat.
func TestNotesManager_LegacyImportFailureAfterARetriedOpenIsRepeated(t *testing.T) {
	cache := tempSidecarDir(t)
	repo := "/tmp/migrate-notes-retried-open"
	legacyDir := persistence.NotesDir(cache, repo)
	require.NoError(t, os.MkdirAll(legacyDir, 0o755))
	require.NoError(t, persistence.SaveNotes(legacyDir, &persistence.NoteStore{
		Entries: []persistence.NoteEntry{{ID: "note-legacy", Body: "legacy note"}},
	}))
	files, err := os.ReadDir(legacyDir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	legacy := filepath.Join(legacyDir, files[0].Name())
	valid, err := os.ReadFile(legacy)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(legacy, []byte("damaged"), 0o644))

	// A directory in the way of the store file makes the first open fail.
	blocker := persistence.DefaultSidecarPath(cache)
	require.NoError(t, os.Mkdir(blocker, 0o755))
	core, logs := observer.New(zap.WarnLevel)
	nm := newNotesManager(cache, repo, zap.New(core))
	require.Error(t, nm.openErr, "the first open must have failed")
	require.Zero(t, logs.FilterMessage(legacyImportFailedMsg).Len())

	require.NoError(t, os.Remove(blocker))
	saved, err := nm.Save(persistence.NoteEntry{Body: "new note"})
	require.NoError(t, err)
	failed := logs.FilterMessage(legacyImportFailedMsg).All()
	require.Len(t, failed, 1)
	assert.Contains(t, fmt.Sprint(failed[0].ContextMap()["error"]), legacy)

	require.NoError(t, os.WriteFile(legacy, valid, 0o644))
	nm = newNotesManager(cache, repo, nil)
	_, ok := nm.Get("note-legacy")
	assert.True(t, ok, "the repaired store is imported on the next start")
	_, ok = nm.Get(saved)
	assert.True(t, ok, "the note saved in the meantime is kept")
}
