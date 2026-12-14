package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
)

// cohortTestHandler builds a real-server handler with overlay support and
// a session lookup that knows exactly the given live session ids.
func cohortTestHandler(t *testing.T, live ...string) (*Handler, *gortexmcp.Server, *[]string) {
	t.Helper()
	h, srv := realServerTestHandler(t)
	srv.SetOverlayManager(daemon.NewOverlayManager(30 * time.Minute))
	known := make(map[string]bool, len(live))
	for _, id := range live {
		known[id] = true
	}
	var asked []string
	h.SetSessionLookup(func(id string) bool {
		asked = append(asked, id)
		return known[id]
	})
	return h, srv, &asked
}

// callOverlayTool posts one /v1/tools/<tool> request. An empty session or
// cohort leaves that header off.
func callOverlayTool(t *testing.T, h *Handler, tool, session, cohort, args string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/tools/"+tool, strings.NewReader(`{"arguments":`+args+`}`))
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	if cohort != "" {
		req.Header.Set("X-Gortex-Overlay-Session", cohort)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func pushOverlay(t *testing.T, h *Handler, session, cohort, path string) {
	t.Helper()
	rec := callOverlayTool(t, h, "overlay_push", session, cohort,
		`{"path":"`+path+`","content":"package main\n"}`)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var resp ToolResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.False(t, resp.IsError, "overlay_push must succeed: %+v", resp)
}

func listOverlay(t *testing.T, h *Handler, session, cohort string) string {
	t.Helper()
	rec := callOverlayTool(t, h, "overlay_list", session, cohort, `{}`)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var resp ToolResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Len(t, resp.Content, 1)
	return resp.Content[0].Text
}

func decodeCohortRefusal(t *testing.T, rec *httptest.ResponseRecorder) gortexmcp.StructuredError {
	t.Helper()
	var body gortexmcp.StructuredError
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&body))
	return body
}

// Session B naming the cohort session A uses reaches its own, empty
// bucket: it sees none of A's buffers and its push cannot land in A's.
func TestOverlayCohort_OtherSessionCannotReachIt(t *testing.T) {
	h, srv, _ := cohortTestHandler(t, "session-a", "session-b")

	pushOverlay(t, h, "session-a", "c", "a_only.go")
	require.Contains(t, listOverlay(t, h, "session-a", "c"), "a_only.go")

	assert.NotContains(t, listOverlay(t, h, "session-b", "c"), "a_only.go",
		"session B must not see session A's cohort")

	pushOverlay(t, h, "session-b", "c", "b_only.go")
	aFiles, err := srv.OverlayManager().Files("session-a/c")
	require.NoError(t, err)
	assert.NotContains(t, aFiles, "b_only.go", "session B's push must not land in session A's cohort")
	assert.Contains(t, aFiles, "a_only.go")

	bFiles, err := srv.OverlayManager().Files("session-b/c")
	require.NoError(t, err)
	assert.Contains(t, bFiles, "b_only.go")
	assert.NotContains(t, bFiles, "a_only.go")
	assert.False(t, srv.OverlayManager().Has("c"), "no bare, shared cohort bucket may exist")
}

// One session driving two cohorts keeps them isolated from each other and
// from its own default (no-header) overlay.
func TestOverlayCohort_TwoCohortsInOneSessionStayIsolated(t *testing.T) {
	h, srv, _ := cohortTestHandler(t, "harness")

	pushOverlay(t, h, "harness", "one", "one.go")
	pushOverlay(t, h, "harness", "two", "two.go")

	one, err := srv.OverlayManager().Files("harness/one")
	require.NoError(t, err)
	two, err := srv.OverlayManager().Files("harness/two")
	require.NoError(t, err)
	assert.Contains(t, one, "one.go")
	assert.NotContains(t, one, "two.go")
	assert.Contains(t, two, "two.go")
	assert.NotContains(t, two, "one.go")
	assert.False(t, srv.OverlayManager().Has("harness"), "cohort pushes must not touch the session's own overlay")
}

