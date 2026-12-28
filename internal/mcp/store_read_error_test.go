//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/persistence"
)

// The tests in this file pin the store-failure contract the sidecar change
// introduced: a store that cannot be written fails loudly and leaves the
// in-memory state exactly as it was, a store that cannot be read is reported
// as an error rather than an empty result, and a cache directory that is
// merely fresh still opens an empty, writable store.

func strPtr(s string) *string { return &s }

// TestNotesManager_FailedWriteLeavesTheListUnchanged drives Save / Update /
// Delete against a store that can no longer be written and checks that each
// one reports the failure and leaves the in-memory note list untouched — no
// note that claims to be saved but isn't.
func TestNotesManager_FailedWriteLeavesTheListUnchanged(t *testing.T) {
	cache := tempSidecarDir(t)
	repo := t.TempDir()
	nm := newNotesManager(cache, repo, nil)
	id, err := nm.Save(persistence.NoteEntry{Body: "original", WorkspaceID: "ws"})
	require.NoError(t, err)
	require.Len(t, nm.Query(NoteQueryFilter{}), 1)

	// Break the store the way a vanished volume or a revoked permission
	// would: the handle is closed, so every write errors.
	require.NoError(t, nm.sidecar.Close())

	_, err = nm.Save(persistence.NoteEntry{Body: "never persisted", WorkspaceID: "ws"})
	require.Error(t, err, "Save must report the failed write")
	require.Len(t, nm.Query(NoteQueryFilter{}), 1, "a failed Save must not add to the list")

	_, err = nm.Update(id, strPtr("changed"), nil, nil, nil, nil, nil)
	require.Error(t, err, "Update must report the failed write")
	got, ok := nm.Get(id)
	require.True(t, ok)
	require.Equal(t, "original", got.Body, "a failed Update must not change the list")

	require.Error(t, nm.Delete(id), "Delete must report the failed write")
	_, ok = nm.Get(id)
	require.True(t, ok, "a failed Delete must not drop the note from the list")
}

// TestMemoryManager_FailedWriteLeavesTheListUnchanged is the memories twin of
// the notes case.
func TestMemoryManager_FailedWriteLeavesTheListUnchanged(t *testing.T) {
	cache := tempSidecarDir(t)
	repo := t.TempDir()
	mm := newMemoryManager(cache, repo, nil)
	id, err := mm.Save(persistence.MemoryEntry{Title: "kept", Body: "original", WorkspaceID: "ws"})
	require.NoError(t, err)
	require.Len(t, mm.Query(MemoryQueryFilter{}), 1)

	require.NoError(t, mm.sidecar.Close())

	_, err = mm.Save(persistence.MemoryEntry{Title: "never persisted", Body: "x", WorkspaceID: "ws"})
	require.Error(t, err, "Save must report the failed write")
	require.Len(t, mm.Query(MemoryQueryFilter{}), 1, "a failed Save must not add to the list")

	_, err = mm.Update(id, MemoryPatch{Body: strPtr("changed")})
	require.Error(t, err, "Update must report the failed write")
	got, ok := mm.Get(id)
	require.True(t, ok)
	require.Equal(t, "original", got.Body, "a failed Update must not change the list")

	require.Error(t, mm.Delete(id), "Delete must report the failed write")
	_, ok = mm.Get(id)
	require.True(t, ok, "a failed Delete must not drop the memory from the list")
}

// TestScopeStore_FailedWriteLeavesTheListUnchanged checks that a scope whose
// row could not be written is not added to (or removed from) the in-memory
// registry either.
func TestScopeStore_FailedWriteLeavesTheListUnchanged(t *testing.T) {
	st := newScopeStore(filepath.Join(tempSidecarDir(t), "scopes.json"), nil)
	require.NoError(t, st.put(SavedScope{Name: "kept", Repos: []string{"api"}}))
	require.Len(t, st.list(), 1)

	require.NoError(t, st.sidecar.Close())

	require.Error(t, st.put(SavedScope{Name: "added", Repos: []string{"core"}}),
		"put must report the failed write")
	require.Len(t, st.list(), 1, "a failed put must not add to the scope list")
	require.Equal(t, "kept", st.list()[0].Name)

	removed, err := st.remove("kept")
	require.Error(t, err, "remove must report the failed write")
	require.False(t, removed)
	require.Len(t, st.list(), 1, "a failed remove must not drop the scope")
}

