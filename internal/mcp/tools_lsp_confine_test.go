//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func lspWriteTool(t *testing.T, srv *Server, ctx context.Context, tool string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	var (
		res *mcplib.CallToolResult
		err error
	)
	switch tool {
	case "apply_code_action":
		res, err = srv.handleApplyCodeAction(ctx, req)
	case "fix_all_in_file":
		res, err = srv.handleFixAllInFile(ctx, req)
	default:
		t.Fatalf("unknown tool %q", tool)
	}
	require.NoError(t, err)
	return res
}

// TestLSPWrite_ConfinesAgentPaths proves apply_code_action / fix_all_in_file
// refuse an agent-supplied path that escapes every indexed repository root —
// otherwise the LSP would open and rewrite a file outside the repo — while the
// local CLI / control channel (no session cwd) stays exempt. The confinement
// guard runs before any LSP is consulted, so this test needs no language
// server (an in-repo path simply fails later for lack of a provider).
func TestLSPWrite_ConfinesAgentPaths(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	outside := filepath.Join(t.TempDir(), "victim.go")

	agentCtx := WithSessionCWD(context.Background(), realRoot)
	const confined = "outside every indexed repository"

	for _, tool := range []string{"apply_code_action", "fix_all_in_file"} {
		// Agent + out-of-repo path → refused by the confinement guard.
		res := lspWriteTool(t, srv, agentCtx, tool, map[string]any{"path": outside, "index": 0})
		require.True(t, res.IsError, "%s: agent out-of-repo path must be refused", tool)
		txt, _ := singleTextContent(res)
		require.Contains(t, txt, confined, "%s: expected confinement error", tool)

		// Agent + in-repo path → passes confinement (fails later for lack of an LSP, not confinement).
		inRepo := filepath.Join(realRoot, "main.go")
		res = lspWriteTool(t, srv, agentCtx, tool, map[string]any{"path": inRepo, "index": 0})
		inTxt, _ := singleTextContent(res)
		require.NotContains(t, inTxt, confined, "%s: in-repo path must pass confinement", tool)

		// The operator channel (the gortex CLI) + out-of-repo path → exempt.
		res = lspWriteTool(t, srv, WithOperatorRole(context.Background()), tool, map[string]any{"path": outside, "index": 0})
		cliTxt, _ := singleTextContent(res)
		require.NotContains(t, cliTxt, confined, "%s: CLI path must be exempt from confinement", tool)
	}
}

// TestLSPRead_ConfinesAgentPaths: get_diagnostics / get_code_actions open the
// document on the language server, which sends it its full text, so an agent
// path outside every indexed root is refused before any server is consulted —
// including an in-repo file swapped for a link out of the repository.
func TestLSPRead_ConfinesAgentPaths(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	outside := filepath.Join(t.TempDir(), "victim.go")
	require.NoError(t, os.WriteFile(outside, []byte("package victim\n"), 0o600))
	linked := filepath.Join(realRoot, "linked.go")
	if err := os.Symlink(outside, linked); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	agentCtx := WithSessionCWD(context.Background(), realRoot)
	const confined = "outside every indexed repository"
	handlers := map[string]func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error){
		"get_diagnostics":  srv.handleGetDiagnostics,
		"get_code_actions": srv.handleGetCodeActions,
	}
	for name, h := range handlers {
		for _, path := range []string{outside, linked} {
			req := mcplib.CallToolRequest{}
			req.Params.Arguments = map[string]any{"path": path}
			res, err := h(agentCtx, req)
			require.NoError(t, err)
			txt, _ := singleTextContent(res)
			require.True(t, res.IsError, "%s %s: must be refused", name, path)
			require.Contains(t, txt, confined, "%s %s: expected the confinement refusal", name, path)
		}
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = map[string]any{"path": filepath.Join(realRoot, "main.go")}
		res, err := h(agentCtx, req)
		require.NoError(t, err)
		txt, _ := singleTextContent(res)
		require.NotContains(t, txt, confined, "%s: an in-repo path must pass confinement", name)
	}
}
