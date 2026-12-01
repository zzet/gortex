package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/persistence"
)

// workspaceBoundContext returns a request context whose session is bound to
// workspace ws.
func workspaceBoundContext(s *Server, sessionID, ws string) context.Context {
	ctx := WithSessionID(context.Background(), sessionID)
	sess := s.sessionFor(ctx)
	sess.mu.Lock()
	sess.scopeResolved = true
	sess.scopeBound = true
	sess.scopeWorkspaceID = ws
	sess.mu.Unlock()
	return ctx
}

func callInContext(t *testing.T, ctx context.Context, h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) *mcp.CallToolResult {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := h(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}

// TestIDAddressedMemoryAndNoteWritesStayInWorkspace: an id that belongs to
// another workspace is not found for update, edit, rename or supersede.
func TestIDAddressedMemoryAndNoteWritesStayInWorkspace(t *testing.T) {
	s := newHierarchyTestServer(t)
	s.notes = newNotesManager("", "")
	memID, err := s.memories.Save(persistence.MemoryEntry{Body: "owned by a", WorkspaceID: "ws-a"})
	require.NoError(t, err)
	noteID, err := s.notes.Save(persistence.NoteEntry{Body: "note of a", WorkspaceID: "ws-a"})
	require.NoError(t, err)

	other := workspaceBoundContext(s, "sess-b", "ws-b")
	for name, res := range map[string]*mcp.CallToolResult{
		"store_memory":  callInContext(t, other, s.handleStoreMemory, map[string]any{"id": memID, "body": "overwritten"}),
		"edit_memory":   callInContext(t, other, s.handleEditMemory, map[string]any{"id": memID, "pattern": "a", "replacement": "b"}),
		"rename_memory": callInContext(t, other, s.handleRenameMemory, map[string]any{"id": memID, "to_scope": "global"}),
		"save_note":     callInContext(t, other, s.handleSaveNote, map[string]any{"id": noteID, "body": "overwritten"}),
	} {
		require.True(t, res.IsError, "%s on another workspace's id must fail", name)
		require.Contains(t, resultText(res), "not found", name)
	}
	_ = callInContext(t, other, s.handleStoreMemory, map[string]any{"body": "new in b", "supersedes": memID})

	mem, ok := s.memories.Get(memID)
	require.True(t, ok)
	require.Equal(t, "owned by a", mem.Body)
	require.Empty(t, mem.SupersededBy, "another workspace cannot supersede the memory")
	note, ok := s.notes.Get(noteID)
	require.True(t, ok)
	require.Equal(t, "note of a", note.Body)

	own := workspaceBoundContext(s, "sess-a", "ws-a")
	res := callInContext(t, own, s.handleStoreMemory, map[string]any{"id": memID, "body": "updated by a"})
	require.False(t, res.IsError, resultText(res))
	res = callInContext(t, own, s.handleSaveNote, map[string]any{"id": noteID, "body": "updated by a"})
	require.False(t, res.IsError, resultText(res))
}
