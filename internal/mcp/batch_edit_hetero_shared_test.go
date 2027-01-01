package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// callBatchEdit invokes handleBatchEdit directly: the shared callTool test
// helper's handler map does not register batch_edit.
func callBatchEdit(t *testing.T, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	if os.Getenv(batchTransactionDirEnv) == "" {
		t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
		// A delayed settler must not publish into the next test's journal root.
		t.Cleanup(srv.DrainBackground)
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = "batch_edit"
	req.Params.Arguments = args
	res, err := srv.handleBatchEdit(context.Background(), req)
	require.NoError(t, err)
	return res
}
