package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

// TestDispatcher_OperatorPostureOnlyForDeclaredRole: only a session whose
// handshake declared the operator role (the gortex CLI) gets operator
// posture; an MCP proxy session or a raw socket client that declared no role
// is an agent session, whatever its cwd.
func TestDispatcher_OperatorPostureOnlyForDeclaredRole(t *testing.T) {
	tracked := t.TempDir()
	d, _ := trackedPathMCPSetup(t, tracked)
	target, err := json.Marshal(t.TempDir())
	require.NoError(t, err)
	frame := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"track_repository","arguments":{"path":` +
		string(target) + `,"force":true}}}`)
	const refused = "force is not available to an agent session"

	for _, role := range []string{"", "agent"} {
		sess := &daemon.Session{ID: "sess_agent_" + role, CWD: tracked, ToolSpec: "full", Role: role}
		reply, err := d.Dispatch(context.Background(), sess, frame)
		require.NoError(t, err)
		require.Contains(t, string(reply), refused, "role %q", role)
	}

	cli := &daemon.Session{ID: "sess_cli", CWD: tracked, ToolSpec: "full", Role: daemon.RoleOperator}
	reply, err := d.Dispatch(context.Background(), cli, frame)
	require.NoError(t, err)
	require.NotContains(t, string(reply), refused, string(reply))
}
