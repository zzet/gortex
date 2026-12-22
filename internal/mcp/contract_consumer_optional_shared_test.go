package mcp

import (
	"context"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func prepareOptionalForTest(t *testing.T, ctx context.Context, f *contractConsumerFixture, exact bool) context.Context {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "explain_change_impact"
	req.Params.Arguments = map[string]any{}
	prepared, refusal := f.srv.prepareContractConsumer(ctx, req, requestFreshness{requireExact: exact}, capabilityRequest{})
	require.Nil(t, refusal)
	return prepared
}