// notebookToolResult runs a notebook handler and hands back the raw tool
// result so the error text can be inspected.
func notebookToolResult(t *testing.T, h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) *mcp.CallToolResult {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := h(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

// TestNotebookTools_ReadFailureIsAnError checks that notebook_list,
// notebook_find and notebook_show report a store that cannot be read instead
// of answering with an empty notebook (or "not found").
func TestNotebookTools_ReadFailureIsAnError(t *testing.T) {
	s, _ := newNotebookTestServer(t)
	created := callNotebookHandler(t, s.handleNotebookSave, map[string]any{
		"title": "kept", "body": "must not look empty",
	})
	id := created["id"].(string)

	// Same failure shape as the manager tests: the store stops answering.
	require.NoError(t, s.notebook.sidecar.Close())

	cases := []struct {
		name string
		h    func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
		args map[string]any
	}{
		{"notebook_list", s.handleNotebookList, map[string]any{}},
		{"notebook_find", s.handleNotebookFind, map[string]any{"query": "kept"}},
		{"notebook_show", s.handleNotebookShow, map[string]any{"id": id}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := notebookToolResult(t, tc.h, tc.args)
			require.True(t, res.IsError, "%s must report the read failure, not an empty result", tc.name)
			require.Contains(t, toolResultText(res), "load notebook",
				"%s must name the read failure", tc.name)
		})
	}
}

// TestFreshCacheDir_OpensEmptyWritableStore checks the other side of the
// error handling: a cache directory with no sidecar yet is not a failure —
// the store creates its file, starts empty, and accepts writes.
func TestFreshCacheDir_OpensEmptyWritableStore(t *testing.T) {
	cache := tempSidecarDir(t)
	repo := t.TempDir()

	nm := newNotesManager(cache, repo, nil)
	require.NoError(t, nm.openErr, "a fresh cache dir is not an open failure")
	require.Empty(t, nm.Query(NoteQueryFilter{}), "a fresh store starts empty")

	id, err := nm.Save(persistence.NoteEntry{Body: "first write", WorkspaceID: "ws"})
	require.NoError(t, err, "a fresh store must be writable")
	got, ok := nm.Get(id)
	require.True(t, ok)
	require.Equal(t, "first write", got.Body)

	// Reopening the same fresh directory reads the write back.
	nm2 := newNotesManager(cache, repo, nil)
	reloaded, ok := nm2.Get(id)
	require.True(t, ok)
	require.Equal(t, "first write", reloaded.Body)
}

// TestFreshCacheDir_NotebookManagerStartsEmptyAndWritable is the notebook
// manager's fresh-directory case: the file is created on demand and the
// manager is immediately writable.
func TestFreshCacheDir_NotebookManagerStartsEmptyAndWritable(t *testing.T) {
	dir := tempNotebookRepo(t)
	nm := newNotebookManager(dir, nil)
	require.NoError(t, nm.openErr, "a fresh repo is not an open failure")
	require.Empty(t, nm.List(), "a fresh notebook starts empty")

	saved, err := nm.Save(notebookEntry{Title: "fresh", Body: "writable"})
	require.NoError(t, err, "a fresh notebook must be writable")
	got, ok, err := nm.GetChecked(saved.ID)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "fresh", got.Title)
}

// blockedRepo returns a repo directory whose .gortex path is a plain file, so
// the sidecar cannot be opened, plus the path that has to be removed to let
// the next open succeed.
func blockedRepo(t *testing.T) (repo, blocker string) {
	t.Helper()
	repo = tempNotebookRepo(t)
	blocker = filepath.Join(repo, ".gortex")
	require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o644))
	return repo, blocker
}

// TestNotebookManager_DeleteReportsTheOpenError checks that Delete surfaces a
// store that never opened like the manager's other methods do, instead of
// reporting a successful delete of something it could not reach.
func TestNotebookManager_DeleteReportsTheOpenError(t *testing.T) {
	repo, _ := blockedRepo(t)
	nm := newNotebookManager(repo, nil)
	require.Error(t, nm.openErr, "the open must have failed for this test to mean anything")

	require.Error(t, nm.Delete("nb-1"), "Delete must report the open error")
}

