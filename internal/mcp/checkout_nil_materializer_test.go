//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCompactEditWithoutMaterializer: a server with no routed-view
// materializer (SetMaterializer is optional: a backend without a catalog
// hands the server none) serves a compact edit through the full middleware
// chain instead of failing with a nil dereference.
func TestCompactEditWithoutMaterializer(t *testing.T) {
	srv := setupPresetServer(t, ToolPolicyConfig{})
	require.Nil(t, srv.materializer)
	dir := srv.indexer.RootPath()
	target := filepath.Join(dir, "x.go")
	ctx := WithClientConnection(WithSessionCWD(WithSessionID(context.Background(), "edit"), dir))
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "edit", "arguments": map[string]any{"operation": "write", "target": map[string]any{"file": target}, "content": "package x\n"},
	}})
	require.NoError(t, err)
	out, err := json.Marshal(srv.MCPServer().HandleMessage(ctx, frame))
	require.NoError(t, err)
	require.NotContains(t, string(out), "internal error", string(out))
	got, err := os.ReadFile(target)
	require.NoError(t, err, string(out))
	require.Equal(t, "package x\n", string(got))
}
