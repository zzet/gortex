package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A deferred tool must be reachable by name on POST /v1/tools/{name} even
// when no router is wired (the default single-machine install).
func TestToolCall_PromotesDeferredToolWithoutRouter(t *testing.T) {
	t.Setenv("GORTEX_LAZY_TOOLS", "1")
	h, srv := realServerTestHandler(t)
	h.SetToolPromoter(srv.EnsureToolPromotedForSession)
	require.Nil(t, srv.MCPServer().GetTool("find_clones"), "test setup: find_clones must start deferred")

	req := httptest.NewRequest(http.MethodPost, "/v1/tools/find_clones", strings.NewReader(`{"arguments":{}}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var resp ToolResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	assert.False(t, resp.IsError, "find_clones must run: %+v", resp)
	assert.NotNil(t, srv.MCPServer().GetTool("find_clones"), "find_clones must be promoted after the call")
}

// Promotion goes through the caller's session surface: a session whose
// policy hides the tool must not promote it as a side effect.
func TestToolCall_RestrictedSessionDoesNotPromoteDeferredTool(t *testing.T) {
	t.Setenv("GORTEX_LAZY_TOOLS", "1")
	h, srv := realServerTestHandler(t)
	h.SetToolPromoter(srv.EnsureToolPromotedForSession)
	require.Nil(t, srv.MCPServer().GetTool("find_clones"), "test setup: find_clones must start deferred")
	srv.NoteSessionToolPolicy("restricted", "facade-v1", "hide")

	req := httptest.NewRequest(http.MethodPost, "/v1/tools/find_clones", strings.NewReader(`{"arguments":{}}`))
	req.Header.Set("Mcp-Session-Id", "restricted")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "tool_not_found")
	assert.Nil(t, srv.MCPServer().GetTool("find_clones"), "a hidden tool must stay unpromoted")
}

// Without a promoter the handler keeps its previous behaviour.
func TestToolCall_NoPromoterLeavesDeferredToolUnreachable(t *testing.T) {
	t.Setenv("GORTEX_LAZY_TOOLS", "1")
	h, srv := realServerTestHandler(t)

	req := httptest.NewRequest(http.MethodPost, "/v1/tools/find_clones", strings.NewReader(`{"arguments":{}}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Nil(t, srv.MCPServer().GetTool("find_clones"))
}

func TestCallToolStrict_PromotesDeferredTool(t *testing.T) {
	t.Setenv("GORTEX_LAZY_TOOLS", "1")
	h, srv := realServerTestHandler(t)
	h.SetToolPromoter(srv.EnsureToolPromotedForSession)
	require.Nil(t, srv.MCPServer().GetTool("find_clones"), "test setup: find_clones must start deferred")

	text, err := h.CallToolStrict(context.Background(), "find_clones", map[string]any{})
	require.NoError(t, err, "text: %s", text)
	assert.NotEmpty(t, text)
	assert.NotNil(t, srv.MCPServer().GetTool("find_clones"), "find_clones must be promoted after the call")
}

func TestCallToolStrict_UnknownToolStillErrors(t *testing.T) {
	h, srv := realServerTestHandler(t)
	h.SetToolPromoter(srv.EnsureToolPromotedForSession)

	_, err := h.CallToolStrict(context.Background(), "no_such_tool", nil)
	require.Error(t, err)
	assert.Equal(t, `tool "no_such_tool" is not registered`, err.Error())
}
