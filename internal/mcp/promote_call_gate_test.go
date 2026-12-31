//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPromotedToolCallableUnderCorePreset covers the by-name reachability
// contract: a tool held out of a session's tools/list (the `core` defer preset)
// stays callable by name after the dispatcher promotes it.
//
// Regression: mcp-go v0.55.1 started re-running registered tool filters at call
// time (server.passesToolFilters). toolSurfaceFilter shapes tools/list
// visibility, so every non-preset tool — 141 of 178 under `core` — began
// answering "tool '<name>' not found: tool not found" for CLI (`gortex call`)
// and for any agent session that forwarded a preset, including calls to tools
// tools_search had just promoted.
func TestPromotedToolCallableUnderCorePreset(t *testing.T) {
	srv, _ := setupTestServer(t)

	const sessionID = "cli_core_defer"
	const toolName = "export_context"
	srv.NoteSessionToolPolicy(sessionID, "core", "defer")
	ctx := WithSessionID(context.Background(), sessionID)

	require.Equal(t, "deferred", srv.sessionToolStatus(ctx, toolName),
		"precondition: export_context is deferred under core/defer")
	require.True(t, srv.IsToolEnabledForSession(ctx, toolName),
		"precondition: the dispatcher's promote gate permits this call")

	// What the daemon dispatcher does before HandleMessage.
	srv.EnsureToolPromotedForSession(ctx, toolName)
	ctx = WithAuthorizedToolCall(ctx, toolName)

	out := callToolFrame(t, srv, ctx, toolName, map[string]any{"task": "cli flags"})
	require.NotContains(t, out, "tool not found",
		"a promoted tool must be callable by name under core/defer:\n%s", clip(out))
}

// TestAuthorizedCallMarkerKeepsHideModeEnforced proves the carve-out cannot be
// used to widen a session's surface: a hide-mode preset still refuses a tool
// outside its allow-set even when the marker is present, and the refusal is the
// structured blocked-by-mode error rather than a misleading "not found".
func TestAuthorizedCallMarkerKeepsHideModeEnforced(t *testing.T) {
	srv, _ := setupTestServer(t)

	const sessionID = "hide_mode_client"
	const toolName = "export_context"
	srv.NoteSessionToolPolicy(sessionID, "nav", "hide")
	ctx := WithSessionID(context.Background(), sessionID)

	require.False(t, srv.IsToolEnabledForSession(ctx, toolName),
		"precondition: a hide-mode session must not be allowed to call a non-preset tool")

	// The dispatcher would never mark this call; set it anyway so the test
	// covers the gate rather than the dispatcher's restraint.
	out := callToolFrame(t, srv, WithAuthorizedToolCall(ctx, toolName), toolName, nil)
	require.Contains(t, out, string(ErrCodeToolBlockedByMode),
		"hide mode must still refuse the call:\n%s", clip(out))
}

// TestAuthorizedCallMarkerDoesNotWidenToolsList pins the marker to the
// call-time single-tool probe: a tools/list rendered on the same context still
// shows only the session's preset surface.
func TestAuthorizedCallMarkerDoesNotWidenToolsList(t *testing.T) {
	srv, _ := setupTestServer(t)

	const sessionID = "list_under_marker"
	const toolName = "export_context"
	srv.NoteSessionToolPolicy(sessionID, "core", "defer")
	ctx := WithSessionID(context.Background(), sessionID)
	srv.EnsureToolPromotedForSession(ctx, toolName)
	ctx = WithAuthorizedToolCall(ctx, toolName)

	reply := srv.MCPServer().HandleMessage(ctx,
		json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	out, err := json.Marshal(reply)
	require.NoError(t, err)

	var parsed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(out, &parsed))
	for _, tool := range parsed.Result.Tools {
		require.NotEqual(t, toolName, tool.Name,
			"the authorized-call marker must not leak a non-preset tool into tools/list")
	}
	require.NotEmpty(t, parsed.Result.Tools, "the preset surface should still render")
}

func clip(s string) string {
	if len(s) <= 400 {
		return s
	}
	return strings.TrimSpace(s[:400]) + "…"
}

// Every tool call asks for one tool's status, which is answered without building
// the session's whole surface. The answer has to be the one that surface gives.
func TestSessionToolStatusMatchesTheWholeSurface(t *testing.T) {
	for _, tc := range []struct {
		preset, mode string
		planning     bool
	}{
		{preset: FacadeSurfaceVersion, mode: "hide"},
		{preset: FacadeSurfaceVersion, mode: "hide", planning: true},
		{preset: "core", mode: "defer"},
		{preset: "core", mode: "hide", planning: true},
		{preset: "nav", mode: "hide"},
		{preset: "agent", mode: "defer"},
		{preset: "full", mode: "defer"},
	} {
		t.Run(fmt.Sprintf("%s %s planning=%t", tc.preset, tc.mode, tc.planning), func(t *testing.T) {
			srv, _ := setupTestServer(t)
			const sessionID = "one_status"
			srv.NoteSessionToolPolicy(sessionID, tc.preset, tc.mode)
			ctx := WithSessionID(t.Context(), sessionID)
			if tc.planning {
				srv.sessionFor(ctx).planningMode = true
				require.True(t, srv.editingToolsHidden(ctx))
			}
			srv.EnsureToolPromoted("export_context")

			live := srv.sessionLiveToolNames(ctx)
			require.NotEmpty(t, live)
			policy := srv.effectiveSessionPolicy(ctx)
			for _, name := range append(srv.registeredToolNames(), "no_such_tool") {
				want := "deferred"
				switch {
				case name == "no_such_tool":
					want = "absent"
				case slices.Contains(live, name):
					want = "live"
				case srv.sessionToolBlocked(ctx, policy, name):
					want = "blocked"
				}
				require.Equal(t, want, srv.sessionToolStatus(ctx, name), name)
				require.Equal(t, want, srv.sessionToolStatus(WithAuthorizedToolCall(ctx, name), name), "authorized %s", name)
			}
		})
	}
}
