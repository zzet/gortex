package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/daemon"
)

// A supervised daemon starts with a near-empty environment, so the long
// tool-call budget only reaches it when install-service writes it into the
// unit.
func TestServiceEnvCapturesLongToolCallTimeout(t *testing.T) {
	t.Setenv(daemon.MCPLongToolCallTimeoutEnv, "30m")
	assert.Contains(t, xdgServiceEnv(daemon.LogFilePath()), serviceEnvVar{Key: daemon.MCPLongToolCallTimeoutEnv, Value: "30m"})

	t.Setenv(daemon.MCPLongToolCallTimeoutEnv, "")
	for _, e := range xdgServiceEnv(daemon.LogFilePath()) {
		assert.NotEqual(t, daemon.MCPLongToolCallTimeoutEnv, e.Key, "an unset budget must not be pinned into the unit")
	}
}

// The dispatcher wrappers the daemon sees must forward budget lowering, or a
// facade call to a long tool would get the default socket lifetime.
func TestDispatcherWrappersForwardToolBudget(t *testing.T) {
	var _ daemon.MCPToolBudgetClassifier = (*mcpDispatcher)(nil)
	var _ daemon.MCPToolBudgetClassifier = (*migrationMetadataDispatcher)(nil)
	var _ daemon.MCPToolBudgetClassifier = transportRoutedDispatcher{}

	d := newMCPDispatcher(nil, nil, nil)
	assert.Equal(t, daemon.MCPToolBudgetLong, d.ToolBudget("generate_wiki", nil))
	assert.Equal(t, daemon.MCPToolBudgetDefault, d.ToolBudget("find_usages", nil))
	routed := transportRoutedDispatcher{MCPDispatcher: d}
	assert.Equal(t, daemon.MCPToolBudgetLong, routed.ToolBudget("reconcile_checkouts", nil))
}
