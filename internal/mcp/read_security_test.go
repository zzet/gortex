package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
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
	swapIndexedSource  = "package app\n\nfunc Hello(name string) string {\n\treturn name\n}\n"
	swapOutsideSource  = "package app\n\nfunc Hello(" + swapCanary + " string) string {\n\treturn \"" + swapCanary + "\"\n}\n"
	outsideRootRefusal = "outside every indexed repository root"
)

// swapFixture is an indexed, committed repository whose file holding Hello
// has since been reached through a link out of the repository: either the
// file itself was replaced by a link (leaf), or its directory was (dirLink).
type swapFixture struct {
	srv     *Server
	repo    string
	id      string // Hello's node ID
	rel     string // Hello's repo-relative file, slash-separated
	outside string // the out-of-repo file the link now reaches
}

func newSwapFixture(t *testing.T, dirLink bool) swapFixture {
	t.Helper()
	outsideDir := filepath.Join(t.TempDir(), "pkg")
	require.NoError(t, os.MkdirAll(outsideDir, 0o755))
	repo := t.TempDir()
	rel := "main.go"
	if dirLink {
		rel = filepath.Join("pkg", "x.go")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, "pkg"), 0o755))
	}
	outside := filepath.Join(outsideDir, filepath.Base(rel))
	require.NoError(t, os.WriteFile(outside, []byte(swapOutsideSource), 0o600))
	inside := filepath.Join(repo, rel)
	require.NoError(t, os.WriteFile(inside, []byte(swapIndexedSource), 0o644))
	initGitRepo(t, repo, filepath.ToSlash(rel))
	srv := newSymlinkTestServer(t, repo)
	id := filepath.ToSlash(rel) + "::Hello"
	require.NotNil(t, srv.graph.GetNode(id), "fixture must index Hello")

	link, target := inside, outside
	if dirLink {
		link, target = filepath.Join(repo, "pkg"), outsideDir
		require.NoError(t, os.RemoveAll(link))
	} else {
		require.NoError(t, os.Remove(link))
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	return swapFixture{srv: srv, repo: repo, id: id, rel: filepath.ToSlash(rel), outside: outside}
}

func requireOutsideRefusal(t *testing.T, res *mcplib.CallToolResult) {
	t.Helper()
	require.True(t, res.IsError, "expected a refusal, got %s", toolText(res))
	require.Contains(t, toolText(res), outsideRootRefusal)
}

func navReadHello(t *testing.T, f swapFixture) *mcplib.CallToolResult {
	t.Helper()
	goTo := callHandler(t, f.srv.handleNav, map[string]any{"action": "goto", "id": f.id})
	require.False(t, goTo.IsError, toolText(goTo))
	return callHandler(t, f.srv.handleNav, map[string]any{"action": "read"})
}

