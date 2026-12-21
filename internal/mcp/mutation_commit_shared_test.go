package mcp

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// resultJSON parses a successful tool payload.
func resultJSON(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	require.NotNil(t, res)
	require.False(t, res.IsError, "expected success, got: %s", resultText(res))
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(resultText(res)), &payload))
	return payload
}

// newMutationServer builds the smallest Server the single-file mutating tools
// need: session bookkeeping, no indexer. Without an indexer the graph half of
// every receipt reports "stale", which is exactly the separation under test.
func newMutationServer() *Server {
	return &Server{session: &sessionState{}}
}

func writeFileRequest(args map[string]any) mcp.CallToolRequest {
	req := mcp.CallToolRequest{}
	req.Params.Name = "write_file"
	req.Params.Arguments = args
	return req
}

func editFileRequest(args map[string]any) mcp.CallToolRequest {
	req := mcp.CallToolRequest{}
	req.Params.Name = "edit_file"
	req.Params.Arguments = args
	return req
}

// commitHeldFileMutationForTest supplies the real path lock now required by
// the primitive. Keep the original request context (including cancellation and
// checkout refusal evidence) so these existing deeper-boundary tests still
// exercise their intended guard rather than a lock-admission refusal.
func (s *Server) commitHeldFileMutationForTest(t *testing.T, ctx context.Context,
	tool, mutationID, fingerprint, relPath, absPath string, data []byte, perm os.FileMode,
) (*mutationCommitRecord, error) {
	t.Helper()
	held, release, err := acquireMutationPath(context.Background(), absPath)
	require.NoError(t, err)
	defer release()
	ctx = context.WithValue(ctx, mutationPathAdmissionKey{}, held.Value(mutationPathAdmissionKey{}))
	return s.commitFileMutation(ctx, tool, mutationID, fingerprint, relPath, absPath, data, perm)
}
