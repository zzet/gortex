//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// analyze, explore and review keep their old call shape outside a facade-v1
// session (see wrapLegacyFacade). The names are exempt from the closed-schema
// guard and the request never reaches the facade dispatcher, so callLegacyShape
// guards these calls (#636).

const legacyShapeDiff = "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1,1 +1,2 @@\n package main\n+// x\n"

// legacyShapeCall returns a caller on a session with the core preset, through
// the MCP server, and the session's context.
func legacyShapeCall(t *testing.T) (*Server, context.Context, func(name string, args map[string]any) *mcpgo.CallToolResult) {
	t.Helper()
	srv, _ := setupTestServer(t)
	srv.NoteSessionToolPolicy("legacy_shape", "core", "defer")
	ctx := guardE2ESession(t, srv, "legacy_shape")
	id := 1
	return srv, ctx, func(name string, args map[string]any) *mcpgo.CallToolResult {
		id++
		return guardE2ECall(t, srv, ctx, id, name, args)
	}
}

func TestLegacyShapeRouting(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.NoteSessionToolPolicy("legacy", "core", "defer")
	srv.NoteSessionToolPolicy("facade", FacadeSurfaceVersion, "defer")
	for _, tc := range []struct {
		name, session, tool string
		args                map[string]any
		legacy              bool
	}{
		{"flat arguments", "legacy", "analyze", map[string]any{"kind": "cycles", "limit": 5}, true},
		{"flat arguments", "legacy", "explore", map[string]any{"task": "helper"}, true},
		{"flat arguments", "legacy", "review", map[string]any{"diff": legacyShapeDiff}, true},
		{"unknown flat argument", "legacy", "analyze", map[string]any{"kind": "cycles", "mystery": 1}, true},
		{"scalar under a container name", "legacy", "analyze", map[string]any{"kind": "cycles", "options": "x"}, true},
		{"null selector", "legacy", "analyze", map[string]any{"kind": "cycles", "target": nil}, true},
		{"container", "legacy", "analyze", map[string]any{"kind": "cycles", "options": map[string]any{}}, false},
		{"selector", "legacy", "analyze", map[string]any{"kind": "impact", "target": map[string]any{"symbol": "main.go::helper"}}, false},
		{"operation", "legacy", "explore", map[string]any{"operation": "task", "task": "helper"}, false},
		{"misspelt operation", "legacy", "review", map[string]any{"op": "changes"}, false},
		{"kind served by another tool", "legacy", "analyze", map[string]any{"kind": "processes"}, false},
		{"facade session", "facade", "analyze", map[string]any{"kind": "cycles"}, false},
	} {
		t.Run(tc.tool+" "+tc.name, func(t *testing.T) {
			reached := false
			handler := srv.wrapLegacyFacade(tc.tool, func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				reached = true
				return mcpgo.NewToolResultText("legacy"), nil
			})
			_, err := handler(WithSessionID(context.Background(), tc.session), makeReq(tc.tool, tc.args))
			require.NoError(t, err)
			require.Equal(t, tc.legacy, reached)
		})
	}
}

func TestLegacyShapeReportsIgnoredOptions(t *testing.T) {
	_, _, call := legacyShapeCall(t)
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		report     string
	}{
		{"unknown option", "analyze", map[string]any{"kind": "kcore", "mystery": 1}, "mystery — not options of analyze(kind=kcore); valid options: compact, "},
		{"option of another kind", "analyze", map[string]any{"kind": "cycles", "window_days": 30}, "window_days — not options of analyze(kind=cycles)"},
		{"declared option of another kind", "analyze", map[string]any{"kind": "cycles", "threshold": 5}, "threshold — not options of analyze(kind=cycles)"},
		{"scalar under a container name", "analyze", map[string]any{"kind": "cycles", "options": "x"}, "options — not options of analyze(kind=cycles)"},
		{"unknown option", "explore", map[string]any{"task": "helper", "mystery": 1}, "mystery — not options of explore; valid options: localize, "},
		{"unknown option", "review", map[string]any{"diff": legacyShapeDiff, "mystery": 1}, "mystery — not options of review; valid options: base, "},
	} {
		t.Run(tc.tool+" "+tc.name, func(t *testing.T) {
			t.Setenv(toolArgGuardEnv, "")
			res := call(tc.tool, tc.args)
			require.False(t, res.IsError, guardResultText(res))
			require.Contains(t, guardResultText(res), "_ignored_options: "+tc.report)

			t.Setenv(toolArgGuardEnv, "off")
			res = call(tc.tool, tc.args)
			require.False(t, res.IsError, guardResultText(res))
			require.NotContains(t, guardResultText(res), "gnored_options")

			t.Setenv(toolArgGuardEnv, "reject")
			res = call(tc.tool, tc.args)
			require.True(t, res.IsError)
			require.Contains(t, guardResultText(res), "The call was not executed")
		})
	}
}

// The CLI and other JSON callers parse the body, so the report goes inside it.
func TestLegacyShapeReportStaysInsideExplicitJSON(t *testing.T) {
	_, _, call := legacyShapeCall(t)
	res := call("analyze", map[string]any{"kind": "cycles", "limit": 5, "format": "json"})
	require.Contains(t, unmarshalResult(t, res)["ignored_options"], "limit")
}

