package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

func newReadGuardServer(t *testing.T, repoRoot string) *Server {
	t.Helper()
	g := graph.New()
	reg := testRegistry()
	idx := indexer.New(g, reg, config.IndexConfig{}, zap.NewNop())
	idx.SetRootPath(repoRoot)
	return NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
}

func readFileTool(t *testing.T, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "read_file"
	req.Params.Arguments = args
	res, err := srv.handleReadFile(context.Background(), req)
	require.NoError(t, err)
	return res
}

func readText(t *testing.T, res *mcplib.CallToolResult) string {
	t.Helper()
	text, _ := singleTextContent(res)
	return text
}

// TestSymlinkGuardRefusesEscape proves the path-traversal guard: read_file
// refuses any path whose REAL location escapes the indexed repository root —
// an in-repo symlink pointing out, or a bare absolute path — while still
// serving in-repo files and in-repo symlinks.
func TestSymlinkGuardRefusesEscape(t *testing.T) {
	repoRoot := t.TempDir()
	outside := t.TempDir()

	secret := filepath.Join(outside, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("TOP-SECRET-VALUE"), 0o600))
	inside := filepath.Join(repoRoot, "ok.go")
	require.NoError(t, os.WriteFile(inside, []byte("package x\n"), 0o644))

	escape := filepath.Join(repoRoot, "escape.txt")
	require.NoError(t, os.Symlink(secret, escape))
	internalLink := filepath.Join(repoRoot, "in-link.go")
	require.NoError(t, os.Symlink(inside, internalLink))

	srv := newReadGuardServer(t, repoRoot)

	// 1. An in-repo symlink escaping the repo is refused; the secret never leaks.
	esc := readFileTool(t, srv, map[string]any{"path": escape})
	require.True(t, esc.IsError, "a symlink escaping the repo must be refused")
	require.NotContains(t, readText(t, esc), "TOP-SECRET-VALUE")
	require.Contains(t, readText(t, esc), "outside every indexed repository")

	// 2. A bare absolute path outside the repo is refused too.
	abs := readFileTool(t, srv, map[string]any{"path": secret})
	require.True(t, abs.IsError, "an absolute path outside the repo must be refused")
	require.NotContains(t, readText(t, abs), "TOP-SECRET-VALUE")

	// 3. A normal in-repo file reads fine (no false positive).
	ok := readFileTool(t, srv, map[string]any{"path": inside})
	require.False(t, ok.IsError, "an in-repo file must read: %s", readText(t, ok))

	// 4. An in-repo symlink to another in-repo file reads fine.
	intl := readFileTool(t, srv, map[string]any{"path": internalLink})
	require.False(t, intl.IsError, "an in-repo symlink must read: %s", readText(t, intl))
}

// TestConfigRedactAcrossReadTools proves the key-only config redaction is
// applied on the read_file surface: a secret-shaped value is withheld by
// default and served verbatim only with allow_secrets.
func TestConfigRedactAcrossReadTools(t *testing.T) {
	repoRoot := t.TempDir()
	const secretVal = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
	cfgPath := filepath.Join(repoRoot, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("token: "+secretVal+"\n"), 0o644))

	srv := newReadGuardServer(t, repoRoot)

	// Default: the secret value is withheld; the key survives.
	redacted := readFileTool(t, srv, map[string]any{"path": cfgPath})
	require.False(t, redacted.IsError, "config read must not error: %s", readText(t, redacted))
	require.NotContains(t, readText(t, redacted), secretVal, "secret value must be redacted by default")
	require.Contains(t, readText(t, redacted), "token", "the key must survive redaction")

	// allow_secrets serves the value verbatim.
	raw := readFileTool(t, srv, map[string]any{"path": cfgPath, "allow_secrets": true})
	require.False(t, raw.IsError)
	require.Contains(t, readText(t, raw), secretVal, "allow_secrets must serve the value verbatim")
}

// swapCanary is an identifier-safe marker that only the out-of-repo file
// carries, so it survives body elision and AST capture and no handler can
// produce it from graph metadata alone.
const swapCanary = "GortexSwapCanary9f3a1c"

const (
	swapIndexedSource = "package app\n\nfunc Hello(name string) string {\n\treturn name\n}\n"
	swapOutsideSource = "package app\n\nfunc Hello(" + swapCanary + " string) string {\n\treturn \"" + swapCanary + "\"\n}\n"
)

// swapIndexedFileForOutsideLink indexes a committed repo holding a regular
// main.go, then replaces that file with a symlink to a same-shaped file
// outside the repository. The graph keeps the node for the regular file.
func swapIndexedFileForOutsideLink(t *testing.T) (*Server, string) {
	t.Helper()
	outside := filepath.Join(t.TempDir(), "outside.go")
	require.NoError(t, os.WriteFile(outside, []byte(swapOutsideSource), 0o600))
	repo := t.TempDir()
	main := filepath.Join(repo, "main.go")
	require.NoError(t, os.WriteFile(main, []byte(swapIndexedSource), 0o644))
	initGitRepo(t, repo, "main.go")
	srv := newSymlinkTestServer(t, repo)
	require.NotNil(t, srv.graph.GetNode("main.go::Hello"), "fixture must index Hello")

	require.NoError(t, os.Remove(main))
	if err := os.Symlink(outside, main); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	return srv, repo
}

