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

	for _, target := range cohortGatedGETEndpoints {
		req := httptest.NewRequest(http.MethodGet, target+"?session_id=guessed-session", nil)
		req.Header.Set("X-Gortex-Overlay-Session", "c")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNotFound, rec.Code, "%s body: %s", target, rec.Body.String())
		assert.Equal(t, gortexmcp.ErrCodeOverlayCohortSessionUnknown, decodeCohortRefusal(t, rec).ErrorCode, target)
	}
}

// cohortGatedGETEndpoints are the tool-backed GET /v1 endpoints that run
// the cohort gate (besides POST /v1/tools/<name>).
var cohortGatedGETEndpoints = []string{
	"/v1/processes", "/v1/contracts", "/v1/contracts/validate", "/v1/communities", "/v1/caveats", "/v1/dashboard",
}

// The 400 path (a cohort with no session id) applies on every tool-backed
// endpoint, not only /v1/tools, and never consults the session lookup.
func TestOverlayCohort_HeaderWithoutSessionRefusedOnEveryEndpoint(t *testing.T) {
	h, _, asked := cohortTestHandler(t, "session-a")

	for _, target := range cohortGatedGETEndpoints {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("X-Gortex-Overlay-Session", "c")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s body: %s", target, rec.Body.String())
		assert.Equal(t, gortexmcp.ErrCodeOverlayCohortRequiresSession, decodeCohortRefusal(t, rec).ErrorCode, target)
	}
	assert.Empty(t, *asked)
}

// A cohort name containing the separator, or otherwise outside the cohort
// name pattern, is refused before dispatch, so ("session-a", "b/x") can
// never share a key with a cohort of a session named "session-a/b". A
// valid name up to 64 characters is accepted.
func TestOverlayCohort_InvalidNameRefused(t *testing.T) {
	h, srv, _ := cohortTestHandler(t, "session-a")

	for _, cohort := range []string{"b/x", "/x", "x/", ".hidden", "..", "has space", strings.Repeat("c", 65)} {
		rec := callOverlayTool(t, h, "overlay_push", "session-a", cohort, `{"path":"x.go","content":"package main\n"}`)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%q body: %s", cohort, rec.Body.String())
		assert.Equal(t, gortexmcp.ErrCodeOverlayCohortInvalid, decodeCohortRefusal(t, rec).ErrorCode, cohort)
		assert.False(t, srv.OverlayManager().Has("session-a/"+cohort), cohort)
	}
	for _, target := range cohortGatedGETEndpoints {
		req := httptest.NewRequest(http.MethodGet, target+"?session_id=session-a", nil)
		req.Header.Set("X-Gortex-Overlay-Session", "b/x")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s body: %s", target, rec.Body.String())
		assert.Equal(t, gortexmcp.ErrCodeOverlayCohortInvalid, decodeCohortRefusal(t, rec).ErrorCode, target)
	}

	for _, cohort := range []string{"ci-1.2_x", strings.Repeat("c", 64)} {
		pushOverlay(t, h, "session-a", cohort, "ok.go")
		assert.True(t, srv.OverlayManager().Has("session-a/"+cohort), cohort)
	}
}

// The /v1/overlay/sessions routes are bound to a session id and take no
// cohort: an id containing "/" (including an escaped %2F, which ServeMux
// decodes inside one path segment) is refused with 400 and neither reads,
// writes, creates nor drops `<session-id>/<cohort>` state.
func TestOverlayREST_RejectsCohortShapedSessionID(t *testing.T) {
	h, srv, _ := cohortTestHandler(t, "session-a")
	om := srv.OverlayManager()
	h.SetOverlayManager(om) // the daemon shares one manager between /v1 and MCP
	pushOverlay(t, h, "session-a", "c", "secret.go")

	for _, tc := range []struct{ method, target, body string }{
		{http.MethodGet, "/v1/overlay/sessions/session-a%2Fc/files", ""},
		{http.MethodPut, "/v1/overlay/sessions/session-a%2Fc/files", `{"path":"planted.go","content":"package main\n"}`},
		{http.MethodDelete, "/v1/overlay/sessions/session-a%2Fc/files", `{"path":"secret.go"}`},
		{http.MethodDelete, "/v1/overlay/sessions/session-a%2Fc", ""},
		{http.MethodPost, "/v1/overlay/sessions", `{"session_id":"unknown-session/c"}`},
		{http.MethodPost, "/v1/overlay/sessions", `{"session_id":"session-a/d"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s %s body: %s", tc.method, tc.target, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "secret.go", "%s %s", tc.method, tc.target)
	}

	files, err := om.Files("session-a/c")
	require.NoError(t, err, "the cohort must survive the refused DELETE")
	assert.Contains(t, files, "secret.go")
	assert.NotContains(t, files, "planted.go")
	assert.False(t, om.Has("unknown-session/c"))
	assert.False(t, om.Has("session-a/d"))

	// A plain session id still works on every route.
	req := httptest.NewRequest(http.MethodPost, "/v1/overlay/sessions", strings.NewReader(`{"session_id":"plain"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	req = httptest.NewRequest(http.MethodGet, "/v1/overlay/sessions/plain/files", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
}

// Wired the way the daemon wires it (cmd/gortex/daemon.go), against a real
// SessionRegistry: a cohort is accepted under a minted session, refused
// under a guessed one and after the session is removed, and the lookup
// itself never creates a session.
func TestOverlayCohort_RealSessionRegistry(t *testing.T) {
	h, srv := realServerTestHandler(t)
	srv.SetOverlayManager(daemon.NewOverlayManager(30 * time.Minute))
	sessions := daemon.NewSessionRegistry()
	h.SetSessionLookup(func(id string) bool { return sessions.GetByID(id) != nil })

	live := sessions.RegisterDetached("", daemon.Handshake{Mode: daemon.ModeMCP})
	require.NotNil(t, live)
	assert.Len(t, strings.TrimPrefix(live.ID, "sess_"), 32, "minted ids carry 128 bits")

	pushOverlay(t, h, live.ID, "c", "c.go")
	assert.True(t, srv.OverlayManager().Has(live.ID+"/c"))

	rec := callOverlayTool(t, h, "overlay_push", "sess_guessed", "c", `{"path":"x.go","content":"package main\n"}`)
	require.Equal(t, http.StatusNotFound, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, gortexmcp.ErrCodeOverlayCohortSessionUnknown, decodeCohortRefusal(t, rec).ErrorCode)
	assert.Equal(t, 1, sessions.Count(), "the lookup must not create a session")
	assert.Nil(t, sessions.GetByID("sess_guessed"))

	require.NotNil(t, sessions.RemoveByID(live.ID))
	rec = callOverlayTool(t, h, "overlay_push", live.ID, "c", `{"path":"x.go","content":"package main\n"}`)
	require.Equal(t, http.StatusNotFound, rec.Code, "an ended session's id must be refused: %s", rec.Body.String())
	assert.Equal(t, 0, sessions.Count())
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