// TestGraphReadHandlersRefuseFileSwappedForOutsideSymlink covers the handlers
// that resolve a graph node to a path and read, preview or rewrite it: once an
// indexed file (or its directory) has been replaced by a link out of the
// repository, none of them may serve or modify the link target, and each says
// so — a refusal or an omitted source, never the target's bytes.
func TestGraphReadHandlersRefuseFileSwappedForOutsideSymlink(t *testing.T) {
	refused := func(t *testing.T, _ swapFixture, res *mcplib.CallToolResult) { requireOutsideRefusal(t, res) }
	// Some handlers refuse a linked file earlier, through the source projection
	// check, in their own words; any refusal is acceptable there.
	refusedUpstream := func(t *testing.T, _ swapFixture, res *mcplib.CallToolResult) {
		require.True(t, res.IsError, "expected a refusal, got %s", toolText(res))
	}
	sourceOmitted := func(t *testing.T, f swapFixture, res *mcplib.CallToolResult) {
		require.False(t, res.IsError, toolText(res))
		require.Contains(t, toolText(res), `"id":"`+f.id+`"`, "the symbol is still listed")
		require.NotContains(t, toolText(res), `"source"`, "its source is omitted")
	}
	astSkipped := func(t *testing.T, _ swapFixture, res *mcplib.CallToolResult) {
		require.False(t, res.IsError, toolText(res))
		require.Contains(t, toolText(res), `"total":0`)
		require.Contains(t, toolText(res), outsideRootRefusal, "the skipped file is reported in errors")
	}
	searchAST := func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
		return callHandler(t, f.srv.handleSearchAST, map[string]any{"pattern": "(function_declaration) @match", "language": "go"})
	}
	editApply := func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
		return callHandler(t, f.srv.handleEditSymbol, map[string]any{"id": f.id, "old_source": "return", "new_source": "return /*x*/"})
	}
	searchText := func(regexp bool) func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
		return func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			// A prefix of the canary, so the echoed query cannot itself
			// contain the full marker.
			query := "GortexSwap"
			if regexp {
				query = "GortexSwap.*"
			}
			return callTool(t, f.srv, "search_text", map[string]any{"query": query, "regexp": regexp})
		}
	}
	noTextMatch := func(t *testing.T, _ swapFixture, res *mcplib.CallToolResult) {
		require.False(t, res.IsError, toolText(res))
		require.Contains(t, toolText(res), `"count":0`, "no line of the linked file is served")
	}
	searchSymbolsCanary := func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
		return callTool(t, f.srv, "search_symbols", map[string]any{"query": swapCanary, "format": "json"})
	}
	noContentMatch := func(t *testing.T, _ swapFixture, res *mcplib.CallToolResult) {
		require.NotContains(t, toolText(res), `"content_matches":[{`, "no line of the linked file is served")
	}
	cases := []struct {
		name    string
		dirLink bool
		run     func(t *testing.T, f swapFixture) *mcplib.CallToolResult
		check   func(t *testing.T, f swapFixture, res *mcplib.CallToolResult)
	}{
		{name: "nav_read", run: navReadHello, check: refused},
		{name: "nav_read_dir_link", dirLink: true, run: navReadHello, check: refused},
		{name: "prefetch_context_include_source", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handlePrefetchContext, map[string]any{"task": "Hello", "include_source": true})
		}, check: sourceOmitted},
		{name: "diff_context", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleDiffContext, map[string]any{"scope": "unstaged", "format": "json"})
		}, check: func(t *testing.T, f swapFixture, res *mcplib.CallToolResult) {
			require.False(t, res.IsError, toolText(res))
			text := toolText(res)
			require.NotContains(t, text, `"source"`, "its source is omitted")
			require.NotContains(t, text, swapCanary, "no outside bytes leak")
			require.Contains(t, text, `"complete":false`, "unverified diff is incomplete")
			var payload struct {
				UnverifiedFiles []string `json:"unverified_files"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &payload))
			require.Contains(t, payload.UnverifiedFiles, f.rel, "symlinked file is withheld as unverified")
		}},
		{name: "search_ast", run: searchAST, check: astSkipped},
		{name: "search_ast_dir_link", dirLink: true, run: searchAST, check: astSkipped},
		{name: "get_symbol_source", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleGetSymbolSource, map[string]any{"id": f.id})
		}, check: refusedUpstream},
		{name: "get_symbol_source_dir_link", dirLink: true, run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleGetSymbolSource, map[string]any{"id": f.id})
		}, check: refusedUpstream},
		{name: "safe_delete_symbol_dry_run", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleSafeDeleteSymbol, map[string]any{"id": f.id, "dry_run": true})
		}, check: refused},
		{name: "safe_delete_symbol_apply", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleSafeDeleteSymbol, map[string]any{"id": f.id, "dry_run": false})
		}, check: refused},
		{name: "rename_symbol_dry_run", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleRenameSymbol, map[string]any{"id": f.id, "new_name": "Greet", "dry_run": true})
		}, check: func(t *testing.T, _ swapFixture, res *mcplib.CallToolResult) {
			require.NotContains(t, toolText(res), `"old_text"`, "no line of the outside file is planned")
		}},
		{name: "edit_symbol_dry_run", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleEditSymbol, map[string]any{"id": f.id, "old_source": "return", "new_source": "return ", "dry_run": true})
		}, check: refused},
		{name: "edit_symbol_apply", run: editApply, check: func(t *testing.T, f swapFixture, res *mcplib.CallToolResult) {
			requireOutsideRefusal(t, res)
			info, err := os.Lstat(filepath.Join(f.repo, filepath.FromSlash(f.rel)))
			require.NoError(t, err)
			require.NotZero(t, info.Mode()&os.ModeSymlink, "the link must not be replaced by a file holding the target's bytes")
		}},
		{name: "edit_symbol_apply_dir_link", dirLink: true, run: editApply, check: refused},
		{name: "scaffold_dry_run", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleScaffold, map[string]any{"id": f.id, "new_name": "Greet", "dry_run": true})
		}, check: refused},
		{name: "search_text_literal", run: searchText(false), check: noTextMatch},
		{name: "search_text_literal_dir_link", dirLink: true, run: searchText(false), check: noTextMatch},
		{name: "search_text_regexp", run: searchText(true), check: noTextMatch},
		{name: "search_text_regexp_dir_link", dirLink: true, run: searchText(true), check: noTextMatch},
		{name: "search_symbols_content_fallback", run: searchSymbolsCanary, check: noContentMatch},
		{name: "search_symbols_content_fallback_dir_link", dirLink: true, run: searchSymbolsCanary, check: noContentMatch},
		// get_editing_context refuses a linked file before its compressed
		// whole-file read is reached; pinned so that stays true.
		{name: "get_editing_context_compress_bodies", run: func(t *testing.T, f swapFixture) *mcplib.CallToolResult {
			return callHandler(t, f.srv.handleGetEditingContext, map[string]any{"path": f.rel, "compress_bodies": true})
		}, check: refusedUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFixture(t, tc.dirLink)
			res := tc.run(t, f)
			require.NotContains(t, toolText(res), swapCanary,
				"%s served bytes from outside the repository", tc.name)
			realOutside, err := filepath.EvalSymlinks(f.outside)
			require.NoError(t, err)
			require.NotContains(t, toolText(res), realOutside,
				"%s named the link's target outside the repository", tc.name)
			outside, err := os.ReadFile(f.outside)
			require.NoError(t, err)
			require.Equal(t, swapOutsideSource, string(outside), "%s modified the file outside the repository", tc.name)
			tc.check(t, f, res)
		})
	}
}

// TestSimulationRefusesPathsOutsideRepo covers preview_edit / simulate_chain:
// the pre-edit bytes they read become the preview, and keep:true promotes them
// into the session overlay that later reads consult, so neither a caller's
// absolute path outside the roots nor a file swapped for an outward link may
// be read.
func TestSimulationRefusesPathsOutsideRepo(t *testing.T) {
	f := newSwapFixture(t, false)
	f.srv.SetOverlayManager(daemon.NewOverlayManager(time.Minute))
	ctx := WithSessionID(context.Background(), "swap-sim")
	require.NoError(t, f.srv.OverlayManager().RegisterWithID("swap-sim", ""))
	edit := func(path string) string {
		return fmt.Sprintf(`{"documentChanges":[{"textDocument":{"uri":%q,"version":0},"edits":[{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":0}},"newText":""}]}]}`, path)
	}
	linked := filepath.Join(f.repo, filepath.FromSlash(f.rel))
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"preview_edit_absolute_outside", "preview_edit", map[string]any{"workspace_edit": edit(f.outside), "diagnostics": false}},
		{"preview_edit_swapped_link", "preview_edit", map[string]any{"workspace_edit": edit(linked), "diagnostics": false}},
		{"simulate_chain_keep_swapped_link", "simulate_chain", map[string]any{"steps": "[" + edit(linked) + "]", "keep": true, "diagnostics": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := callToolByName(t, f.srv, ctx, tc.tool, tc.args)
			require.NotContains(t, toolText(res), swapCanary)
			requireOutsideRefusal(t, res)
		})
	}
	// Nothing was promoted into the overlay for a later read to serve.
	src := callToolByName(t, f.srv, ctx, "get_symbol_source", map[string]any{"id": f.id})
	require.NotContains(t, toolText(src), swapCanary)
}

// TestReviewPackOmitsCallerSwappedForOutsideSymlink covers review_pack's
// caller tier, which reads each caller's full source from disk.
func TestReviewPackOmitsCallerSwappedForOutsideSymlink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "b.go")
	require.NoError(t, os.WriteFile(outside, []byte("package app\n\nfunc Caller() int {\n\treturn "+swapCanary+"()\n}\n"), 0o600))
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.go"), []byte("package app\n\nfunc Callee() int {\n\treturn 1\n}\n"), 0o644))
	b := filepath.Join(repo, "b.go")
	require.NoError(t, os.WriteFile(b, []byte("package app\n\nfunc Caller() int {\n\treturn Callee()\n}\n"), 0o644))
	initGitRepo(t, repo, "a.go", "b.go")
	srv := newSymlinkTestServer(t, repo)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "a.go"), []byte("package app\n\nfunc Callee() int {\n\treturn 2\n}\n"), 0o644))
	require.NoError(t, os.Remove(b))
	if err := os.Symlink(outside, b); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	res := callHandler(t, srv.handleReviewPack, map[string]any{"scope": "unstaged", "format": "json", "include_pack": true})
	require.False(t, res.IsError, toolText(res))
	require.Contains(t, toolText(res), "b.go::Caller", "the caller is still listed")
	require.NotContains(t, toolText(res), swapCanary, "its source is omitted")
}