// Without the header nothing changes: overlay state binds to the bare
// session id, and the session lookup is never consulted.
func TestOverlayCohort_NoHeaderIsUnchanged(t *testing.T) {
	h, srv, asked := cohortTestHandler(t)

	pushOverlay(t, h, "plain-session", "", "plain.go")

	files, err := srv.OverlayManager().Files("plain-session")
	require.NoError(t, err)
	assert.Contains(t, files, "plain.go")
	assert.Empty(t, *asked, "the session lookup gates only cohort requests")
}

// A cohort without any session id is refused with a typed error before
// dispatch, never given a shared un-namespaced bucket.
func TestOverlayCohort_HeaderWithoutSessionRefused(t *testing.T) {
	h, srv, _ := cohortTestHandler(t, "session-a")

	rec := callOverlayTool(t, h, "overlay_push", "", "c", `{"path":"x.go","content":"package main\n"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, gortexmcp.ErrCodeOverlayCohortRequiresSession, decodeCohortRefusal(t, rec).ErrorCode)
	assert.False(t, srv.OverlayManager().Has("c"))
	assert.False(t, srv.OverlayManager().Has("/c"))
}

// A cohort under a session id the server never minted, or one that has
// since expired or ended, is refused with a typed error, and the refusal
// creates neither a session nor overlay state. Every tool-backed /v1
// endpoint applies the same gate.
func TestOverlayCohort_UnknownSessionRefused(t *testing.T) {
	h, srv, asked := cohortTestHandler(t, "session-a")

	rec := callOverlayTool(t, h, "overlay_push", "guessed-session", "c", `{"path":"x.go","content":"package main\n"}`)
	require.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, gortexmcp.ErrCodeOverlayCohortSessionUnknown, decodeCohortRefusal(t, rec).ErrorCode)
	assert.Equal(t, []string{"guessed-session"}, *asked)
	assert.False(t, srv.OverlayManager().Has("guessed-session/c"))
	assert.False(t, srv.OverlayManager().Has("guessed-session"))

	for _, target := range []string{"/v1/processes", "/v1/contracts", "/v1/communities", "/v1/caveats", "/v1/dashboard"} {
		req := httptest.NewRequest(http.MethodGet, target+"?session_id=guessed-session", nil)
		req.Header.Set("X-Gortex-Overlay-Session", "c")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNotFound, rec.Code, "%s body: %s", target, rec.Body.String())
		assert.Equal(t, gortexmcp.ErrCodeOverlayCohortSessionUnknown, decodeCohortRefusal(t, rec).ErrorCode, target)
	}
}

// With no session lookup wired (a surface that mints no MCP sessions)
// every cohort is refused.
func TestOverlayCohort_NoLookupRefusesEveryCohort(t *testing.T) {
	h, srv := realServerTestHandler(t)
	srv.SetOverlayManager(daemon.NewOverlayManager(30 * time.Minute))

	rec := callOverlayTool(t, h, "overlay_push", "any-session", "c", `{"path":"x.go","content":"package main\n"}`)
	require.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
	assert.False(t, srv.OverlayManager().Has("any-session/c"))
}

// Ending a session drops the cohorts it owns, and only those.
func TestOverlayCohort_ReleaseSessionDropsOwnedCohorts(t *testing.T) {
	h, srv, _ := cohortTestHandler(t, "session-a", "session-ab")

	pushOverlay(t, h, "session-a", "", "own.go")
	pushOverlay(t, h, "session-a", "c", "c.go")
	pushOverlay(t, h, "session-a", "d", "d.go")
	pushOverlay(t, h, "session-ab", "c", "other.go")

	srv.ReleaseSession("session-a")

	for _, id := range []string{"session-a", "session-a/c", "session-a/d"} {
		assert.False(t, srv.OverlayManager().Has(id), "%s must end with its session", id)
	}
	assert.True(t, srv.OverlayManager().Has("session-ab/c"), "another session's cohort must survive")
}
