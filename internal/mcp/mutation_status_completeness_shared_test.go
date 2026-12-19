package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// mutationStatusFor polls mutation_status for the commit receipt an edit
// response carried.
func mutationStatusFor(t *testing.T, s *Server, edit map[string]any) map[string]any {
	t.Helper()
	receipt, _ := edit["mutation_receipt"].(string)
	require.NotEmpty(t, receipt, "the edit response carried no commit receipt: %v", edit)

	req := mcp.CallToolRequest{}
	req.Params.Name = "mutation_status"
	req.Params.Arguments = map[string]any{"receipt": receipt}
	statusRes, statusErr := s.handleMutationStatus(context.Background(), req)
	require.NoError(t, statusErr)
	return resultJSON(t, statusRes)
}
