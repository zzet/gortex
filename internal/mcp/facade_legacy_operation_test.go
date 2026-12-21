//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The serverless facade lookup the stdio proxy classifies calls with must
// resolve every operation exactly as a live server dispatches it.
func TestLegacyToolForFacadeOperationMatchesServer(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{Preset: "full"})
	checked := 0
	compare := func(facade, operation string) {
		t.Helper()
		var args map[string]any
		if operation != "" {
			args = map[string]any{"operation": operation}
		}
		live := srv.LegacyToolForCall(facade, args)
		if live == facade {
			// This server has no handler for the operation.
			return
		}
		assert.Equal(t, live, LegacyToolForFacadeOperation(facade, operation), "%s operation %q", facade, operation)
		checked++
	}
	for _, spec := range facadeOperationSpecs() {
		if !spec.Hidden {
			compare(spec.Facade, spec.Operation)
		}
	}
	for _, operation := range []string{"subscribe", "unsubscribe", " Planning-Mode ", ""} {
		compare("session", operation)
	}
	compare("edit", "")
	require.NotZero(t, checked, "the server resolved no facade operation")

	// The forms the proxy's write fence depends on.
	assert.Equal(t, "subscribe_diagnostics", LegacyToolForFacadeOperation("session", "subscribe"))
	assert.Equal(t, "set_planning_mode", LegacyToolForFacadeOperation("session", "planning_mode"))
	assert.Equal(t, "overlay_push", LegacyToolForFacadeOperation("overlay", "push"))
	assert.Equal(t, "set_active_project", LegacyToolForFacadeOperation("workspace_admin", "set_active_project"))
	assert.Equal(t, "edit_file", LegacyToolForFacadeOperation("edit", ""))
	// Not a facade, or an operation the table does not know: unchanged.
	assert.Equal(t, "set_planning_mode", LegacyToolForFacadeOperation("set_planning_mode", ""))
	assert.Equal(t, "session", LegacyToolForFacadeOperation("session", "no_such_operation"))
}