func allResultText(res *mcplib.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := mcplib.AsTextContent(c); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// TestGraphReadHandlersRefuseFileSwappedForOutsideSymlink covers the handlers
// that resolve a graph node to a path and read it: once an indexed file has
// been replaced by a link out of the repository, none of them may serve the
// link target's bytes.
func TestGraphReadHandlersRefuseFileSwappedForOutsideSymlink(t *testing.T) {
	call := func(t *testing.T, h func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error), args map[string]any) *mcplib.CallToolResult {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = args
		res, err := h(context.Background(), req)
		require.NoError(t, err)
		return res
	}
	cases := []struct {
		name string
		run  func(t *testing.T, srv *Server) *mcplib.CallToolResult
	}{
		{"nav_read", func(t *testing.T, srv *Server) *mcplib.CallToolResult {
			goTo := call(t, srv.handleNav, map[string]any{"action": "goto", "id": "main.go::Hello"})
			require.False(t, goTo.IsError, allResultText(goTo))
			return call(t, srv.handleNav, map[string]any{"action": "read"})
		}},
		{"prefetch_context_include_source", func(t *testing.T, srv *Server) *mcplib.CallToolResult {
			return call(t, srv.handlePrefetchContext, map[string]any{"task": "Hello", "include_source": true})
		}},
		{"diff_context", func(t *testing.T, srv *Server) *mcplib.CallToolResult {
			return call(t, srv.handleDiffContext, map[string]any{"scope": "unstaged", "format": "json"})
		}},
		{"get_editing_context_compress_bodies", func(t *testing.T, srv *Server) *mcplib.CallToolResult {
			return call(t, srv.handleGetEditingContext, map[string]any{"path": "main.go", "compress_bodies": true})
		}},
		{"search_ast", func(t *testing.T, srv *Server) *mcplib.CallToolResult {
			return call(t, srv.handleSearchAST, map[string]any{"pattern": "(function_declaration) @match", "language": "go"})
		}},
		{"safe_delete_symbol_dry_run", func(t *testing.T, srv *Server) *mcplib.CallToolResult {
			return call(t, srv.handleSafeDeleteSymbol, map[string]any{"id": "main.go::Hello", "dry_run": true})
		}},
		{"rename_symbol_dry_run", func(t *testing.T, srv *Server) *mcplib.CallToolResult {
			return call(t, srv.handleRenameSymbol, map[string]any{"id": "main.go::Hello", "new_name": "Greet", "dry_run": true})
		}},
		{"get_symbol_source", func(t *testing.T, srv *Server) *mcplib.CallToolResult {
			return call(t, srv.handleGetSymbolSource, map[string]any{"id": "main.go::Hello"})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := swapIndexedFileForOutsideLink(t)
			res := tc.run(t, srv)
			require.NotContains(t, allResultText(res), swapCanary,
				"%s served bytes from outside the repository", tc.name)
		})
	}
}

// TestGraphReadHandlersStillFollowInRepoSymlink pins the other half: an
// indexed file replaced by a link to another file inside the same repository
// is still served, so the guard is about leaving the repository, not links.
func TestGraphReadHandlersStillFollowInRepoSymlink(t *testing.T) {
	repo := t.TempDir()
	main := filepath.Join(repo, "main.go")
	require.NoError(t, os.WriteFile(main, []byte(swapIndexedSource), 0o644))
	srv := newSymlinkTestServer(t, repo)

	require.NoError(t, os.MkdirAll(filepath.Join(repo, "shared"), 0o755))
	shared := filepath.Join(repo, "shared", "hello.go.txt")
	require.NoError(t, os.WriteFile(shared, []byte(swapOutsideSource), 0o644))
	require.NoError(t, os.Remove(main))
	if err := os.Symlink(shared, main); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"action": "goto", "id": "main.go::Hello"}
	_, err := srv.handleNav(context.Background(), req)
	require.NoError(t, err)
	req.Params.Arguments = map[string]any{"action": "read"}
	res, err := srv.handleNav(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, allResultText(res))
	require.Contains(t, allResultText(res), swapCanary, "an in-repo link must still be served")

	astReq := mcplib.CallToolRequest{}
	astReq.Params.Arguments = map[string]any{"pattern": "(function_declaration) @match", "language": "go"}
	astRes, err := srv.handleSearchAST(context.Background(), astReq)
	require.NoError(t, err)
	require.Contains(t, allResultText(astRes), swapCanary, "search_ast must still parse an in-repo link")
}