// TestAuditAgentConfigConfinesFiles covers audit_agent_config, which echoes
// tokens and lines of each file it scans: a caller-named file or root outside
// the indexed roots is not read.
func TestAuditAgentConfigConfinesFiles(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "notes.md")
	require.NoError(t, os.WriteFile(outside, []byte("Use `"+swapCanary+"Func()` in `internal/"+swapCanary+"/file.go`.\n"), 0o600))
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte(swapIndexedSource), 0o644))
	srv := newSymlinkTestServer(t, repo)

	abs := callHandler(t, srv.handleAuditAgentConfig, map[string]any{"files": outside, "format": "json"})
	require.NotContains(t, toolText(abs), swapCanary)
	require.Contains(t, toolText(abs), `"files_scanned":0`)

	root := callHandler(t, srv.handleAuditAgentConfig, map[string]any{"root": filepath.Dir(outside), "files": "notes.md"})
	require.NotContains(t, toolText(root), swapCanary)
	requireOutsideRefusal(t, root)

	// A config file inside the repo citing paths: only those inside the roots
	// are checked for existence; an outside one is reported as unchecked
	// rather than answering whether it exists.
	outsideCited := filepath.Join(filepath.Dir(outside), "absent.go")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"),
		[]byte("See `"+outsideCited+"` and `missing/inrepo.go`.\n"), 0o644))
	cited := callHandler(t, srv.handleAuditAgentConfig, map[string]any{"files": "AGENTS.md", "format": "json"})
	require.False(t, cited.IsError, toolText(cited))
	var report struct {
		DeadPaths      []struct{ Path string } `json:"dead_paths"`
		UncheckedPaths []struct{ Path string } `json:"unchecked_paths"`
	}
	require.NoError(t, json.Unmarshal([]byte(toolText(cited)), &report))
	require.Len(t, report.DeadPaths, 1, toolText(cited))
	require.Equal(t, "missing/inrepo.go", report.DeadPaths[0].Path)
	require.Len(t, report.UncheckedPaths, 1, toolText(cited))
	require.Equal(t, outsideCited, report.UncheckedPaths[0].Path)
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

	res := navReadHello(t, swapFixture{srv: srv, id: "main.go::Hello"})
	require.False(t, res.IsError, toolText(res))
	require.Contains(t, toolText(res), swapCanary, "an in-repo link must still be served")

	astRes := callHandler(t, srv.handleSearchAST, map[string]any{"pattern": "(function_declaration) @match", "language": "go"})
	require.Contains(t, toolText(astRes), swapCanary, "search_ast must still parse an in-repo link")
}
