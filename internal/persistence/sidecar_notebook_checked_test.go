package persistence

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSidecar_GetNotebookRowChecked_MissingID pins the "not found" half of
// the checked read: a missing row is a miss, never a read failure, so the
// notebook tools can keep answering "no such entry" without an error.
func TestSidecar_GetNotebookRowChecked_MissingID(t *testing.T) {
	st := openTempSidecar(t)

	_, ok, err := st.GetNotebookRowChecked("rk", "nb-does-not-exist")
	require.NoError(t, err, "a missing id is a miss, not a read failure")
	require.False(t, ok)
}

// TestSidecar_GetNotebookRowChecked_UnreadableStore pins the other half: a
// store that cannot be read is an error, so callers never mistake "could not
// read" for "not there" (the phantom-empty-notebook bug).
func TestSidecar_GetNotebookRowChecked_UnreadableStore(t *testing.T) {
	st := openTempSidecar(t)
	require.NoError(t, st.UpsertNotebook("rk", NotebookRow{ID: "nb-1", Title: "kept"}))
	require.NoError(t, st.Close())

	_, ok, err := st.GetNotebookRowChecked("rk", "nb-1")
	require.Error(t, err, "a closed store must report the read failure")
	require.False(t, ok)
}
