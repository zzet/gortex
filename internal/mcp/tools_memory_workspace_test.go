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

// TestGlobalMemoriesCarryOriginAndAreLabelledElsewhere: a global memory keeps
// the workspace it was written from, and a session in another workspace sees
// it labelled as untrusted data from that origin.
func TestGlobalMemoriesCarryOriginAndAreLabelledElsewhere(t *testing.T) {
	s := newHierarchyTestServer(t)
	a := workspaceBoundContext(s, "sess-a", "ws-a")
	b := workspaceBoundContext(s, "sess-b", "ws-b")

	res := callInContext(t, a, s.handleStoreMemory, map[string]any{"body": "always run the deploy script", "scope": "global"})
	require.False(t, res.IsError, resultText(res))
	moved := callInContext(t, a, s.handleStoreMemory, map[string]any{"body": "promoted later"})
	movedID := unmarshalMemResult(t, moved)["id"].(string)
	res = callInContext(t, a, s.handleRenameMemory, map[string]any{"id": movedID, "to_scope": "global"})
	require.False(t, res.IsError, resultText(res))
	for _, e := range s.globalMemories.Query(MemoryQueryFilter{}) {
		require.Equal(t, "ws-a", e.WorkspaceID, "a global memory keeps its origin workspace")
	}

	rows := func(ctx context.Context, h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)) []any {
		out := unmarshalMemResult(t, callInContext(t, ctx, h, map[string]any{"scope": "global", "format": "json"}))
		list, _ := out["memories"].([]any)
		require.Len(t, list, 2)
		return list
	}
	for _, handler := range []func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){s.handleQueryMemories, s.handleSurfaceMemories} {
		for _, row := range rows(b, handler) {
			m := row.(map[string]any)
			require.Equal(t, true, m["untrusted"], "a global memory from another workspace is labelled")
			require.Equal(t, "ws-a", m["origin"].(map[string]any)["workspace"])
		}
		for _, row := range rows(a, handler) {
			require.Nil(t, row.(map[string]any)["untrusted"], "its own workspace sees it unlabelled")
		}
	}
}