func TestLegacyShapeAcceptsUnusedFieldsOfAStrictClient(t *testing.T) {
	_, _, call := legacyShapeCall(t)
	t.Setenv(toolArgGuardEnv, "reject")
	res := call("analyze", map[string]any{"kind": "cycles", "tag": "", "threshold": 0, "include_fields": false, "email": nil})
	require.False(t, res.IsError, guardResultText(res))
}

// help and unknown kinds keep the handler's own answer.
func TestLegacyShapeLeavesOtherKindsToTheHandler(t *testing.T) {
	_, _, call := legacyShapeCall(t)
	t.Setenv(toolArgGuardEnv, "reject")
	require.False(t, call("analyze", map[string]any{"kind": "help", "limit": 5}).IsError)
	res := call("analyze", map[string]any{"kind": "nope", "limit": 5})
	require.True(t, res.IsError)
	require.Contains(t, guardResultText(res), "unknown analyze kind")
}

// Options the published schema omits but the call honours. Checking this shape
// against the schema alone would report every one of them.
func TestLegacyShapeHonoursUndeclaredOptions(t *testing.T) {
	t.Setenv(toolArgGuardEnv, "reject")
	srv, ctx, call := legacyShapeCall(t)
	declares := func(tool, option string) bool {
		captured, ok := srv.facades.legacy(tool)
		require.True(t, ok)
		_, declared := captured.tool.InputSchema.Properties[option]
		return declared
	}

	t.Run("analyze min_degree", func(t *testing.T) {
		require.False(t, declares("analyze", "min_degree"))
		require.NotZero(t, unmarshalResult(t, call("analyze", map[string]any{"kind": "kcore"}))["count"])
		require.Zero(t, unmarshalResult(t, call("analyze", map[string]any{"kind": "kcore", "min_degree": 1000}))["count"])
	})
	t.Run("explore localize", func(t *testing.T) {
		require.False(t, declares("explore", "localize"))
		// Localization answers with a JSON envelope instead of the report.
		require.Contains(t, guardResultText(call("explore", map[string]any{"task": "helper"})), "EXPLORE — helper")
		require.Contains(t, unmarshalResult(t, call("explore", map[string]any{"task": "helper", "localize": true})), "completion")
	})

	// A selector that cannot be resolved is an error, which shows it was read.
	base := map[string]map[string]any{
		"analyze": {"kind": "cycles"}, "explore": {"task": "helper"}, "review": {"diff": legacyShapeDiff},
	}
	refused := func(t *testing.T, tool, option string) {
		require.False(t, declares(tool, option))
		args := map[string]any{option: "nope"}
		for key, value := range base[tool] {
			args[key] = value
		}
		res := call(tool, args)
		require.True(t, res.IsError, guardResultText(res))
		require.NotContains(t, guardResultText(res), "does not accept option", "the handler must refuse it, not the guard")
	}
	for tool, options := range map[string][]string{
		"analyze": {"ref"}, "explore": {"project", "ref", "scope"}, "review": {"project", "ref"},
	} {
		for _, option := range options {
			t.Run(tool+" "+option, func(t *testing.T) { refused(t, tool, option) })
		}
	}
	// workspace only narrows a session that is bound to one.
	session := srv.sessionFor(ctx)
	session.scopeResolved, session.scopeBound, session.scopeWorkspaceID = true, true, "active"
	for _, tool := range []string{"explore", "review"} {
		t.Run(tool+" workspace", func(t *testing.T) { refused(t, tool, "workspace") })
	}
}

// Misspelt and alternative names are renamed before dispatch, so a guard at the
// legacy handler sees the name that is read.
func TestLegacyShapeRenamesAliases(t *testing.T) {
	_, _, call := legacyShapeCall(t)
	t.Setenv(toolArgGuardEnv, "reject")

	res := call("explore", map[string]any{"prompt": "helper"})
	require.False(t, res.IsError, guardResultText(res))
	require.Contains(t, guardResultText(res), "main.go:11", "prompt is read as task")

	res = call("explore", map[string]any{"mystery": "helper"})
	require.True(t, res.IsError, "task is required")

	// A misspelt compact is read as compact, which changes the format.
	compact := guardResultText(call("analyze", map[string]any{"kind": "kcore", "compact": true}))
	require.NotContains(t, compact, "{")
	require.Equal(t, compact, guardResultText(call("analyze", map[string]any{"kind": "kcore", "compat": true})))
}

// The keys every tool accepts must keep working on this shape.
func TestLegacyShapeAcceptsShapingAndFreshnessKeys(t *testing.T) {
	_, _, call := legacyShapeCall(t)
	t.Setenv(toolArgGuardEnv, "reject")
	base := map[string]map[string]any{
		"analyze": {"kind": "kcore"}, "explore": {"task": "helper"}, "review": {"diff": legacyShapeDiff},
	}
	for tool := range base {
		for key, value := range map[string]any{
			"format": "json", "fields": "id", "max_bytes": 100000, "max_tokens": 10000, "cursor": "", "require_exact": false,
		} {
			t.Run(tool+" "+key, func(t *testing.T) {
				args := map[string]any{key: value}
				for k, v := range base[tool] {
					args[k] = v
				}
				res := call(tool, args)
				require.False(t, res.IsError, guardResultText(res))
				require.NotContains(t, guardResultText(res), "gnored_options")
			})
		}
	}
}
