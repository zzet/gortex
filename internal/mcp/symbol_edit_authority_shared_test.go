package mcp

import (
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func (f *realCheckoutMutationFixture) editSymbol(t testing.TB, cwd, session string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "edit_symbol"
	req.Params.Arguments = args
	ctx := WithSessionCWD(WithSessionID(t.Context(), session), cwd)
	res, err := f.srv.wrapToolHandler(f.srv.handleEditSymbol)(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, res)
	return res
}
