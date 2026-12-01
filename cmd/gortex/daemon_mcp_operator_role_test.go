package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

// TestDispatcher_OperatorPostureOnlyForDeclaredRole: only a session whose
// handshake declared the operator role (the gortex CLI) gets operator
// posture; an MCP proxy session or a raw socket client that declared no role
// is an agent session, whatever its cwd.
func TestDispatcher_OperatorPostureOnlyForDeclaredRole(t *testing.T) {
	// Own config home: a track from this test must never reach the global
	// config other dispatcher tests share.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	tracked := t.TempDir()
	d, _ := trackedPathMCPSetup(t, tracked)
	// A path that does not exist: the operator call gets past the force
	// refusal and then fails on the path, so nothing is tracked or written
	// to the shared global config that later dispatcher tests read.
	target, err := json.Marshal(filepath.Join(t.TempDir(), "missing"))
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
	require.Contains(t, string(reply), "isError", "the operator call fails on the missing path, not on the role")
}
