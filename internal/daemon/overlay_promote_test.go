package daemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOverlayManagerPromoteSnapshotAtomicFailure(t *testing.T) {
	m := NewOverlayManager(0)
	workspace := "ws"
	id := m.Register(workspace)
	original := OverlayFile{Path: "a.go", Content: "editor buffer"}
	require.NoError(t, m.Push(id, original, nil))
	files := []OverlayFile{{Path: original.Path, Content: "changed"}, {Path: "b.go", Deleted: true, Content: "invalid"}}
	require.Error(t, m.PromoteSnapshot(t.Context(), "new", files, &workspace))
	require.False(t, m.Has("new"))
	require.Error(t, m.PromoteSnapshot(t.Context(), id, files, nil))

	files[1] = OverlayFile{Path: "b.go", Deleted: true}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, m.PromoteSnapshot(ctx, id, files, nil), context.Canceled)
	other := "other"
	require.ErrorIs(t, m.PromoteSnapshot(t.Context(), id, files, &other), ErrSessionExists)
	got, err := m.Files(id)
	require.NoError(t, err)
	require.Equal(t, map[string]OverlayFile{original.Path: original}, got)

	m.Drop(id)
	require.ErrorIs(t, m.PromoteSnapshot(t.Context(), id, files, nil), ErrSessionNotFound)
	require.False(t, m.Has(id))
}

func TestOverlayManagerPromoteSnapshotActiveBranch(t *testing.T) {
	m := NewOverlayManager(0)
	const id = "editor"
	workspace := "explicit"
	original := OverlayFile{Path: "a.go", Content: "original"}
	unrelated := OverlayFile{Path: "other.go", Content: "unsaved", BaseSHA: "base"}
	require.NoError(t, m.PromoteSnapshot(t.Context(), id, []OverlayFile{original, unrelated}, &workspace))
	_, err := m.Fork(id, ForkOptions{Name: "draft", Activate: true})
	require.NoError(t, err)
	updated := OverlayFile{Path: original.Path, Content: "updated"}
	deleted := OverlayFile{Path: "b.go", Deleted: true}
	require.NoError(t, m.PromoteSnapshot(t.Context(), id, []OverlayFile{updated, deleted}, nil))
	ws, active, err := m.SnapshotFor(id)
	require.NoError(t, err)
	require.Equal(t, workspace, ws)
	require.ElementsMatch(t, []OverlayFile{updated, deleted, unrelated}, active)
	main, err := m.FilesForBranch(id, MainBranchName)
	require.NoError(t, err)
	require.ElementsMatch(t, []OverlayFile{original, unrelated}, main)
}
