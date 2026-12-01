package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

// TestDispatcher_OperatorPostureOnlyForDeclaredRole: only a session whose
// handshake declared the operator role (the gortex CLI) may write outside the
// tracked repositories; an MCP proxy session or a raw socket client that
// declared no role is confined, whatever its cwd.
func TestDispatcher_OperatorPostureOnlyForDeclaredRole(t *testing.T) {
	tracked, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	d, _ := trackedPathMCPSetup(t, tracked)
	outside := filepath.Join(t.TempDir(), "graph.cypher")
	frame := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"export_graph","arguments":{"format":"cypher","output_path":` +
		quoteJSON(outside) + `}}}`)

	for _, role := range []string{"", "agent"} {
		sess := &daemon.Session{ID: "sess_agent_" + role, CWD: tracked, ToolSpec: "full", Role: role}
		reply, err := d.Dispatch(context.Background(), sess, frame)
		require.NoError(t, err)
		require.Contains(t, string(reply), "outside every indexed repository", "role %q", role)
		require.NoFileExists(t, outside)
	}

	cli := &daemon.Session{ID: "sess_cli", CWD: tracked, ToolSpec: "full", Role: daemon.RoleOperator}
	reply, err := d.Dispatch(context.Background(), cli, frame)
	require.NoError(t, err)
	require.NotContains(t, string(reply), "outside every indexed repository", string(reply))
	_, statErr := os.Stat(outside)
	require.NoError(t, statErr, "the operator channel writes where it is told: %s", reply)
}

func quoteJSON(s string) string {
	b := []byte{'"'}
	for _, r := range s {
		switch r {
		case '"', '\\':
			b = append(b, '\\', byte(r))
		default:
			b = append(b, string(r)...)
		}
	}
	return string(append(b, '"'))
}