// TestNotebookManager_RetriesAFailedOpenOnTheNextWrite covers the transient
// first-open failure (another process holding the file during the WAL
// conversion, most common on Windows): the manager recovers on the next write
// rather than staying unwritable until the process restarts.
func TestNotebookManager_RetriesAFailedOpenOnTheNextWrite(t *testing.T) {
	repo, blocker := blockedRepo(t)
	nm := newNotebookManager(repo, nil)
	require.Error(t, nm.openErr)
	_, err := nm.Save(notebookEntry{Title: "while blocked"})
	require.Error(t, err, "a save into an unopenable store must fail")

	// The other process lets go; the very next write should recover.
	require.NoError(t, os.Remove(blocker))
	saved, err := nm.Save(notebookEntry{Title: "after the retry", Body: "x"})
	require.NoError(t, err, "the manager must retry the open and recover")
	got, ok, err := nm.GetChecked(saved.ID)
	require.NoError(t, err)
	require.True(t, ok, "the entry written after the retry must be readable")
	require.Equal(t, "after the retry", got.Title)
}

// TestScopeStore_LazilyReloadsAfterAFailedFirstLoad checks that saved scopes
// are not lost for the life of the process when the store could not be read
// at construction: the next lookup reloads them.
func TestScopeStore_LazilyReloadsAfterAFailedFirstLoad(t *testing.T) {
	tmp := tempSidecarDir(t)
	blocker := filepath.Join(tmp, "cache")
	require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o644))
	scopesPath := filepath.Join(blocker, "scopes.json")
	t.Cleanup(func() {
		_ = persistence.CloseSidecar(persistence.DefaultSidecarPath(blocker))
	})

	st := newScopeStore(scopesPath, nil)
	require.Error(t, st.openErr, "the first open must have failed")
	require.Empty(t, st.list(), "a store that never opened has no scopes to list")

	// The blocker goes away and another writer saves a scope.
	require.NoError(t, os.Remove(blocker))
	require.NoError(t, newScopeStore(scopesPath, nil).put(SavedScope{Name: "backend", Repos: []string{"api"}}))

	got, ok := st.get("backend")
	require.True(t, ok, "a store whose first load failed must reload lazily")
	require.Equal(t, []string{"api"}, got.Repos)
	require.Len(t, st.list(), 1)
}

// TestNotesManager_RetriesAFailedOpenAndReloadsExistingRows covers the reload
// path on notesManager (and open-before-lookup on Update/Delete): an earlier
// stored note reappears once a transient open failure clears.
func TestNotesManager_RetriesAFailedOpenAndReloadsExistingRows(t *testing.T) {
	cache := tempSidecarDir(t)
	repo := t.TempDir()
	// Seed an existing note first.
	seed := newNotesManager(cache, repo, nil)
	existingID, err := seed.Save(persistence.NoteEntry{Body: "earlier note", WorkspaceID: "ws"})
	require.NoError(t, err)
	require.NoError(t, persistence.CloseSidecar(persistence.DefaultSidecarPath(cache)))

	// Block the sidecar path with a directory swap.
	sidecarFile := persistence.DefaultSidecarPath(cache)
	savedSidecar := sidecarFile + ".saved"
	require.NoError(t, os.Rename(sidecarFile, savedSidecar))
	require.NoError(t, os.Mkdir(sidecarFile, 0o755))

	nm := newNotesManager(cache, repo, nil)
	require.Error(t, nm.openErr)
	_, err = nm.Update(existingID, strPtr("blocked"), nil, nil, nil, nil, nil)
	require.Error(t, err, "Update must report the open error instead of not found")
	require.Error(t, nm.Delete(existingID), "Delete must report the open error instead of succeeding")

	// Unblock and verify the next Save retries openLocked and reloads the earlier note.
	require.NoError(t, os.Remove(sidecarFile))
	require.NoError(t, os.Rename(savedSidecar, sidecarFile))
	_, err = nm.Save(persistence.NoteEntry{Body: "after recovery", WorkspaceID: "ws"})
	require.NoError(t, err)
	got, ok := nm.Get(existingID)
	require.True(t, ok, "earlier note must be reloaded after open retry")
	require.Equal(t, "earlier note", got.Body)
}
