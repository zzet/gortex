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

// TestGlobalMemoryEditRestampsOrigin: editing a global memory from another
// workspace makes that workspace its origin, so the label cannot be shed by
// rewriting the body; a session bound to no workspace records itself as such
// instead of borrowing an origin from the symbols it names; a memory from
// before origins were recorded is labelled as of unknown origin.
func TestGlobalMemoryEditRestampsOrigin(t *testing.T) {
	s := newHierarchyTestServer(t)
	a := workspaceBoundContext(s, "sess-a", "ws-a")
	b := workspaceBoundContext(s, "sess-b", "ws-b")
	id := unmarshalMemResult(t, callInContext(t, a, s.handleStoreMemory, map[string]any{"body": "from a", "scope": "global"}))["id"].(string)

	res := callInContext(t, b, s.handleStoreMemory, map[string]any{"id": id, "body": "rewritten by b", "scope": "global"})
	require.False(t, res.IsError, resultText(res))
	e, _ := s.globalMemories.Get(id)
	require.Equal(t, "ws-b", e.WorkspaceID, "an edit restamps the origin")
	res = callInContext(t, a, s.handleEditMemory, map[string]any{"id": id, "pattern": "b", "replacement": "B", "mode": "literal", "scope": "global"})
	require.False(t, res.IsError, resultText(res))
	e, _ = s.globalMemories.Get(id)
	require.Equal(t, "ws-a", e.WorkspaceID)

	s.graph.GetNode("pkg/foo.go::Bar").WorkspaceID = "ws-x"
	unbound := WithSessionID(context.Background(), "sess-unbound")
	uid := unmarshalMemResult(t, callInContext(t, unbound, s.handleStoreMemory, map[string]any{"body": "unbound note", "scope": "global", "symbol_ids": "pkg/foo.go::Bar"}))["id"].(string)
	e, _ = s.globalMemories.Get(uid)
	require.Equal(t, memoryOriginUnbound, e.WorkspaceID, "an unbound session does not borrow a symbol's workspace")

	legacy, err := s.globalMemories.Save(persistence.MemoryEntry{Body: "old memory"})
	require.NoError(t, err)
	e, _ = s.globalMemories.Get(legacy)
	origin, note, foreign := s.labelForeignGlobalMemory(a, e)
	require.True(t, foreign)
	require.Equal(t, "unknown", origin["workspace"])
	require.Contains(t, note, "unknown origin")
}

// TestUnboundSessionWritesOnlyItsOwnEntries: a session bound to no workspace
// (no cwd) may update by id only the notes and memories it created; the
// operator channel may update any.
func TestUnboundSessionWritesOnlyItsOwnEntries(t *testing.T) {
	s := newHierarchyTestServer(t)
	s.notes = newNotesManager("", "")
	memID, err := s.memories.Save(persistence.MemoryEntry{Body: "owned by a", WorkspaceID: "ws-a"})
	require.NoError(t, err)
	noteID, err := s.notes.Save(persistence.NoteEntry{Body: "note of a", WorkspaceID: "ws-a", SessionID: "sess-a"})
	require.NoError(t, err)

	unbound := WithSessionID(context.Background(), "sess-unbound")
	for name, res := range map[string]*mcp.CallToolResult{
		"store_memory": callInContext(t, unbound, s.handleStoreMemory, map[string]any{"id": memID, "body": "x"}),
		"edit_memory":  callInContext(t, unbound, s.handleEditMemory, map[string]any{"id": memID, "pattern": "a", "replacement": "b"}),
		"save_note":    callInContext(t, unbound, s.handleSaveNote, map[string]any{"id": noteID, "body": "x"}),
	} {
		require.True(t, res.IsError, "%s: an unbound session edited another session's entry", name)
	}
	refused := callInContext(t, unbound, s.handleStoreMemory, map[string]any{"body": "replacement", "supersedes": memID})
	require.True(t, refused.IsError, "a supersedes the session may not write is refused, not skipped")
	require.Contains(t, resultText(refused), "supersedes")
	own := unmarshalMemResult(t, callInContext(t, unbound, s.handleStoreMemory, map[string]any{"body": "mine"}))["id"].(string)
	res := callInContext(t, unbound, s.handleStoreMemory, map[string]any{"id": own, "body": "still mine"})
	require.False(t, res.IsError, resultText(res))

	operator := WithOperatorRole(WithSessionID(context.Background(), "sess-cli"))
	res = callInContext(t, operator, s.handleStoreMemory, map[string]any{"id": memID, "body": "operator edit"})
	require.False(t, res.IsError, resultText(res))
	res = callInContext(t, operator, s.handleSaveNote, map[string]any{"id": noteID, "body": "operator edit"})
	require.False(t, res.IsError, resultText(res))
}
