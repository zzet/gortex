package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// newRelationFixture indexes a committed git repository in which Target
// (target.go) is called from caller.go, beside the unrelated other.go and
// namer.go. It returns the server and the indexed root receipts are keyed by.
func newRelationFixture(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	for name, src := range map[string]string{
		"target.go": "package p\n\nfunc Target() {}\n",
		"caller.go": "package p\n\nfunc Caller() {\n\tTarget()\n}\n",
		"other.go":  "package p\n\nfunc Other() {}\n",
		"namer.go":  "package p\n\nfunc Namer() {}\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644))
	}
	checkoutMutationGit(t, dir, "init", "-q")
	checkoutMutationGit(t, dir, "add", ".")
	checkoutMutationGit(t, dir, "commit", "-q", "-m", "base")

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil), idx.RootPath()
}

// writeUnindexed changes a file on disk without telling the graph, the state
// a pending edit leaves behind.
func writeUnindexed(t *testing.T, root, name, src string) string {
	t.Helper()
	path := filepath.Join(root, name)
	require.NoError(t, os.WriteFile(path, []byte(src), 0o644))
	return path
}

func targetID(t *testing.T, s *Server) string {
	t.Helper()
	for _, n := range s.graph.AllNodes() {
		if n.Name == "Target" && n.Kind == graph.KindFunction {
			return n.ID
		}
	}
	t.Fatal("Target is not indexed")
	return ""
}

func callChangeTool(t *testing.T, handler func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error), name string, args map[string]any) *mcpgo.CallToolResult {
	t.Helper()
	req := mcpgo.CallToolRequest{Params: mcpgo.CallToolParams{Name: name, Arguments: args}}
	result, err := handler(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}
