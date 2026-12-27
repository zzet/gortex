//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func decodeJSONToolResult(t testing.TB, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	require.NotNil(t, res)
	text, ok := singleTextContent(res)
	require.True(t, ok, "expected text content: %+v", res)
	require.False(t, res.IsError, "unexpected tool error: %s", text)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out), "invalid JSON: %s", text)
	return out
}

func cloneArgsWith(base map[string]any, extra map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func worktreeSelectorFor(checkoutID string) map[string]any {
	return map[string]any{"view": map[string]any{"kind": "worktree", "checkout_id": checkoutID}}
}

func testWorktreeView(wtRoot, repoPrefix string) *requestView {
	return &requestView{
		kind:             requestViewKindWorktree,
		viewRoot:         wtRoot,
		sourceRepoPrefix: repoPrefix,
		materialized:     &graphview.RepoView{ID: graphview.RepoViewID{RepoPrefix: repoPrefix}},
	}
}

func publishWorktreeDirtyLayer(t *testing.T, stack *viewStack, layerID string, nodes []*graph.Node, edges []*graph.Edge, maskedFiles []string) {
	t.Helper()
	genID, handle, err := stack.store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{
		OwnerKind: "dedicated_graph", GraphID: stack.graphID, LayerID: layerID,
		CheckoutID: viewTestWorktree, GenerationKind: "dirty", BaseGenerationID: stack.commit,
		TreeOID: "tree-" + layerID, CreatedAt: 5000,
	})
	require.NoError(t, err)
	handle.AddBatch(nodes, edges)
	masks := make([]store_sqlite.FileMask, len(maskedFiles))
	for i, fp := range maskedFiles {
		masks[i] = store_sqlite.FileMask{RepoPrefix: "repo", FilePath: fp, Mode: store_sqlite.OwnershipReplace}
	}
	require.NoError(t, handle.SetFileMasks(masks))
	require.NoError(t, stack.store.PublishPayloadGeneration(context.Background(), genID, 5100))
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, genID, store_sqlite.RouteActive)
}

func seedWorktreeGraphFiles(t *testing.T, stack *viewStack, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		full := filepath.Join(stack.worktreeRoot, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
}

func TestWorktreePathNormalization_CoreGraphAndEditTools(t *testing.T) {
	// 1. Multi-repo + sibling workspace: explicit worktree view from workspace root
	// and from sibling CWD (with a shared bare symbol ID in both repo and sibling).
	stack := newViewStackWithSibling(t)
	wsRoot := filepath.Dir(stack.repoRoot)
	sharedBody := "package pkg\n\nfunc Helper() string { return \"worktree-repo\" }\n"
	seedWorktreeGraphFiles(t, stack, map[string]string{
		"keep.go":           "package repo\n\nfunc Keeper() {}\n\nfunc Dirty() { Keeper() }\n",
		"edit.go":           "package repo\n\nfunc New() {}\n",
		"added.go":          "package repo\n\nfunc Fresh() {}\n",
		"pkg/util.go":       sharedBody,
		"repo/handlers.go":  "package handlers\n\nfunc Handle() {}\n",
		"sibling/helper.go": "package helper\n\nfunc Fn() {}\n",
	})
	sibUtil := filepath.Join(stack.siblingRoot, "pkg", "util.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(sibUtil), 0o755))
	require.NoError(t, os.WriteFile(sibUtil,
		[]byte("package pkg\n\nfunc Helper() string { return \"sibling-repo\" }\n"), 0o644))
	_, err := stack.srv.multiIndexer.IncrementalReindexRepoObserved("sibling", []string{sibUtil}, nil)
	require.NoError(t, err)

	publishWorktreeDirtyLayer(t, stack, "dirty-ac1",
		[]*graph.Node{
			viewFileNode("repo/keep.go", 6),
			viewRepoNode("repo/keep.go::Keeper", "Keeper", graph.KindFunction, "repo/keep.go", 3),
			viewRepoNode("repo/keep.go::Dirty", "Dirty", graph.KindFunction, "repo/keep.go", 5),
			viewFileNode("repo/repo/handlers.go", 4),
			viewRepoNode("repo/repo/handlers.go::Handle", "Handle", graph.KindFunction, "repo/repo/handlers.go", 3),
			viewFileNode("repo/pkg/util.go", 4),
			viewRepoNode("repo/pkg/util.go::Helper", "Helper", graph.KindFunction, "repo/pkg/util.go", 3),
		},
		[]*graph.Edge{
			{From: "repo/keep.go", To: "repo/keep.go::Keeper", Kind: graph.EdgeContains, FilePath: "repo/keep.go", Line: 3},
			{From: "repo/keep.go", To: "repo/keep.go::Dirty", Kind: graph.EdgeContains, FilePath: "repo/keep.go", Line: 5},
			{From: "repo/keep.go::Dirty", To: "repo/keep.go::Keeper", Kind: graph.EdgeCalls, FilePath: "repo/keep.go", Line: 5},
			{From: "repo/pkg/util.go", To: "repo/pkg/util.go::Helper", Kind: graph.EdgeContains, FilePath: "repo/pkg/util.go", Line: 3},
		},
		[]string{"repo/keep.go", "repo/pkg/util.go", "repo/repo/handlers.go"},
	)

	// Sibling CWD with explicit worktree view: bare shared symbol ID must hit repo, never sibling.
	res, err := stack.callHandler(t, stack.siblingRoot, "get_symbol_source",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"id": "pkg/util.go::Helper", "format": "json"}),
		stack.srv.handleGetSymbolSource)
	require.NoError(t, err)
	gotSrc := decodeJSONToolResult(t, res)
	require.Equal(t, "repo/pkg/util.go::Helper", gotSrc["id"])
	require.Contains(t, gotSrc["source"], "worktree-repo")

	// All four path/ID spellings from workspace root with explicit worktree view.
	keepSpellings := []string{
		"wt/keep.go",
		filepath.Join(stack.worktreeRoot, "keep.go"),
		"repo/keep.go",
		"keep.go",
	}
	for _, sp := range keepSpellings {
		res, err = stack.callHandler(t, wsRoot, "read_file", cloneArgsWith(worktreeViewArgs(), map[string]any{"path": sp}), stack.srv.handleReadFile)
		require.NoError(t, err)
		require.False(t, res.IsError, "read_file(%q): %s", sp, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "func Dirty()")

		res, err = stack.callHandler(t, wsRoot, "get_file_summary", cloneArgsWith(worktreeViewArgs(), map[string]any{"path": sp, "format": "json"}), stack.srv.handleGetFileSummary)
		require.NoError(t, err)
		require.False(t, res.IsError, "get_file_summary(%q): %s", sp, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "repo/keep.go::Keeper")

		res, err = stack.callHandler(t, wsRoot, "get_editing_context", cloneArgsWith(worktreeViewArgs(), map[string]any{"path": sp, "format": "json"}), stack.srv.handleGetEditingContext)
		require.NoError(t, err)
		require.False(t, res.IsError, "get_editing_context(%q): %s", sp, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "repo/keep.go")

		symID := sp + "::Keeper"
		res, err = stack.callHandler(t, wsRoot, "get_symbol_source", cloneArgsWith(worktreeViewArgs(), map[string]any{"id": symID, "format": "json"}), stack.srv.handleGetSymbolSource)
		require.NoError(t, err)
		src := decodeJSONToolResult(t, res)
		require.Equal(t, "repo/keep.go::Keeper", src["id"])

		res, err = stack.callHandler(t, wsRoot, "get_callers", cloneArgsWith(worktreeViewArgs(), map[string]any{"id": symID, "format": "json"}), stack.srv.handleGetCallers)
		require.NoError(t, err)
		require.False(t, res.IsError, "get_callers(%q): %s", symID, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "repo/keep.go::Dirty")

		res, err = stack.callHandler(t, wsRoot, "context_closure", cloneArgsWith(worktreeViewArgs(), map[string]any{"files": sp, "symbols": symID, "format": "json"}), stack.srv.handleContextClosure)
		require.NoError(t, err)
		require.False(t, res.IsError, "context_closure(%q): %s", sp, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "repo/keep.go")
	}

	// Physical edit_symbol inside top-level dirs matching tracked prefixes (wt/repo/... and wt/sibling/...).
	ctxWT := withRequestView(WithSessionCWD(WithSessionID(context.Background(), viewTestSession), wsRoot),
		testWorktreeView(stack.worktreeRoot, "repo"))
	for _, tc := range []struct {
		rawID, wantGraph string
	}{
		{"wt/repo/handlers.go::Handle", "repo/repo/handlers.go"},
		{"wt/sibling/helper.go::Fn", "repo/sibling/helper.go"},
	} {
		target, err := stack.srv.resolvePhysicalSymbolPath(ctxWT, requestViewFromContext(ctxWT), tc.rawID)
		require.NoError(t, err, tc.rawID)
		require.Equal(t, tc.wantGraph, target.graphPath)
	}

	for _, filter := range []string{"wt/repo", "repo/repo", filepath.Join(stack.worktreeRoot, "repo")} {
		res, err = stack.callHandler(t, wsRoot, "find_files", cloneArgsWith(worktreeViewArgs(), map[string]any{
			"path": filter, "query": ".go", "format": "json",
		}), stack.srv.handleFindFiles)
		require.NoError(t, err)
		hits := decodeJSONToolResult(t, res)["files"].([]any)
		require.Len(t, hits, 1, filter)
		require.Contains(t, viewResultText(t, res), "repo/repo/handlers.go")
	}

	// Solo-repo worktree CWD + nested .worktrees/wt checkout prefix resolution.
	solo := newViewStackWithRepos(t, false)
	seedWorktreeGraphFiles(t, solo, map[string]string{"keep.go": "package repo\n\nfunc SoloWT() {}\n"})
	res, err = solo.callHandler(t, solo.worktreeRoot, "read_file", map[string]any{"path": "keep.go"}, solo.srv.handleReadFile)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), "func SoloWT()")

	nested := newViewStackWithNestedWorktree(t)
	seedWorktreeGraphFiles(t, nested, map[string]string{"keep.go": "package repo\n\nfunc NestedWT() {}\n"})
	for _, p := range []string{".worktrees/wt/keep.go", "keep.go"} {
		ctxNested := withRequestView(WithSessionCWD(context.Background(), nested.otherRoot),
			testWorktreeView(nested.worktreeRoot, "repo"))
		abs, rel, err := nested.srv.resolveFilePath(ctxNested, p)
		require.NoError(t, err, p)
		require.Equal(t, filepath.Clean(filepath.Join(nested.worktreeRoot, "keep.go")), abs)
		require.Equal(t, "repo/keep.go", rel)
	}

	// Real git worktree: edit_file, write_file, edit_symbol, reindex_repository, review, sibling_diff_context.
	t.Setenv("GORTEX_TOOLS", "full")
	f := newRealCheckoutMutationFixture(t)
	primaryBefore, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
	require.NoError(t, err)
	wtBase := filepath.Base(f.worktree)
	wsReal := filepath.Dir(f.primary)
	ctxReal := WithSessionCWD(guardE2ESession(t, f.srv, "ac1-real"), wsReal)
	sel := worktreeSelectorFor(f.checkoutID)

	resEdit := guardE2ECall(t, f.srv, ctxReal, 1, "edit_file", cloneArgsWith(sel, map[string]any{
		"path": wtBase + "/edit.go", "old_string": "func New() {}", "new_string": "func EditedAC1() {}", "format": "json",
	}))
	require.False(t, resEdit.IsError, viewResultText(t, resEdit))
	f.awaitMutation(t, f.worktree, resEdit)

	resWrite := guardE2ECall(t, f.srv, ctxReal, 2, "write_file", cloneArgsWith(sel, map[string]any{
		"path": wtBase + "/extra.go", "content": "package repo\n\nfunc ExtraAC1() {}\n", "format": "json",
	}))
	require.False(t, resWrite.IsError, viewResultText(t, resWrite))
	f.awaitMutation(t, f.worktree, resWrite)
	checkoutMutationGit(t, f.worktree, "add", "-N", "extra.go")

	resEditSym := guardE2ECall(t, f.srv, ctxReal, 3, "edit_symbol", cloneArgsWith(sel, map[string]any{
		"id": wtBase + "/edit.go::EditedAC1", "old_source": "func EditedAC1() {}", "new_source": "func EditedAC1V2() {}", "format": "json",
	}))
	require.False(t, resEditSym.IsError, viewResultText(t, resEditSym))
	f.awaitMutation(t, f.worktree, resEditSym)

	resReindex := guardE2ECall(t, f.srv, ctxReal, 4, "reindex_repository", cloneArgsWith(sel, map[string]any{
		"path": wtBase, "paths": []any{wtBase + "/edit.go"}, "format": "json",
	}))
	reidx := decodeJSONToolResult(t, resReindex)
	require.Equal(t, "queued", reidx["status"])
	require.Equal(t, []any{"repo/edit.go"}, reidx["requested_paths"])

	resReview := guardE2ECall(t, f.srv, ctxReal, 5, "review", cloneArgsWith(sel, map[string]any{"scope": "unstaged", "format": "json"}))
	require.False(t, resReview.IsError, viewResultText(t, resReview))
	require.Contains(t, viewResultText(t, resReview), "extra.go")

	resSibDiff := guardE2ECall(t, f.srv, ctxReal, 6, "sibling_diff_context", cloneArgsWith(sel, map[string]any{
		"scope": "unstaged", "focus_file": wtBase + "/edit.go", "format": "json",
	}))
	sibDiffPayload := decodeJSONToolResult(t, resSibDiff)
	sibRows, _ := sibDiffPayload["siblings"].([]any)
	require.NotEmpty(t, sibRows, "expected extra.go in sibling_diff_context: %+v", sibDiffPayload)
	var sibFiles []string
	for _, row := range sibRows {
		if m, ok := row.(map[string]any); ok {
			if fp, _ := m["file"].(string); fp != "" {
				sibFiles = append(sibFiles, fp)
			}
		}
	}
	require.Contains(t, sibFiles, "extra.go")
	require.NotContains(t, sibFiles, "edit.go")

	// siblingRelation must not skip files whose directory name matches repoPrefix (api/api/handlers.go).
	apiGraph := graph.New()
	apiGraph.AddNode(&graph.Node{ID: "api/api/handlers.go::Handle", Name: "Handle", Kind: graph.KindFunction, FilePath: "api/api/handlers.go", RepoPrefix: "api"})
	apiGraph.AddNode(&graph.Node{ID: "api/main.go::Main", Name: "Main", Kind: graph.KindFunction, FilePath: "api/main.go", RepoPrefix: "api"})
	apiSrv := NewServer(query.NewEngine(apiGraph), apiGraph, nil, nil, zap.NewNop(), nil)
	installCommunitiesForTest(apiSrv, &analysis.CommunityResult{
		NodeToComm: map[string]string{
			"api/api/handlers.go::Handle": "comm-api",
			"api/main.go::Main":           "comm-api",
		},
	})
	apiRel, apiScore := apiSrv.siblingRelation(context.Background(), "api/handlers.go", []string{"main.go"}, "api")
	require.Equal(t, "community", apiRel)
	require.Equal(t, 100.0, apiScore)

	// In-primary nested worktree (<repoRoot>/.worktrees/wt): multi-segment worktree prefix must beat shorter tracked prefix "repo".
	inPrimaryWT := filepath.Join(stack.repoRoot, ".worktrees", "wt")
	require.NoError(t, os.MkdirAll(filepath.Join(inPrimaryWT, "pkg"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(inPrimaryWT, "pkg", "a.go"), []byte("package pkg\n\nfunc A() {}\n"), 0o644))
	ctxInPrimary := withRequestView(WithSessionCWD(context.Background(), wsRoot), testWorktreeView(inPrimaryWT, "repo"))
	for _, p := range []string{"repo/.worktrees/wt/pkg/a.go", "repo/pkg/a.go"} {
		abs, rel, err := stack.srv.resolveFilePath(ctxInPrimary, p)
		require.NoError(t, err, p)
		require.Equal(t, filepath.Clean(filepath.Join(inPrimaryWT, "pkg", "a.go")), abs)
		require.Equal(t, "repo/pkg/a.go", rel)
	}
	require.Equal(t, "repo", stack.srv.resolveRepoPrefixForRequest(ctxInPrimary, "repo/.worktrees/wt"))
	inPrimaryCtrl := &checkoutControlScope{
		Checkout:   store_sqlite.Checkout{CheckoutID: viewTestWorktree, RootPath: inPrimaryWT},
		RepoPrefix: "repo", CheckoutScoped: true,
	}
	require.NoError(t, stack.srv.validateCheckoutRepoSelector(ctxInPrimary, inPrimaryCtrl, "repo/.worktrees/wt"))
	reidxPaths, err := stack.srv.normalizeAndValidateReindexPaths(ctxInPrimary, inPrimaryCtrl, "repo/.worktrees/wt", []string{"repo/.worktrees/wt/pkg/a.go"})
	require.NoError(t, err)
	require.Equal(t, []string{"repo/pkg/a.go"}, reidxPaths)
	reqInPrimary := mcplib.CallToolRequest{}
	reqInPrimary.Params.Arguments = map[string]any{"path": "repo/.worktrees/wt/pkg"}
	pfInPrimary := stack.srv.resolvePathFilter(ctxInPrimary, reqInPrimary, fieldQuery{})
	require.Equal(t, []string{"pkg"}, pfInPrimary.paths)
	require.Equal(t, "repo", pfInPrimary.pinnedRepo)

	// A real top-level directory shadows the nested alias for new files too.
	collision := filepath.Join(inPrimaryWT, ".worktrees")
	require.NoError(t, os.Mkdir(collision, 0o755))
	ctxNested := withRequestView(WithSessionCWD(context.Background(), stack.repoRoot), testWorktreeView(inPrimaryWT, "repo"))
	abs, rel, err := stack.srv.resolveFilePath(ctxNested, ".worktrees/wt/new.go")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(collision, "wt", "new.go"), abs)
	require.Equal(t, "repo/.worktrees/wt/new.go", rel)

	primaryAfter, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
	require.NoError(t, err)
	require.Equal(t, string(primaryBefore), string(primaryAfter), "primary checkout must remain untouched")
}

func TestWorktreePathNormalization_PathFiltersAndRepoAlias(t *testing.T) {
	stack := newViewStackWithSibling(t)
	wsRoot := filepath.Dir(stack.repoRoot)
	// Add sub/ files in both repo worktree and sibling repo (sharing token & symbol prefix).
	seedWorktreeGraphFiles(t, stack, map[string]string{
		"sub/alpha.go":      "package sub\n\nfunc SharedNeedleAlpha() {}\n",
		"sub/beta.go":       "package sub\n\nfunc SharedNeedleBeta() {}\n",
		"top/other.go":      "package top\n\nfunc SharedNeedleTop() {}\n",
		"sibling/helper.go": "package helper\n\nfunc ForeignHijackWT() {}\n",
	})
	sibSub := filepath.Join(stack.siblingRoot, "sub", "sib.go")
	sibHelper := filepath.Join(stack.siblingRoot, "helper.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(sibSub), 0o755))
	require.NoError(t, os.WriteFile(sibSub,
		[]byte("package sub\n\nfunc SharedNeedleSibling() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(sibHelper,
		[]byte("package sibling\n\nfunc ForeignHijackSibling() {}\n"), 0o644))
	_, err := stack.srv.multiIndexer.IncrementalReindexRepoObserved("sibling", []string{sibSub, sibHelper}, nil)
	require.NoError(t, err)
	// Add an external unowned node (RepoPrefix == "") to verify disjoint repo/path filters never leak it via filters_relaxed.
	stack.store.AddBatch([]*graph.Node{
		{ID: "ext::SharedNeedleExternal", Name: "SharedNeedleExternal", Kind: graph.KindFunction, FilePath: "sub/ext.go", RepoPrefix: ""},
	}, nil)

	publishWorktreeDirtyLayer(t, stack, "dirty-ac2",
		[]*graph.Node{
			viewFileNode("repo/sub/alpha.go", 4),
			viewFileNode("repo/sub/beta.go", 4),
			viewFileNode("repo/top/other.go", 4),
			viewFileNode("repo/sibling/helper.go", 4),
			viewRepoNode("repo/sub/alpha.go::SharedNeedleAlpha", "SharedNeedleAlpha", graph.KindFunction, "repo/sub/alpha.go", 3),
			viewRepoNode("repo/sub/beta.go::SharedNeedleBeta", "SharedNeedleBeta", graph.KindFunction, "repo/sub/beta.go", 3),
			viewRepoNode("repo/top/other.go::SharedNeedleTop", "SharedNeedleTop", graph.KindFunction, "repo/top/other.go", 3),
			viewRepoNode("repo/sibling/helper.go::ForeignHijackWT", "ForeignHijackWT", graph.KindFunction, "repo/sibling/helper.go", 3),
		},
		[]*graph.Edge{
			{From: "repo/sub/alpha.go", To: "repo/sub/alpha.go::SharedNeedleAlpha", Kind: graph.EdgeContains, FilePath: "repo/sub/alpha.go", Line: 3},
			{From: "repo/sub/beta.go", To: "repo/sub/beta.go::SharedNeedleBeta", Kind: graph.EdgeContains, FilePath: "repo/sub/beta.go", Line: 3},
			{From: "repo/top/other.go", To: "repo/top/other.go::SharedNeedleTop", Kind: graph.EdgeContains, FilePath: "repo/top/other.go", Line: 3},
			{From: "repo/sibling/helper.go", To: "repo/sibling/helper.go::ForeignHijackWT", Kind: graph.EdgeContains, FilePath: "repo/sibling/helper.go", Line: 3},
		},
		[]string{"repo/sub/alpha.go", "repo/sub/beta.go", "repo/top/other.go", "repo/sibling/helper.go"},
	)

	jsonFieldText := func(res *mcplib.CallToolResult, key string) string {
		m := decodeJSONToolResult(t, res)
		b, err := json.Marshal(m[key])
		require.NoError(t, err)
		return string(b)
	}

	pathSpellings := []string{"wt/sub", filepath.Join(stack.worktreeRoot, "sub"), "repo/sub", "sub"}
	// Ready routed worktree from workspace root with explicit view and NO repo arg.
	for _, p := range pathSpellings {
		// search_text
		res, err := stack.callHandler(t, wsRoot, "search_text", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedle", "path": p, "format": "json"}), stack.srv.handleSearchText)
		require.NoError(t, err)
		text := jsonFieldText(res, "matches")
		require.Contains(t, text, "repo/sub/alpha.go")
		require.NotContains(t, text, "sibling/")
		require.NotContains(t, text, "top/other.go")

		// find_files
		res, err = stack.callHandler(t, wsRoot, "find_files", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "alpha", "path": p, "format": "json"}), stack.srv.handleFindFiles)
		require.NoError(t, err)
		text = jsonFieldText(res, "files")
		require.Contains(t, text, "repo/sub/alpha.go")
		require.NotContains(t, text, "sibling/")

		// search_symbols (explicit path + indexed lane via debug:true)
		res, err = stack.callHandler(t, wsRoot, "search_symbols", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedle", "path": p, "debug": true, "format": "json"}), stack.srv.handleSearchSymbols)
		require.NoError(t, err)
		payload := decodeJSONToolResult(t, res)
		require.Nil(t, payload["filters_relaxed"], "unexpected filters_relaxed for path=%q", p)
		raw := jsonFieldText(res, "results")
		require.Contains(t, raw, "repo/sub/alpha.go::SharedNeedleAlpha")
		require.NotContains(t, raw, "sibling/")
		require.NotContains(t, raw, "SharedNeedleTop")

		// smart_context
		res, err = stack.callHandler(t, wsRoot, "smart_context", cloneArgsWith(worktreeViewArgs(), map[string]any{"task": "SharedNeedleAlpha", "path": p, "format": "json"}), stack.srv.handleSmartContext)
		require.NoError(t, err)
		raw = jsonFieldText(res, "relevant_symbols")
		require.Contains(t, raw, "repo/sub/alpha.go")
		require.NotContains(t, raw, "sibling/")
	}

	// Whole-checkout path spellings + inline repo:/path: (including Windows backslash inline path).
	for _, q := range []string{"SharedNeedle repo:wt", "SharedNeedle repo:repo", `SharedNeedle path:sub\alpha.go`, "SharedNeedle path:wt/sub repo:wt"} {
		res, err := stack.callHandler(t, wsRoot, "search_symbols", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": q, "debug": true, "format": "json"}), stack.srv.handleSearchSymbols)
		require.NoError(t, err)
		payload := decodeJSONToolResult(t, res)
		require.Nil(t, payload["filters_relaxed"], "filters_relaxed on %q", q)
		raw := jsonFieldText(res, "results")
		require.Contains(t, raw, "repo/sub/alpha.go::SharedNeedleAlpha")
		require.NotContains(t, raw, "sibling/")
	}
	for _, whole := range []string{"wt", "repo", stack.worktreeRoot} {
		res, err := stack.callHandler(t, wsRoot, "find_files", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "alpha", "path": whole, "format": "json"}), stack.srv.handleFindFiles)
		require.NoError(t, err)
		raw := jsonFieldText(res, "files")
		require.Contains(t, raw, "repo/sub/alpha.go")
		require.NotContains(t, raw, "sibling/")
	}

	// 2-page JSON search_symbols indexed v2 cursor continuation under worktree-prefixed path filter.
	page1Res, err := stack.callHandler(t, wsRoot, "search_symbols",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedle", "path": "wt/sub", "limit": 1, "debug": true, "format": "json"}),
		stack.srv.handleSearchSymbols)
	require.NoError(t, err)
	page1 := decodeJSONToolResult(t, page1Res)
	cursor, _ := page1["next_cursor"].(string)
	require.NotEmpty(t, cursor, "expected next_cursor on page 1: %+v", page1)
	require.False(t, strings.HasPrefix(cursor, "source:"), "expected indexed v2 cursor, got %q", cursor)
	page2Res, err := stack.callHandler(t, wsRoot, "search_symbols",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedle", "path": "wt/sub", "limit": 1, "debug": true, "cursor": cursor, "format": "json"}),
		stack.srv.handleSearchSymbols)
	require.NoError(t, err)
	page2 := decodeJSONToolResult(t, page2Res)
	require.NotEmpty(t, page2["results"], "page 2 cursor continuation must succeed: %+v", page2)
	require.NotEqual(t, page1["results"], page2["results"], "page 2 must advance past page 1")

	changedPage, err := stack.callHandler(t, wsRoot, "search_symbols",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedle", "repo": "sibling", "path": "wt/sub", "limit": 1, "debug": true, "cursor": cursor, "format": "json"}),
		stack.srv.handleSearchSymbols)
	require.NoError(t, err)
	require.True(t, changedPage.IsError)
	require.Contains(t, viewResultText(t, changedPage), "scope, or view changed")

	// Multi-entry path unions: wt,sub (own), repo,sibling/sub, and wt/sub,sibling/sub.
	unionRes, err := stack.callHandler(t, wsRoot, "find_files",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "other", "path": "wt,sub", "format": "json"}),
		stack.srv.handleFindFiles)
	require.NoError(t, err)
	require.Contains(t, viewResultText(t, unionRes), "repo/top/other.go")
	for _, unionPath := range []string{"repo,sibling/sub", "wt/sub,sibling/sub"} {
		resFiles, err := stack.callHandler(t, wsRoot, "find_files",
			cloneArgsWith(worktreeViewArgs(), map[string]any{"query": ".go", "path": unionPath, "format": "json"}),
			stack.srv.handleFindFiles)
		require.NoError(t, err)
		txt := viewResultText(t, resFiles)
		require.Contains(t, txt, "repo/sub/alpha.go", unionPath)
		require.Contains(t, txt, "sibling/sub/sib.go", unionPath)

		resSyms, err := stack.callHandler(t, wsRoot, "search_symbols",
			cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedle", "path": unionPath, "debug": true, "format": "json"}),
			stack.srv.handleSearchSymbols)
		require.NoError(t, err)
		symTxt := viewResultText(t, resSyms)
		require.Contains(t, symTxt, "SharedNeedleAlpha", unionPath)
		require.Contains(t, symTxt, "SharedNeedleSibling", unionPath)
	}

	// Omitted-repo path:"sibling/helper.go" must hit sibling repo even when <wt>/sibling/helper.go exists;
	// explicit repo:"repo" + path:"sibling/helper.go" stays scoped to <wt>/sibling/helper.go.
	for _, fn := range []struct {
		name, field string
		call        func() (*mcplib.CallToolResult, error)
	}{
		{"find_files", "files", func() (*mcplib.CallToolResult, error) {
			return stack.callHandler(t, wsRoot, "find_files", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "helper", "path": "sibling/helper.go", "format": "json"}), stack.srv.handleFindFiles)
		}},
		{"search_symbols", "results", func() (*mcplib.CallToolResult, error) {
			return stack.callHandler(t, wsRoot, "search_symbols", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "ForeignHijack", "path": "sibling/helper.go", "debug": true, "format": "json"}), stack.srv.handleSearchSymbols)
		}},
		{"search_text", "matches", func() (*mcplib.CallToolResult, error) {
			return stack.callHandler(t, wsRoot, "search_text", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "ForeignHijack", "path": "sibling/helper.go", "format": "json"}), stack.srv.handleSearchText)
		}},
	} {
		r, err := fn.call()
		require.NoError(t, err, fn.name)
		txt := jsonFieldText(r, fn.field)
		require.Contains(t, txt, "sibling/helper.go", fn.name)
		require.NotContains(t, txt, "repo/sibling/helper.go", fn.name)
		require.NotContains(t, txt, "ForeignHijackWT", fn.name)
	}
	explicitRepoForeignPath, err := stack.callHandler(t, wsRoot, "search_symbols",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "ForeignHijack", "repo": "repo", "path": "sibling/helper.go", "debug": true, "format": "json"}),
		stack.srv.handleSearchSymbols)
	require.NoError(t, err)
	require.Contains(t, viewResultText(t, explicitRepoForeignPath), "repo/sibling/helper.go::ForeignHijackWT")
	require.NotContains(t, viewResultText(t, explicitRepoForeignPath), "ForeignHijackSibling")

	// A qualified text filter selects exactly one side of the name collision.
	for _, path := range []string{"repo/sibling", "wt/sibling", filepath.Join(stack.worktreeRoot, "sibling")} {
		res, err := stack.callHandler(t, wsRoot, "search_text", cloneArgsWith(worktreeViewArgs(), map[string]any{
			"query": "ForeignHijack", "path": path, "format": "json",
		}), stack.srv.handleSearchText)
		require.NoError(t, err)
		hits := jsonFieldText(res, "matches")
		require.Contains(t, hits, "repo/sibling/helper.go", path)
		require.NotContains(t, hits, "ForeignHijackSibling", path)
	}

	// smart_context with foreign entry_point:"sibling/sibling.go" must not pin away the sibling entry point.
	scForeign, err := stack.callHandler(t, wsRoot, "smart_context",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"task": "inspect sibling", "entry_point": "sibling/sibling.go", "format": "json"}),
		stack.srv.handleSmartContext)
	require.NoError(t, err)
	require.Contains(t, viewResultText(t, scForeign), "sibling/sibling.go")

	scRestricted, err := stack.callHandler(t, wsRoot, "smart_context",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"repo": "sibling", "task": "SharedNeedleSibling", "entry_point": "wt/sub/alpha.go::SharedNeedleAlpha", "format": "json"}),
		stack.srv.handleSmartContext)
	require.NoError(t, err)
	seeds := jsonFieldText(scRestricted, "relevant_symbols")
	require.Contains(t, seeds, "sibling/sub/sib.go")
	require.NotContains(t, seeds, "repo/sub/alpha.go")
	require.NotContains(t, decodeJSONToolResult(t, scRestricted), "entry_file_symbols")

	// Conflicting repo:"sibling" + path:"wt/sub" must short-circuit with 0 hits, no _truncated_by_limit, no filters_relaxed, no external-node leak.
	conflictRes, err := stack.callHandler(t, wsRoot, "search_symbols",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedle", "repo": "sibling", "path": "wt/sub", "debug": true, "format": "json"}),
		stack.srv.handleSearchSymbols)
	require.NoError(t, err)
	conflictPayload := decodeJSONToolResult(t, conflictRes)
	require.EqualValues(t, 0, conflictPayload["total"])
	require.Nil(t, conflictPayload["filters_relaxed"])
	require.NotContains(t, viewResultText(t, conflictRes), "SharedNeedleExternal")
	require.NotContains(t, viewResultText(t, conflictRes), "SharedNeedleAlpha")
	require.NotContains(t, viewResultText(t, conflictRes), "SharedNeedleSibling")

	conflictTextRes, err := stack.callHandler(t, wsRoot, "search_text",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedle", "repo": "sibling", "path": "wt/sub", "limit": 1, "format": "json"}),
		stack.srv.handleSearchText)
	require.NoError(t, err)
	conflictTextPayload := decodeJSONToolResult(t, conflictTextRes)
	require.EqualValues(t, 0, conflictTextPayload["count"])
	_, hasTrunc := conflictTextPayload["_truncated_by_limit"]
	require.False(t, hasTrunc, "disjoint search_text must not report _truncated_by_limit")

	// Pending/source-scoped worktree: source scanner serves hits without view_building.
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, 0, store_sqlite.RoutePending)
	for _, p := range pathSpellings {
		res, err := stack.callHandler(t, wsRoot, "search_text", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedleAlpha", "path": p, "format": "json"}), stack.srv.handleSearchText)
		require.NoError(t, err)
		require.False(t, res.IsError, "pending search_text(%q): %s", p, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "repo/sub/alpha.go")

		res, err = stack.callHandler(t, wsRoot, "search_symbols", cloneArgsWith(worktreeViewArgs(), map[string]any{"query": "SharedNeedleAlpha", "path": p, "format": "json"}), stack.srv.handleSearchSymbols)
		require.NoError(t, err)
		require.False(t, res.IsError, "pending search_symbols(%q): %s", p, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "repo/sub/alpha.go::SharedNeedleAlpha")
	}
}

func TestSearchText_PathFilterDistinguishesRepoFromDirectory(t *testing.T) {
	repos := []string{"docs", "app"}
	whole := compileSearchPaths([]string{"docs"}, repos)
	require.True(t, whole.match("docs", "index.md"))
	require.False(t, whole.match("app", "docs/index.md"))
	nested := compileSearchPaths([]string{"app/docs"}, repos)
	require.False(t, nested.match("docs", "index.md"))
	require.True(t, nested.match("app", "docs/index.md"))
}

func TestWorktreePathNormalization_MixedTextSearch(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	f := newRealCheckoutMutationFixture(t)
	base := filepath.Dir(f.primary)
	sibling := writeViewRepo(t, filepath.Join(base, "sibling"), "checkout-mutations", map[string]string{
		"other.go": "package sibling\nfunc Other() {}\n",
	})
	_, err := f.srv.multiIndexer.TrackRepoCtx(t.Context(), config.RepoEntry{Path: sibling, Name: "sibling"})
	require.NoError(t, err)
	ctx := WithSessionCWD(guardE2ESession(t, f.srv, "mixed-text"), base)
	for i, useRegexp := range []bool{false, true} {
		res := guardE2ECall(t, f.srv, ctx, i+1, "search_text", cloneArgsWith(worktreeSelectorFor(f.checkoutID), map[string]any{
			"query": "func ", "regexp": useRegexp, "path": "wt/edit.go,sibling/other.go", "format": "json",
		}))
		matches := decodeJSONToolResult(t, res)["matches"]
		data, err := json.Marshal(matches)
		require.NoError(t, err)
		require.Contains(t, string(data), "func New()")
		require.Contains(t, string(data), "func Other()")
		require.NotContains(t, string(data), "func Old()")
	}
}

func TestWorktreePathNormalization_PendingWithdrawnWindowLifecycle(t *testing.T) {
	linkedPendingEnv(t)
	gate := indexer.NewViewBuildGate()
	gate.Open()
	t.Cleanup(gate.Open)
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) {
		l.SetBuildGate(gate)
	})
	f.srv.mutationReindexWait = 20 * time.Millisecond
	editPath := filepath.Join(f.worktree, "edit.go")
	ctx := WithSessionCWD(guardE2ESession(t, f.srv, "ac3-pending"), f.worktree)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	t.Cleanup(cancel)

	// 1. Hold background publication on build gate, then edit by absolute path inside the checkout.
	releaseGate, err := gate.Acquire(ctx, indexer.ViewBuildInteractive)
	require.NoError(t, err)
	releaseGate = sync.OnceFunc(releaseGate)
	t.Cleanup(releaseGate)
	written := guardE2ECall(t, f.srv, ctx, 1, "edit_file", map[string]any{
		"path": editPath, "old_string": "func New() {}",
		"new_string": "func PendingBase() { Old() }\n\nfunc AddedPending() {}", "format": "json",
	})
	ack := lifecycleResultPayload(t, written)
	require.Equal(t, "committed", ack["disk_status"])
	require.Equal(t, "pending", ack["graph_status"])
	pendingRoute, found, err := f.store.Catalog().GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.RoutePending, pendingRoute.State)
	require.Zero(t, pendingRoute.DirtyGenerationID)

	// 2. mutation_status with a DIFFERENT path spelling matches the receipt and stays viewless.
	for _, sp := range []string{editPath, "repo/edit.go", "edit.go"} {
		res := guardE2ECall(t, f.srv, ctx, 2, "mutation_status", map[string]any{"path": sp, "format": "json"})
		status := lifecycleResultPayload(t, res)
		require.Equal(t, true, status["found"], "mutation_status(%q): %+v", sp, status)
		require.Equal(t, "committed", status["disk_status"])
	}
	var sawNilView bool
	req := mcplib.CallToolRequest{}
	req.Params.Name = "mutation_status"
	req.Params.Arguments = map[string]any{"path": "edit.go"}
	_, err = f.srv.wrapToolHandler(func(hctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		sawNilView = requestViewFromContext(hctx) == nil && checkoutControlFromContext(hctx) != nil && requestViewPathRoot(hctx).root != ""
		return mcplib.NewToolResultText(`{"ok":true}`), nil
	})(ctx, req)
	require.NoError(t, err)
	require.True(t, sawNilView, "mutation_status must stay viewless while exposing checkout root")

	// 3. Pending-window reads: get_file_summary (with projected freshness) and legacy get_symbol_source.
	summaryRes := guardE2ECall(t, f.srv, ctx, 3, "get_file_summary", map[string]any{"path": "edit.go", "format": "json"})
	summaryPayload := decodeJSONToolResult(t, summaryRes)
	require.Contains(t, viewResultText(t, summaryRes), "AddedPending")
	freshnessMap, _ := summaryPayload["freshness"].(map[string]any)
	require.NotNil(t, freshnessMap, "expected freshness block on projected get_file_summary: %+v", summaryPayload)
	require.Equal(t, "projected", freshnessMap["file_view"])
	require.Equal(t, true, freshnessMap["readback_exact"])

	for _, symID := range []string{"edit.go::AddedPending", editPath + "::AddedPending"} {
		srcRes := guardE2ECall(t, f.srv, ctx, 4, "get_symbol_source", map[string]any{"id": symID, "format": "json"})
		src := lifecycleResultPayload(t, srcRes)
		require.Equal(t, "repo/edit.go::AddedPending", src["id"])
		require.Contains(t, src["source"], "func AddedPending()")
	}

	// 4. Real second edit_symbol with a bare ID during the pending window.
	editSymRes := guardE2ECall(t, f.srv, ctx, 5, "edit_symbol", map[string]any{
		"id": "edit.go::AddedPending", "old_source": "func AddedPending() {}", "new_source": "func AddedPendingV2() {}", "format": "json",
	})
	require.False(t, editSymRes.IsError, viewResultText(t, editSymRes))

	// 5. rename_symbol through middleware refuses with view_building during pending window;
	// direct handleRenameSymbol under an active routed worktree view positively verifies:
	// (a) newly added pending symbol returns symbol_edit_pending with canonical repo/... ID, and
	// (b) an existing indexed symbol with a lagging worktree receipt downgrades to provisional with canonical repo/... sites.
	renameBuilding := guardE2ECall(t, f.srv, ctx, 6, "rename_symbol", map[string]any{
		"id": "edit.go::AddedPendingV2", "new_name": "AddedPendingV3", "dry_run": true, "format": "json",
	})
	require.True(t, renameBuilding.IsError)
	require.Contains(t, viewResultText(t, renameBuilding), "view_building")

	wtDirectCtx := withRequestView(ctx, testWorktreeView(f.worktree, "repo"))
	reqRenamePending := mcplib.CallToolRequest{}
	reqRenamePending.Params.Name = "rename_symbol"
	reqRenamePending.Params.Arguments = map[string]any{
		"id": "edit.go::AddedPendingV2", "new_name": "AddedPendingV3", "dry_run": true, "format": "json",
	}
	directPendingRes, err := f.srv.handleRenameSymbol(wtDirectCtx, reqRenamePending)
	require.NoError(t, err)
	require.True(t, directPendingRes.IsError)
	var pendingErrPayload map[string]any
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, directPendingRes)), &pendingErrPayload))
	require.Equal(t, string(ErrCodeSymbolEditPending), pendingErrPayload["error_code"])
	require.Contains(t, viewResultText(t, directPendingRes), "repo/edit.go::AddedPendingV2")
	require.NotContains(t, viewResultText(t, directPendingRes), editPath+"::AddedPendingV2")

	// Existing indexed symbol with lagging worktree receipt downgrades to provisional with canonical repo/... sites.
	f.srv.mutationReceipts.Store("r-rename-lag", &mutationReceipt{id: "r-rename-lag", path: editPath, repo: "repo", done: make(chan struct{})})
	t.Cleanup(func() { f.srv.mutationReceipts.Delete("r-rename-lag") })
	reqRenameProv := mcplib.CallToolRequest{}
	reqRenameProv.Params.Name = "rename_symbol"
	reqRenameProv.Params.Arguments = map[string]any{
		"id": "edit.go::Old", "new_name": "OldRenamed", "dry_run": true, "format": "json",
	}
	directProvRes, err := f.srv.handleRenameSymbol(wtDirectCtx, reqRenameProv)
	require.NoError(t, err)
	provPayload := decodeJSONToolResult(t, directProvRes)
	require.GreaterOrEqual(t, provPayload["provisional_site_count"], float64(1))
	require.Equal(t, true, provPayload["manual_required"])
	provEdits, _ := provPayload["edits"].([]any)
	require.NotEmpty(t, provEdits, "expected provisional edits: %+v", provPayload)
	firstProv, _ := provEdits[0].(map[string]any)
	require.Equal(t, "provisional", firstProv["confidence"])
	require.Equal(t, "repo/edit.go", firstProv["file"])
	require.NotContains(t, viewResultText(t, directProvRes), editPath)
	f.srv.mutationReceipts.Delete("r-rename-lag")

	// 6. Unblock publication and verify post-publication require_exact:true read returns exact worktree symbol.
	releaseGate()
	require.Eventually(t, func() bool {
		res := guardE2ECall(t, f.srv, ctx, 7, "get_symbol_source", map[string]any{
			"id": "edit.go::AddedPendingV2", "require_exact": true, "format": "json",
		})
		return !res.IsError && strings.Contains(viewResultText(t, res), "func AddedPendingV2()")
	}, 20*time.Second, 50*time.Millisecond)

	// 7. Default facade-v1 surface: read(operation:"source", target:{symbol:"edit.go::..."}) during pending window,
	// asserting canonical id and isolation from a colliding symbol in primary s.graph.
	t.Run("facade_v1_pending_read_source", func(t *testing.T) {
		t.Setenv("GORTEX_TOOLS", "facade-v1")
		t.Setenv("GORTEX_PROJECTION", "1")
		t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
		selectedProjectionRegistry(t)
		fgate := indexer.NewViewBuildGate()
		fgate.Open()
		t.Cleanup(fgate.Open)
		ff := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) {
			l.SetBuildGate(fgate)
		})
		ff.srv.mutationReindexWait = 20 * time.Millisecond
		// Seed a colliding symbol with the same canonical ID into primary s.graph to verify facade never touches primary.
		ff.store.AddBatch([]*graph.Node{
			viewRepoNode("repo/edit.go::FacadePending", "FacadePending", graph.KindFunction, "repo/edit.go", 1),
		}, nil)
		fRelease, err := fgate.Acquire(t.Context(), indexer.ViewBuildInteractive)
		require.NoError(t, err)
		fRelease = sync.OnceFunc(fRelease)
		t.Cleanup(fRelease)
		fEdit := ff.facade(t, ff.worktree, "edit", map[string]any{
			"operation": "file", "target": map[string]any{"file": "edit.go"},
			"match": "func New() {}", "replacement": "func FacadeBase() {}\n\nfunc FacadePending() { /* worktree-only */ }",
			"format": "json",
		})
		require.False(t, fEdit.IsError, viewResultText(t, fEdit))
		facadeRes := ff.facade(t, ff.worktree, "read", map[string]any{
			"operation": "source", "target": map[string]any{"symbol": "edit.go::FacadePending"},
		})
		facadePayload := decodeJSONToolResult(t, facadeRes)
		require.Equal(t, "repo/edit.go::FacadePending", facadePayload["id"])
		require.Contains(t, facadePayload["source"], "worktree-only")
		fRelease()
	})
}

func TestWorktreePathNormalization_UnroutedIsolationPreserved(t *testing.T) {
	stack := newViewStack(t)
	seedWorktreeGraphFiles(t, stack, map[string]string{
		"keep.go": "package repo\n\nfunc WorktreeKeeper() {}\n",
		"edit.go": "package repo\n\nfunc WorktreeEdit() {}\n",
	})
	wtKeepAbs := filepath.Join(stack.worktreeRoot, "keep.go")
	wtEditBefore, err := os.ReadFile(filepath.Join(stack.worktreeRoot, "edit.go"))
	require.NoError(t, err)

	// Exact synthetic IDs in a solo repository aren't filesystem paths.
	solo := newViewStackWithRepos(t, false)
	solo.store.AddBatch([]*graph.Node{{ID: "module::go:stdlib", Kind: graph.KindModule, Name: "stdlib", FilePath: "external::go:std"}}, nil)
	module, err := solo.callHandler(t, solo.repoRoot, "get_symbol", map[string]any{"id": "module::go:stdlib", "detail": "full", "format": "json"}, solo.srv.handleGetSymbol)
	require.NoError(t, err)
	payload := decodeJSONToolResult(t, module)
	require.Contains(t, payload, "node")
	require.Equal(t, "module::go:stdlib", payload["node"].(map[string]any)["id"])

	// Unrouted absolute read_file into ready routed worktree still succeeds (PR #1485).
	res, err := stack.callHandler(t, stack.repoRoot, "read_file", map[string]any{"path": wtKeepAbs}, stack.srv.handleReadFile)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), "func WorktreeKeeper()")

	// Unrouted relative wt/keep.go must NOT map to repo/keep.go or auto-switch views.
	res, err = stack.callHandler(t, stack.repoRoot, "get_file_summary", map[string]any{"path": "wt/keep.go", "format": "json"}, stack.srv.handleGetFileSummary)
	require.NoError(t, err)
	require.NotContains(t, viewResultText(t, res), "repo/keep.go::Keeper")

	res, err = stack.callHandler(t, stack.repoRoot, "edit_file", map[string]any{
		"path": "wt/keep.go", "old_string": "func Keeper() {}", "new_string": "func Hijacked() {}",
	}, stack.srv.handleEditFile)
	require.NoError(t, err)
	require.True(t, res.IsError, "unrouted relative worktree path edit must fail")

	// Explicit repo/edit.go edit from primary CWD still edits primary checkout, not worktree.
	res, err = stack.callHandler(t, stack.repoRoot, "edit_file", map[string]any{
		"path": "repo/edit.go", "old_string": "func Old() {}", "new_string": "func PrimaryEdited() {}",
	}, stack.srv.handleEditFile)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	primaryAfter, err := os.ReadFile(filepath.Join(stack.repoRoot, "edit.go"))
	require.NoError(t, err)
	require.Contains(t, string(primaryAfter), "PrimaryEdited")
	wtEditAfter, err := os.ReadFile(filepath.Join(stack.worktreeRoot, "edit.go"))
	require.NoError(t, err)
	require.Equal(t, string(wtEditBefore), string(wtEditAfter))
}

func TestWorktreePathNormalization_QualifiedSymbolMiss(t *testing.T) {
	stack := newViewStackWithSibling(t)
	const canonical = "repo/sibling/x.go::Local"
	file := filepath.Join(stack.repoRoot, "sibling", "x.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(t, os.WriteFile(file, []byte("package sibling\n\nfunc Local() {}\n"), 0o644))
	_, err := stack.srv.multiIndexer.IncrementalReindexRepoObserved("repo", []string{file}, nil)
	require.NoError(t, err)
	res, err := stack.callHandler(t, stack.repoRoot, "get_symbol", map[string]any{"id": canonical, "format": "json"}, stack.srv.handleGetSymbol)
	require.NoError(t, err)
	require.Equal(t, canonical, decodeJSONToolResult(t, res)["id"])
	// The CWD fallback must not turn a miss in sibling into a hit in repo.
	const qualified = "sibling/x.go::Local"
	res, err = stack.callHandler(t, stack.repoRoot, "get_symbol", map[string]any{"id": qualified, "format": "json"}, stack.srv.handleGetSymbol)
	require.NoError(t, err)
	missing := decodeJSONToolResult(t, res)
	require.Equal(t, string(ErrCodeSymbolNotFound), missing["condition"])
	require.Equal(t, qualified, missing["data"].(map[string]any)["id"])
	// The answer names the full id instead.
	require.Contains(t, viewResultText(t, res), canonical)

	// A symbol that only a repository outside the workspace has is never named.
	hidden := filepath.Join(filepath.Dir(stack.repoRoot), "other", "sibling", "x.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(hidden), 0o755))
	require.NoError(t, os.WriteFile(hidden, []byte("package sibling\n\nfunc Hidden() {}\n"), 0o644))
	_, err = stack.srv.multiIndexer.IncrementalReindexRepoObserved("other", []string{hidden}, nil)
	require.NoError(t, err)
	require.NotNil(t, stack.srv.graph.GetNode("other/sibling/x.go::Hidden"))
	res, err = stack.callHandler(t, stack.repoRoot, "get_symbol", map[string]any{"id": "sibling/x.go::Hidden", "format": "json"}, stack.srv.handleGetSymbol)
	require.NoError(t, err)
	require.Equal(t, string(ErrCodeSymbolNotFound), decodeJSONToolResult(t, res)["condition"])
	require.NotContains(t, viewResultText(t, res), "other/")

	res, err = stack.callHandler(t, filepath.Dir(stack.repoRoot), "get_symbol", cloneArgsWith(worktreeViewArgs(), map[string]any{
		"id": "wt/keep.go::Absent", "format": "json",
	}), stack.srv.handleGetSymbol)
	require.NoError(t, err)
	payload := decodeJSONToolResult(t, res)
	data := payload["data"].(map[string]any)
	require.Equal(t, "repo/keep.go::Absent", data["id"])
	require.Equal(t, "wt/keep.go::Absent", data["requested_id"])
	require.Contains(t, payload["message"], data["requested_id"])
}

func TestWorktreePathNormalization_SiblingAndDirectoryCollisions(t *testing.T) {
	stack := newViewStackWithSibling(t)
	seedWorktreeGraphFiles(t, stack, map[string]string{
		"README.md":   "# root readme\n",
		"wt/notes.go": "package wt\n\nfunc RealTopDirNotes() {}\n",
	})
	// Under worktree CWD wt/: sibling/sibling.go and repo:sibling must stay in sibling.
	res, err := stack.callHandler(t, stack.worktreeRoot, "read_file", map[string]any{"path": "sibling/sibling.go"}, stack.srv.handleReadFile)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), "func Sibling()")

	res, err = stack.callHandler(t, stack.worktreeRoot, "find_files", map[string]any{"query": "sibling", "repo": "sibling", "format": "json"}, stack.srv.handleFindFiles)
	require.NoError(t, err)
	require.Contains(t, viewResultText(t, res), "sibling/sibling.go")

	// Real top-level dir wt/ wins over worktree basename stripping for both wt/notes.go and repo/wt/notes.go.
	ctx := withRequestView(WithSessionCWD(context.Background(), stack.worktreeRoot),
		testWorktreeView(stack.worktreeRoot, "repo"))
	for _, p := range []string{"wt/notes.go", "repo/wt/notes.go"} {
		abs, rel, err := stack.srv.resolveFilePath(ctx, p)
		require.NoError(t, err, p)
		require.Equal(t, filepath.Clean(filepath.Join(stack.worktreeRoot, "wt", "notes.go")), abs)
		require.Equal(t, "repo/wt/notes.go", rel)
	}

	// write_file("<wtBase>/README.md") creates <wt>/<wtBase>/README.md without overwriting <wt>/README.md.
	t.Setenv("GORTEX_TOOLS", "full")
	live := newRealCheckoutMutationFixture(t)
	liveWTBase := filepath.Base(live.worktree)
	require.NoError(t, os.WriteFile(filepath.Join(live.worktree, "README.md"), []byte("# root readme\n"), 0o644))
	require.NoDirExists(t, filepath.Join(live.worktree, liveWTBase))
	ctxLive := WithSessionCWD(guardE2ESession(t, live.srv, "ac5-collision"), live.worktree)
	// No such directory exists yet. An edit must not consume the matching
	// text in the root file just because the checkout has the same name.
	refused := guardE2ECall(t, live.srv, ctxLive, 2, "edit_file", map[string]any{
		"path": liveWTBase + "/README.md", "old_string": "root readme", "new_string": "wrong file",
	})
	require.True(t, refused.IsError, viewResultText(t, refused))
	res = guardE2ECall(t, live.srv, ctxLive, 1, "write_file", map[string]any{
		"path": liveWTBase + "/README.md", "content": "# nested dir readme\n",
	})
	require.False(t, res.IsError, viewResultText(t, res))
	rootReadme, err := os.ReadFile(filepath.Join(live.worktree, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "# root readme\n", string(rootReadme))
	nestedReadme, err := os.ReadFile(filepath.Join(live.worktree, liveWTBase, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "# nested dir readme\n", string(nestedReadme))
}

func TestWorktreePathNormalization_AliasRequiresRelativeSpelling(t *testing.T) {
	stack := newViewStackWithSibling(t)
	root := stack.worktreeRoot
	base := filepath.Dir(root)
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	for _, cwd := range []string{root, sub, stack.siblingRoot, ""} {
		ctx := withRequestView(WithSessionCWD(context.Background(), cwd), testWorktreeView(root, "repo"))
		abs, rel, err := stack.srv.resolveFilePath(ctx, "wt/new.go")
		require.NoError(t, err, cwd)
		require.Equal(t, filepath.Join(root, "wt", "new.go"), abs, cwd)
		require.Equal(t, "repo/wt/new.go", rel, cwd)
		require.Equal(t, "repo", stack.srv.resolveRepoPrefixForRequest(ctx, "wt"), cwd)
		ov, err := stack.srv.resolveOverlayRequestAbsPath(ctx, "wt/new.go")
		require.NoError(t, err)
		require.Equal(t, abs, ov)
		require.Equal(t, "repo/wt/new.go::New", stack.srv.graphRelID(ctx, "wt/new.go::New"))
		filter := stack.srv.resolvePathFilter(ctx, makeReq("find_files", map[string]any{"path": "wt/sub"}), fieldQuery{})
		require.Equal(t, []string{"wt/sub"}, filter.paths)
	}
	ctx := withRequestView(WithSessionCWD(context.Background(), base), testWorktreeView(root, "repo"))
	abs, rel, err := stack.srv.resolveFilePath(ctx, "wt/new.go")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "new.go"), abs)
	require.Equal(t, "repo/new.go", rel)
}

func TestWorktreePathNormalization_ConfinementAndCommittedTreeViews(t *testing.T) {
	stack := newViewStackWithSibling(t)
	seedWorktreeGraphFiles(t, stack, map[string]string{
		"edit.go":     "package repo\n\nfunc New() {}\n",
		"sub/file.go": "package sub\n\nfunc Sub() {}\n",
	})
	primaryEdit := filepath.Join(stack.repoRoot, "edit.go")
	primaryBefore, err := os.ReadFile(primaryEdit)
	require.NoError(t, err)
	outsideDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "secret.go"), []byte("package secret\n"), 0o644))
	escapeLink := filepath.Join(stack.worktreeRoot, "escape-link")
	require.NoError(t, os.Symlink(outsideDir, escapeLink))
	primaryLink := filepath.Join(stack.worktreeRoot, "primary-link.go")
	require.NoError(t, os.Symlink(primaryEdit, primaryLink))

	ctx := withRequestView(WithSessionCWD(WithSessionID(context.Background(), viewTestSession), filepath.Dir(stack.repoRoot)),
		testWorktreeView(stack.worktreeRoot, "repo"))
	scope := &checkoutControlScope{
		Checkout:   store_sqlite.Checkout{CheckoutID: viewTestWorktree, RootPath: stack.worktreeRoot},
		RepoPrefix: "repo", CheckoutScoped: true,
	}

	// A base fallback must not inherit the control scope's live working copy.
	fallback := withRequestView(withCheckoutControl(context.Background(), scope), &requestView{})
	fallbackAbs, _, err := stack.srv.resolveFilePath(fallback, "repo/edit.go")
	require.NoError(t, err)
	require.Equal(t, primaryEdit, fallbackAbs)

	// Traversal, primary-checkout abs path, and escaping/cross-checkout symlink refusals across resolvers.
	badPaths := []string{
		"wt/../edit.go",
		"wt//../edit.go",
		"repo/../outside.go",
		`repo\..\outside.go`,
		"sibling/../edit.go",
		filepath.Join(escapeLink, "secret.go"),
		"wt/primary-link.go",
		primaryLink,
	}
	for _, p := range badPaths {
		_, _, err := stack.srv.resolveFilePath(ctx, p)
		require.Error(t, err, "resolveFilePath(%q) must refuse", p)
		_, err = stack.srv.resolvePhysicalSymbolPath(ctx, requestViewFromContext(ctx), p+"::New")
		require.Error(t, err, "resolvePhysicalSymbolPath(%q) must refuse", p)
		_, err = stack.srv.resolveOverlayRequestAbsPath(ctx, p)
		require.Error(t, err, "resolveOverlayRequestAbsPath(%q) must refuse", p)
		_, err = stack.srv.normalizeAndValidateReindexPaths(ctx, scope, "", []string{p})
		require.Error(t, err, "reindex paths(%q) must refuse", p)
	}
	// Cross-checkout symlink refused by read_file under worktree view.
	linkReadRes, err := stack.callHandler(t, filepath.Dir(stack.repoRoot), "read_file", cloneArgsWith(worktreeViewArgs(), map[string]any{"path": "wt/primary-link.go"}), stack.srv.handleReadFile)
	require.NoError(t, err)
	require.True(t, linkReadRes.IsError, "cross-checkout symlink read_file must be refused")

	// An indexed file replaced with a cross-checkout symlink must not be parsed.
	keep := filepath.Join(stack.worktreeRoot, "keep.go")
	require.NoError(t, os.Symlink(primaryEdit, keep))
	targets, err := stack.srv.buildASTTargets(ctx, "", "wt/keep.go", nil)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.ErrorIs(t, targets[0].Confine(targets[0].AbsPath), errPathEscape)

	// Positive confined worktree read succeeds.
	wtReadRes, err := stack.callHandler(t, stack.repoRoot, "read_file", cloneArgsWith(worktreeViewArgs(), map[string]any{"path": filepath.Join(stack.worktreeRoot, "edit.go")}), stack.srv.handleReadFile)
	require.NoError(t, err)
	require.False(t, wtReadRes.IsError, viewResultText(t, wtReadRes))
	require.Contains(t, viewResultText(t, wtReadRes), "func New()")

	// Primary-checkout abs path refused by physical edit_symbol, edit_file, read_file (with & without keep:), get_file_summary, get_symbol_source, and reindex.
	_, err = stack.srv.resolvePhysicalSymbolPath(ctx, requestViewFromContext(ctx), primaryEdit+"::Old")
	require.Error(t, err)
	_, err = stack.srv.normalizeAndValidateReindexPaths(ctx, scope, primaryEdit, nil)
	require.Error(t, err)
	for _, readArgs := range []map[string]any{
		{"path": primaryEdit},
		{"path": primaryEdit, "keep": "Old"},
	} {
		res, err := stack.callHandler(t, stack.repoRoot, "read_file", cloneArgsWith(worktreeViewArgs(), readArgs), stack.srv.handleReadFile)
		require.NoError(t, err)
		require.True(t, res.IsError, "explicit worktree view must refuse primary abs path read (%v)", readArgs)
	}
	editPrimaryRes, err := stack.callHandler(t, stack.repoRoot, "edit_file",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"path": primaryEdit, "old_string": "Old", "new_string": "Hacked"}),
		stack.srv.handleEditFile)
	require.NoError(t, err)
	require.True(t, editPrimaryRes.IsError, "explicit worktree view must refuse handleEditFile on primaryEdit")
	sumPrimaryRes, err := stack.callHandler(t, stack.repoRoot, "get_file_summary",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"path": primaryEdit, "format": "json"}),
		stack.srv.handleGetFileSummary)
	require.NoError(t, err)
	require.NotContains(t, viewResultText(t, sumPrimaryRes), "repo/edit.go::Old")
	symPrimaryRes, err := stack.callHandler(t, stack.repoRoot, "get_symbol_source",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"id": primaryEdit + "::Old", "format": "json"}),
		stack.srv.handleGetSymbolSource)
	require.NoError(t, err)
	require.True(t, symPrimaryRes.IsError, "explicit worktree view must refuse get_symbol_source on primaryEdit")

	// Foreign sibling paths refused on reindex_repository; own-prefix spellings admitted without self-refusal.
	for _, foreign := range []string{"sibling", "sibling/.", "sibling/sibling.go"} {
		_, err = stack.srv.normalizeAndValidateReindexPaths(ctx, scope, foreign, nil)
		require.Error(t, err, "foreign reindex path %q must be refused", foreign)
		_, err = stack.srv.normalizeAndValidateReindexPaths(ctx, scope, "", []string{foreign})
		require.Error(t, err, "foreign reindex paths[%q] must be refused", foreign)
	}
	for _, own := range []string{"repo", "repo/.", "repo/sub", `repo\sub`} {
		_, err = stack.srv.normalizeAndValidateReindexPaths(ctx, scope, own, nil)
		require.NoError(t, err, "own reindex path %q must be admitted", own)
		_, err = stack.srv.normalizeAndValidateReindexPaths(ctx, scope, "", []string{own})
		require.NoError(t, err, "own reindex paths[%q] must be admitted", own)
	}
	// Primary file untouched.
	primaryAfter, err := os.ReadFile(primaryEdit)
	require.NoError(t, err)
	require.Equal(t, string(primaryBefore), string(primaryAfter))

	// Committed-tree views (git_ref & commit): refuse abs worktree/primary path across read_file/get_file_summary/get_symbol_source and edits; repo-prefixed/bare reads succeed.
	ref := newRefStack(t)
	for _, viewSel := range []map[string]any{refSelector("git_ref", "refs/heads/feature"), refSelector("commit", ref.featureCommit)} {
		for _, p := range []string{"repo/added.go", "added.go"} {
			r, err := ref.call(t, "read_file", viewSel, map[string]any{"path": p}, ref.srv.handleReadFile)
			require.NoError(t, err)
			require.False(t, r.IsError, "committed read(%q): %s", p, viewResultText(t, r))
			require.Contains(t, viewResultText(t, r), "func Fresh()")
		}
		absRefPath := filepath.Join(ref.repo, "added.go")
		r, err := ref.call(t, "read_file", viewSel, map[string]any{"path": absRefPath}, ref.srv.handleReadFile)
		require.NoError(t, err)
		require.True(t, r.IsError, "committed view must refuse absolute path")
		r, err = ref.call(t, "get_file_summary", viewSel, map[string]any{"path": absRefPath, "format": "json"}, ref.srv.handleGetFileSummary)
		require.NoError(t, err)
		require.NotContains(t, viewResultText(t, r), "repo/added.go::Fresh")
		r, err = ref.call(t, "get_symbol_source", viewSel, map[string]any{"id": absRefPath + "::Fresh", "format": "json"}, ref.srv.handleGetSymbolSource)
		require.NoError(t, err)
		require.True(t, r.IsError, "committed view must refuse get_symbol_source abs path")
		r, err = ref.call(t, "edit_file", viewSel, map[string]any{"path": "repo/added.go", "old_string": "Fresh", "new_string": "Nope"}, ref.srv.handleEditFile)
		require.NoError(t, err)
		require.True(t, r.IsError, "committed view must refuse edits")
	}
}

func TestWorktreePathNormalization_OverlaySoloAndMultiRepo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(*testing.T) *viewStack
	}{
		{"solo", func(t *testing.T) *viewStack { return newViewStackWithRepos(t, false) }},
		{"multi", newViewStackWithSibling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := tc.build(t)
			seedWorktreeGraphFiles(t, stack, map[string]string{"keep.go": "package repo\n\nfunc Keeper() {}\n"})
			ctx := withRequestView(WithSessionCWD(context.Background(), filepath.Dir(stack.repoRoot)),
				testWorktreeView(stack.worktreeRoot, "repo"))
			abs, err := stack.srv.resolveOverlayRequestAbsPath(ctx, "wt/keep.go")
			require.NoError(t, err)
			require.Equal(t, filepath.Clean(filepath.Join(stack.worktreeRoot, "keep.go")), abs)
			require.Equal(t, "repo/keep.go", stack.srv.resolveOverlayGraphPathForRequest(ctx, "wt/keep.go", abs))
			for _, esc := range []string{"wt/../edit.go", "repo/../outside.go", "repo/../sibling/sibling.go"} {
				_, err = stack.srv.resolveOverlayRequestAbsPath(ctx, esc)
				require.ErrorIs(t, err, errPathEscape, esc)
			}
			if tc.name == "multi" {
				// Multi-repo bare relative, real top-level wt/ dir, and symlink-aliased overlayContentFor matching.
				bareAbs, err := stack.srv.resolveOverlayRequestAbsPath(ctx, "keep.go")
				require.NoError(t, err)
				require.Equal(t, filepath.Clean(filepath.Join(stack.worktreeRoot, "keep.go")), bareAbs)

				seedWorktreeGraphFiles(t, stack, map[string]string{"wt/notes.go": "package wt\n"})
				realDirAbs, err := stack.srv.resolveOverlayRequestAbsPath(ctx, "wt/notes.go")
				require.NoError(t, err)
				require.Equal(t, filepath.Clean(filepath.Join(stack.worktreeRoot, "wt", "notes.go")), realDirAbs)

				alias := filepath.Join(t.TempDir(), "wt-ov-alias")
				require.NoError(t, os.Symlink(stack.worktreeRoot, alias))
				ovCtx := withOverlayRequestSnapshot(ctx, &overlayRequestSnapshot{
					canonical: true,
					files:     []daemon.OverlayFile{{Path: filepath.Join(alias, "keep.go"), Content: "package repo\n\nfunc SymlinkOverlay() {}\n"}},
				})
				gotContent, ok := stack.srv.overlayContentFor(ovCtx, filepath.Join(stack.worktreeRoot, "keep.go"))
				require.True(t, ok, "symlink-aliased overlayContentFor must match canonical worktree path")
				require.Contains(t, gotContent, "SymlinkOverlay")

				_, err = stack.srv.resolveOverlayRequestAbsPath(ctx, "sibling/../edit.go")
				require.ErrorIs(t, err, errPathEscape)
			}
		})
	}
}

func TestWorktreePathNormalization_NestedSibling(t *testing.T) {
	stack := newViewStack(t)
	nested := writeViewRepo(t, filepath.Join(stack.repoRoot, "libs", "b"), "main-ws", map[string]string{
		"x.go": "package b\nfunc NestedSibling() {}\n",
	})
	_, err := stack.srv.multiIndexer.TrackRepoCtx(t.Context(), config.RepoEntry{Path: nested, Name: "b", Workspace: "main-ws"})
	require.NoError(t, err)
	require.NoError(t, os.Symlink(filepath.Join(stack.repoRoot, "keep.go"), filepath.Join(nested, "back.go")))
	for _, p := range []string{"b/x.go", filepath.Join(nested, "x.go")} {
		res, err := stack.callHandler(t, stack.worktreeRoot, "read_file", map[string]any{"path": p}, stack.srv.handleReadFile)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		require.Contains(t, viewResultText(t, res), "func NestedSibling()")
		res, err = stack.callHandler(t, stack.worktreeRoot, "read_file", cloneArgsWith(worktreeViewArgs(), map[string]any{"path": p}), stack.srv.handleReadFile)
		require.NoError(t, err)
		require.True(t, res.IsError, p)
	}
	for _, p := range []string{"b/back.go", filepath.Join(nested, "back.go"), filepath.Join(stack.repoRoot, "keep.go"), filepath.Join(stack.otherRoot, "other.go")} {
		// keep selects the ordinary reader rather than the checkout-only source lane.
		res, err := stack.callHandler(t, stack.worktreeRoot, "read_file", map[string]any{"path": p, "keep": "Keeper"}, stack.srv.handleReadFile)
		require.NoError(t, err)
		require.True(t, res.IsError, p)
		require.Contains(t, viewResultText(t, res), "outside the selected checkout", p)
	}
}

func TestWorktreePathNormalization_FreshnessProvisionalAndNestedRepo(t *testing.T) {
	stack := newViewStackWithSibling(t)
	seedWorktreeGraphFiles(t, stack, map[string]string{
		"keep.go":   "package repo\n\nfunc Keeper() {}\n",
		"caller.go": "package repo\n\nfunc Use() { Keeper() }\n",
	})
	ctx := withRequestView(WithSessionCWD(context.Background(), filepath.Dir(stack.repoRoot)),
		testWorktreeView(stack.worktreeRoot, "repo"))
	wtKeepAbs := filepath.Join(stack.worktreeRoot, "keep.go")
	wtCallerAbs := filepath.Join(stack.worktreeRoot, "caller.go")

	// relationScope normalizes worktree-prefixed ID and matches worktree abs path.
	inScope := stack.srv.relationScope(ctx, []string{"wt/keep.go::Keeper"}, nil)
	require.True(t, inScope(wtKeepAbs))
	// freshnessFor maps worktree abs paths to canonical repo/ keys instead of raw abs paths.
	label := stack.srv.freshnessFor(ctx, "relations", []string{"wt/keep.go::Keeper"}, nil, []*mutationReceipt{{path: wtKeepAbs}})
	require.Equal(t, []string{"repo/keep.go"}, label.files)
	// provisionalSites reports canonical repo/ paths for receipts pointing into the active worktree.
	node := viewRepoNode("repo/keep.go::Keeper", "Keeper", graph.KindFunction, "repo/keep.go", 3)
	sites := stack.srv.provisionalSites(ctx, stack.srv.readerFor(ctx), []*mutationReceipt{{path: wtKeepAbs}, {path: wtCallerAbs}}, node)
	require.Len(t, sites, 2)
	require.Equal(t, "repo/caller.go", sites[0].File)
	require.Equal(t, "repo/keep.go", sites[1].File)
	// safe_delete_symbol dry_run observes provisional site on worktree abs receipt via provisionalSites(ctx, ...).
	stack.srv.mutationReceipts.Store("r-caller", &mutationReceipt{id: "r-caller", path: wtCallerAbs, repo: "repo", done: make(chan struct{})})
	delReq := mcplib.CallToolRequest{}
	delReq.Params.Name = "safe_delete_symbol"
	delReq.Params.Arguments = map[string]any{"id": "wt/keep.go::Keeper", "dry_run": true, "format": "json"}
	delRes, err := stack.srv.handleSafeDeleteSymbol(ctx, delReq)
	require.NoError(t, err)
	require.False(t, delRes.IsError, viewResultText(t, delRes))
	require.Contains(t, viewResultText(t, delRes), "repo/caller.go")

	// Nested <otherRoot>/.worktrees/wt resolves repo selector to "repo", never "other".
	nested := newViewStackWithNestedWorktree(t)
	ctxNested := withRequestView(WithSessionCWD(context.Background(), nested.otherRoot),
		testWorktreeView(nested.worktreeRoot, "repo"))
	for _, sel := range []string{nested.worktreeRoot, ".worktrees/wt", "wt", "repo"} {
		require.Equal(t, "repo", nested.srv.resolveRepoPrefixForRequest(ctxNested, sel), sel)
	}
	require.Equal(t, "other", nested.srv.resolveRepoPrefixForRequest(ctxNested, "other"))
	ctrl := &checkoutControlScope{
		Checkout:   store_sqlite.Checkout{CheckoutID: viewTestWorktree, RootPath: nested.worktreeRoot},
		RepoPrefix: "repo", CheckoutScoped: true,
	}
	require.NoError(t, nested.srv.validateCheckoutRepoSelector(ctxNested, ctrl, "wt"))
	require.NoError(t, nested.srv.validateCheckoutRepoSelector(ctxNested, ctrl, ".worktrees/wt"))
	require.Error(t, nested.srv.validateCheckoutRepoSelector(ctxNested, ctrl, "other"))
	require.Error(t, nested.srv.validateCheckoutRepoSelector(ctxNested, ctrl, filepath.Join(nested.worktreeRoot, "sub")))
	// resolveDiffRepoRoot checkoutRouteBuilding branch accepts worktree alias and rejects other.
	buildingRider := graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorWorktree, CheckoutID: viewTestWorktree})
	buildingRider.CheckoutID = viewTestWorktree
	ctxBuilding := withRequestView(WithSessionCWD(WithSessionID(context.Background(), viewTestSession), nested.repoRoot),
		&requestView{checkoutRouteBuilding: true, rider: buildingRider})
	reqAlias := mcplib.CallToolRequest{}
	reqAlias.Params.Arguments = map[string]any{"repo": "wt"}
	gotRoot, gotPrefix, _, err := nested.srv.resolveDiffRepoRoot(ctxBuilding, reqAlias, false)
	require.NoError(t, err)
	require.Equal(t, nested.worktreeRoot, gotRoot)
	require.Equal(t, "repo", gotPrefix)
}

func TestWorktreePathNormalization_CaseAndSymlinkRootAliases(t *testing.T) {
	prevCI := pathkey.CaseInsensitivePaths
	pathkey.CaseInsensitivePaths = true
	t.Cleanup(func() { pathkey.CaseInsensitivePaths = prevCI })

	stack := newViewStackWithSibling(t)
	seedWorktreeGraphFiles(t, stack, map[string]string{"keep.go": "package repo\n\nfunc Keeper() {}\n"})
	wsRoot := filepath.Dir(stack.repoRoot)
	ctx := withRequestView(WithSessionCWD(WithSessionID(context.Background(), viewTestSession), wsRoot),
		testWorktreeView(stack.worktreeRoot, "repo"))

	for _, p := range []string{"./repo/keep.go", "REPO/keep.go", "WT/keep.go"} {
		abs, rel, err := stack.srv.resolveFilePath(ctx, p)
		require.NoError(t, err, p)
		require.Equal(t, filepath.Clean(filepath.Join(stack.worktreeRoot, "keep.go")), abs, p)
		require.Equal(t, "repo/keep.go", rel, p)

		target, err := stack.srv.resolvePhysicalSymbolPath(ctx, requestViewFromContext(ctx), p+"::Keeper")
		require.NoError(t, err, p)
		require.Equal(t, "repo/keep.go::Keeper", target.canonicalID)

		ovAbs, err := stack.srv.resolveOverlayRequestAbsPath(ctx, p)
		require.NoError(t, err, p)
		require.Equal(t, filepath.Clean(filepath.Join(stack.worktreeRoot, "keep.go")), ovAbs)
	}
	// Explicit worktree view refuses foreign sibling path; automatic worktree view admits tracked sibling repo.
	_, _, err := stack.srv.resolveFilePath(ctx, "./sibling/sibling.go")
	require.Error(t, err, "explicit worktree view must refuse foreign sibling path")
	autoView := testWorktreeView(stack.worktreeRoot, "repo")
	autoView.selectedAutomatically = true
	autoCtx := withRequestView(WithSessionCWD(WithSessionID(context.Background(), viewTestSession), wsRoot), autoView)
	sibAbs, sibRel, err := stack.srv.resolveFilePath(autoCtx, "./sibling/sibling.go")
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(filepath.Join(stack.siblingRoot, "sibling.go")), sibAbs)
	require.Equal(t, "sibling/sibling.go", sibRel)
	require.True(t, stack.srv.readsSiblingRepo(autoCtx, "SIBLING/sibling.go", stack.worktreeRoot, "repo"))

	// Symlink-aliased worktree root resolves to canonical repo/keep.go.
	alias := filepath.Join(t.TempDir(), "wt-alias")
	require.NoError(t, os.Symlink(stack.worktreeRoot, alias))
	abs, rel, err := stack.srv.resolveFilePath(ctx, filepath.Join(alias, "keep.go"))
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(filepath.Join(alias, "keep.go")), abs)
	require.Equal(t, "repo/keep.go", rel)
}

func TestWorktreePathNormalization_UnnormalizedSymbolIDEntryPoints(t *testing.T) {
	stack := newViewStackWithSibling(t)
	wsRoot := filepath.Dir(stack.repoRoot)
	seedWorktreeGraphFiles(t, stack, map[string]string{
		"pkg/core.go":      "package pkg\n\nfunc Core() {}\n",
		"pkg/core_test.go": "package pkg\n\nimport \"testing\"\n\nfunc TestCore(t *testing.T) { Core() }\n",
		"app/main.go":      "package app\n\nfunc Run() {}\n",
	})
	core := viewRepoNode("repo/pkg/core.go::Core", "Core", graph.KindFunction, "repo/pkg/core.go", 3)
	core.Meta = map[string]any{"signature": "func Core()"}
	publishWorktreeDirtyLayer(t, stack, "dirty-ac-entry",
		[]*graph.Node{
			viewFileNode("repo/pkg/core.go", 4),
			viewFileNode("repo/pkg/core_test.go", 6),
			viewFileNode("repo/app/main.go", 4),
			core,
			viewRepoNode("repo/pkg/core_test.go::TestCore", "TestCore", graph.KindFunction, "repo/pkg/core_test.go", 5),
			viewRepoNode("repo/app/main.go::Run", "Run", graph.KindFunction, "repo/app/main.go", 3),
		},
		[]*graph.Edge{
			{From: "repo/pkg/core.go", To: "repo/pkg/core.go::Core", Kind: graph.EdgeContains, FilePath: "repo/pkg/core.go", Line: 3},
			{From: "repo/pkg/core_test.go", To: "repo/pkg/core_test.go::TestCore", Kind: graph.EdgeContains, FilePath: "repo/pkg/core_test.go", Line: 5},
			{From: "repo/pkg/core_test.go::TestCore", To: "repo/pkg/core.go::Core", Kind: graph.EdgeCalls, FilePath: "repo/pkg/core_test.go", Line: 5},
			{From: "repo/app/main.go", To: "repo/app/main.go::Run", Kind: graph.EdgeContains, FilePath: "repo/app/main.go", Line: 3},
		},
		[]string{"repo/pkg/core.go", "repo/pkg/core_test.go", "repo/app/main.go"},
	)

	wtCoreID := "wt/pkg/core.go::Core"
	// explain_change_impact
	res, err := stack.callHandler(t, wsRoot, "explain_change_impact", cloneArgsWith(worktreeViewArgs(), map[string]any{"ids": wtCoreID, "format": "json"}), stack.srv.handleEnhancedChangeImpact)
	require.NoError(t, err)
	require.Contains(t, viewResultText(t, res), "TestCore")

	// find_import_path
	res, err = stack.callHandler(t, wsRoot, "find_import_path", cloneArgsWith(worktreeViewArgs(), map[string]any{"name": "Core", "path": "wt/app/main.go", "format": "json"}), stack.srv.handleFindImportPath)
	require.NoError(t, err)
	imp := decodeJSONToolResult(t, res)
	require.Equal(t, "repo/pkg/core.go::Core", imp["symbol_id"])

	// get_test_targets
	res, err = stack.callHandler(t, wsRoot, "get_test_targets", cloneArgsWith(worktreeViewArgs(), map[string]any{"ids": wtCoreID, "format": "json"}), stack.srv.handleGetTestTargets)
	require.NoError(t, err)
	tt := decodeJSONToolResult(t, res)
	require.Empty(t, tt["uncovered"])
	require.Contains(t, viewResultText(t, res), "TestCore")

	// get_edit_plan
	res, err = stack.callHandler(t, wsRoot, "get_edit_plan", cloneArgsWith(worktreeViewArgs(), map[string]any{"ids": wtCoreID, "format": "json"}), stack.srv.handleGetEditPlan)
	require.NoError(t, err)
	require.Contains(t, viewResultText(t, res), "repo/pkg/core.go")

	// suggest_pattern
	res, err = stack.callHandler(t, wsRoot, "suggest_pattern", cloneArgsWith(worktreeViewArgs(), map[string]any{"id": wtCoreID, "format": "json"}), stack.srv.handleSuggestPattern)
	require.NoError(t, err)
	pat := decodeJSONToolResult(t, res)
	require.Equal(t, "repo/pkg/core.go::Core", pat["example"].(map[string]any)["id"])

	// smart_context entry_point (symbol ID and file path)
	for _, ep := range []string{wtCoreID, "wt/pkg/core.go"} {
		res, err = stack.callHandler(t, wsRoot, "smart_context", cloneArgsWith(worktreeViewArgs(), map[string]any{"task": "inspect core", "entry_point": ep, "format": "json"}), stack.srv.handleSmartContext)
		require.NoError(t, err)
		require.Contains(t, viewResultText(t, res), "repo/pkg/core.go::Core")
	}

	// nav goto
	res, err = stack.callHandler(t, wsRoot, "nav", cloneArgsWith(worktreeViewArgs(), map[string]any{"action": "goto", "id": wtCoreID, "format": "json"}), stack.srv.handleNav)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), "repo/pkg/core.go::Core")

	// Safety gates with worktree-prefixed symbol IDs (must fire real findings, never silent false-safe).
	stack.srv.guardRules = []config.GuardRule{{
		Name: "no-test-to-core", Kind: "boundary",
		Source: "repo/pkg/core_test.go", Target: "repo/pkg/core.go", Severity: "error",
	}}
	t.Cleanup(func() { stack.srv.guardRules = nil })

	resContract, err := stack.callHandler(t, wsRoot, "change_contract",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"source": "symbols", "symbols": "wt/pkg/core_test.go::TestCore", "format": "json"}),
		stack.srv.handleChangeContract)
	require.NoError(t, err)
	contractPayload := decodeJSONToolResult(t, resContract)
	require.Equal(t, string(verdictRefuse), contractPayload["verdict"])
	require.Contains(t, viewResultText(t, resContract), "must not directly reference repo/pkg/core.go")

	resGuards, err := stack.callHandler(t, wsRoot, "check_guards",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"ids": "wt/pkg/core_test.go::TestCore", "format": "json"}),
		stack.srv.handleCheckGuards)
	require.NoError(t, err)
	require.Contains(t, viewResultText(t, resGuards), "no-test-to-core")

	resVerify, err := stack.callHandler(t, wsRoot, "verify_change",
		cloneArgsWith(worktreeViewArgs(), map[string]any{
			"changes": `[{"symbol_id":"wt/pkg/core.go::Core","new_signature":"func Core(required int)"}]`,
			"format":  "json",
		}),
		stack.srv.handleVerifyChange)
	require.NoError(t, err)
	require.False(t, resVerify.IsError, viewResultText(t, resVerify))
	require.Contains(t, viewResultText(t, resVerify), "TestCore")

	resRefs, err := stack.callHandler(t, wsRoot, "check_references",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"symbol_id": wtCoreID, "format": "json"}),
		stack.srv.handleCheckReferences)
	require.NoError(t, err)
	require.False(t, resRefs.IsError, viewResultText(t, resRefs))
	require.Contains(t, viewResultText(t, resRefs), "TestCore")

	// A whole-checkout prefix must not also match repo-tools/.
	prefixCtx := withRequestView(WithSessionCWD(context.Background(), wsRoot), testWorktreeView(stack.worktreeRoot, "repo"))
	require.Equal(t, "repo/", stack.srv.normalizeGraphPathPrefix(prefixCtx, "wt"))
	require.Equal(t, "repo/pkg", stack.srv.normalizeGraphPathPrefix(prefixCtx, "pkg"))

	// winnow_symbols with worktree-prefixed path_prefix.
	resWinnow, err := stack.callHandler(t, wsRoot, "winnow_symbols",
		cloneArgsWith(worktreeViewArgs(), map[string]any{"path_prefix": "wt/pkg", "format": "json"}),
		stack.srv.handleWinnowSymbols)
	require.NoError(t, err)
	require.False(t, resWinnow.IsError, viewResultText(t, resWinnow))
	require.Contains(t, viewResultText(t, resWinnow), "repo/pkg/core.go::Core")
	require.NotContains(t, viewResultText(t, resWinnow), "repo/app/main.go::Run")

	// 2-symbol caller-first/callee-second batch_edit: callee executes before caller with canonical results[0].symbol_id,
	// plus pending newly added symbol reports canonical repo/... pending message.
	t.Setenv("GORTEX_TOOLS", "full")
	live := newRealCheckoutMutationFixture(t)
	liveWTBase := filepath.Base(live.worktree)
	ctxLive := WithSessionCWD(guardE2ESession(t, live.srv, "entry-batch"), filepath.Dir(live.primary))
	liveSel := worktreeSelectorFor(live.checkoutID)
	require.NoError(t, os.Mkdir(filepath.Join(live.worktree, "repo"), 0o755))
	seed := guardE2ECall(t, live.srv, ctxLive, 10, "write_file", cloneArgsWith(liveSel, map[string]any{
		"path": "wt/repo/handlers.go", "content": "package handlers\n\nfunc Handle() {}\n", "format": "json",
	}))
	live.awaitMutation(t, live.worktree, seed)
	// A missing qualified ID must not edit a same-named nested declaration.
	for _, id := range []string{"repo/handlers.go::Handle", "wt/handlers.go::Handle", "wt/repo/handlers.go::Handle"} {
		res := guardE2ECall(t, live.srv, ctxLive, 11, "batch_edit", cloneArgsWith(liveSel, map[string]any{
			"edits":   []any{map[string]any{"op": "edit_symbol", "id": id, "old_source": "func Handle() {}", "new_source": "func Handle2() {}"}},
			"dry_run": true, "format": "json",
		}))
		item := decodeJSONToolResult(t, res)["plan"].([]any)[0].(map[string]any)
		if id != "wt/repo/handlers.go::Handle" {
			require.Equal(t, "repo/handlers.go::Handle", item["id"])
			require.Contains(t, item["status"], "symbol not found: repo/handlers.go::Handle")
			require.Contains(t, item["status"], id)
		} else {
			require.Equal(t, "planned", item["status"])
			require.Equal(t, "repo/repo/handlers.go::Handle", item["id"])
		}
	}
	setupBatchEdit := guardE2ECall(t, live.srv, ctxLive, 1, "edit_file", cloneArgsWith(liveSel, map[string]any{
		"path":       liveWTBase + "/edit.go",
		"old_string": "func New() {}",
		"new_string": "func CalleeBatch() {}\n\nfunc CallerBatch() { CalleeBatch() }",
		"format":     "json",
	}))
	require.False(t, setupBatchEdit.IsError, viewResultText(t, setupBatchEdit))
	live.awaitMutation(t, live.worktree, setupBatchEdit)

	batchRes := guardE2ECall(t, live.srv, ctxLive, 2, "batch_edit", cloneArgsWith(liveSel, map[string]any{
		"edits": []any{
			map[string]any{"op": "edit_symbol", "id": liveWTBase + "/edit.go::CallerBatch", "old_source": "func CallerBatch() { CalleeBatch() }", "new_source": "func CallerBatch() { CalleeBatch() /* caller */ }"},
			map[string]any{"op": "edit_symbol", "id": liveWTBase + "/edit.go::CalleeBatch", "old_source": "func CalleeBatch() {}", "new_source": "func CalleeBatch() { /* callee */ }"},
		},
		"dry_run": false, "format": "json",
	}))
	batchPayload := decodeJSONToolResult(t, batchRes)
	batchResults, _ := batchPayload["results"].([]any)
	require.Len(t, batchResults, 2, "expected 2 batch_edit results: %+v", batchPayload)
	firstResult, _ := batchResults[0].(map[string]any)
	secondResult, _ := batchResults[1].(map[string]any)
	require.Equal(t, "repo/edit.go::CalleeBatch", firstResult["id"], "callee must execute before caller with canonical ID")
	require.Equal(t, "repo/edit.go::CallerBatch", secondResult["id"])
	require.Equal(t, "committed", batchPayload["disk_status"])
	require.NotEmpty(t, batchPayload["transaction_id"])
	require.Eventually(t, func() bool {
		status := guardE2ECall(t, live.srv, ctxLive, 12, "mutation_status", cloneArgsWith(liveSel, map[string]any{
			"transaction_id": batchPayload["transaction_id"], "format": "json",
		}))
		return !status.IsError && lifecycleResultPayload(t, status)["graph_status"] == "fresh"
	}, 20*time.Second, 50*time.Millisecond)

	// Pending newly added symbol in batch_edit reports canonical repo/... ID.
	batchDirectCtx := withRequestView(ctxLive, testWorktreeView(live.worktree, "repo"))
	pendingAbs := filepath.Join(live.worktree, "pending.go")
	pendingSource := []byte("package repo\nfunc BrandNewPending() {}\n")
	require.NoError(t, os.WriteFile(pendingAbs, pendingSource, 0o644))
	receipt := pendingFreshnessReceipt(live.srv, "r-batch-pend", "repo", pendingAbs, 1)
	record := live.srv.beginMutationCommit(batchDirectCtx, "write_file", "", "", "repo/pending.go", pendingAbs)
	record.markCommitted("", len(pendingSource))
	record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: receipt.id, publicationReceipt: receipt.id, Generation: receipt.generation})
	batchPendingReq := mcplib.CallToolRequest{}
	batchPendingReq.Params.Name = "batch_edit"
	batchPendingReq.Params.Arguments = map[string]any{
		"edits":   []any{map[string]any{"op": "edit_symbol", "id": liveWTBase + "/pending.go::BrandNewPending", "old_source": "func BrandNewPending() {}", "new_source": "func BrandNewPending() { /* x */ }"}},
		"dry_run": true, "format": "json",
	}
	batchPendingRes, err := live.srv.handleBatchEdit(batchDirectCtx, batchPendingReq)
	require.NoError(t, err)
	item := decodeJSONToolResult(t, batchPendingRes)["plan"].([]any)[0].(map[string]any)
	require.Equal(t, "repo/pending.go::BrandNewPending", item["id"])
	require.Contains(t, item["status"], "wait for the earlier edit of its file to publish")
	live.srv.mutationReceipts.Delete("r-batch-pend")

	// removal_grace: after deleting worktree directory on disk, mutation_status(path:"wt/edit.go") still strips wt/ instead of doubling to <wt>/wt/edit.go.
	// Release the coordinator's directory watch before deleting the checkout on Windows.
	require.NoError(t, live.srv.lifecycle.Close())
	require.NoError(t, os.RemoveAll(live.worktree))
	msRemovedRes := guardE2ECall(t, live.srv, ctxLive, 3, "mutation_status", cloneArgsWith(liveSel, map[string]any{
		"path": liveWTBase + "/edit.go", "format": "json",
	}))
	msRemoved := lifecycleResultPayload(t, msRemovedRes)
	require.Equal(t, true, msRemoved["found"], "removal_grace mutation_status must match receipt even when worktree dir is absent: %+v", msRemoved)
	require.Equal(t, "repo/edit.go", msRemoved["path"])

	// sibling_diff_context: focus exclusion + community relatedness in multi-repo worktree view.
	installCommunitiesForTest(stack.srv, &analysis.CommunityResult{
		NodeToComm: map[string]string{
			"repo/pkg/core.go::Core": "comm-1",
			"repo/app/main.go::Run":  "comm-1",
		},
	})
	ctxRel := withRequestView(WithSessionCWD(context.Background(), wsRoot),
		testWorktreeView(stack.worktreeRoot, "repo"))
	reqFocus := mcplib.CallToolRequest{}
	reqFocus.Params.Arguments = map[string]any{"focus_file": "wt/pkg/core.go"}
	focus := stack.srv.resolveFocusFiles(ctxRel, reqFocus, "repo")
	require.True(t, focus["pkg/core.go"])
	reqFocus.Params.Arguments = map[string]any{"focus_file": "pkg/file.go"}
	require.True(t, stack.srv.resolveFocusFiles(ctxRel, reqFocus, "sibling")["pkg/file.go"])
	// Verify siblingRelation finds community relatedness via graph-prefixed lookup.
	stack.srv.SetMaterializer(&graphview.Materializer{Store: stack.store, Catalog: stack.store.Catalog(), Leases: stack.leases})
	relName, score := stack.srv.siblingRelation(ctxRel, "app/main.go", []string{"pkg/core.go"}, "repo")
	if relName != "community" {
		// In composed reader, call through wrapToolHandler so readerFor(ctx) reads the routed generation.
		var gotRel string
		var gotScore float64
		_, err = stack.callWithView(t, wsRoot, "sibling_diff_context", worktreeViewArgs(), func(hctx context.Context) (*mcplib.CallToolResult, error) {
			gotRel, gotScore = stack.srv.siblingRelation(hctx, "app/main.go", []string{"pkg/core.go"}, "repo")
			return mcplib.NewToolResultText(`{"ok":true}`), nil
		})
		require.NoError(t, err)
		relName, score = gotRel, gotScore
	}
	require.Equal(t, "community", relName)
	require.Equal(t, 100.0, score)
}

func newPathNormalizationBenchServer(b *testing.B) (*Server, string, string, string) {
	b.Helper()
	base := b.TempDir()
	repoRoot := filepath.Join(base, "repo")
	wtRoot := filepath.Join(base, "wt")
	require.NoError(b, os.MkdirAll(filepath.Join(repoRoot, "sub"), 0o755))
	require.NoError(b, os.MkdirAll(filepath.Join(wtRoot, "sub"), 0o755))
	require.NoError(b, os.WriteFile(filepath.Join(repoRoot, "keep.go"), []byte("package repo\n"), 0o644))
	require.NoError(b, os.WriteFile(filepath.Join(wtRoot, "keep.go"), []byte("package repo\n"), 0o644))

	store, err := store_sqlite.Open(filepath.Join(base, "store.sqlite"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })
	cfgPath := filepath.Join(base, "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repoRoot, Name: "repo"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(b, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(b, err)
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	bm := search.NewNull()
	mi := indexer.NewMultiIndexer(store, reg, bm, cm, zap.NewNop())
	_, err = mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: repoRoot, Name: "repo"})
	require.NoError(b, err)
	eng := query.NewEngine(store)
	eng.SetSearch(bm)
	srv := NewServer(eng, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{MultiIndexer: mi, ConfigManager: cm})
	b.Cleanup(func() { srv.BeginBackgroundClose(); srv.DrainBackground() })
	return srv, base, repoRoot, wtRoot
}

func BenchmarkResolveFilePath_PrimaryFastPath(b *testing.B) {
	srv, _, repoRoot, _ := newPathNormalizationBenchServer(b)
	ctx := context.Background()
	wantAbs := filepath.Clean(filepath.Join(repoRoot, "keep.go"))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		abs, rel, err := srv.resolveFilePath(ctx, "repo/keep.go")
		if err != nil || abs != wantAbs || rel != "repo/keep.go" {
			b.Fatalf("unexpected (%q, %q, %v)", abs, rel, err)
		}
	}
}

func BenchmarkResolveFilePath_PrimaryBareRelative(b *testing.B) {
	srv, _, repoRoot, _ := newPathNormalizationBenchServer(b)
	ctx := WithSessionCWD(context.Background(), repoRoot)
	wantAbs := filepath.Clean(filepath.Join(repoRoot, "keep.go"))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		abs, rel, err := srv.resolveFilePath(ctx, "keep.go")
		if err != nil || abs != wantAbs || rel != "repo/keep.go" {
			b.Fatalf("unexpected (%q, %q, %v)", abs, rel, err)
		}
	}
}

func BenchmarkResolvePathFilter_PrimaryNoOp(b *testing.B) {
	srv, _, _, _ := newPathNormalizationBenchServer(b)
	ctx := context.Background()
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": "internal/mcp"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := srv.resolvePathFilter(ctx, req, fieldQuery{}).paths
		if len(got) != 1 || got[0] != "internal/mcp" {
			b.Fatalf("unexpected %v", got)
		}
	}
}

// These spellings resolve to the same physical file and graph ID on main
// and on the alias-aware resolver. The normalized alias has its own benchmark.
func BenchmarkResolveFilePath_WorktreeExisting(b *testing.B) {
	srv, base, _, wtRoot := newPathNormalizationBenchServer(b)
	ctx := withRequestView(WithSessionCWD(context.Background(), base), testWorktreeView(wtRoot, "repo"))
	wantAbs := filepath.Join(wtRoot, "keep.go")
	for _, input := range []string{"keep.go", "repo/keep.go"} {
		b.Run(input, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				abs, rel, err := srv.resolveFilePath(ctx, input)
				if err != nil || abs != wantAbs || rel != "repo/keep.go" {
					b.Fatalf("unexpected (%q, %q, %v)", abs, rel, err)
				}
			}
		})
	}
}

func BenchmarkResolveFilePath_WorktreeNormalized(b *testing.B) {
	srv, base, _, wtRoot := newPathNormalizationBenchServer(b)
	ctx := withRequestView(WithSessionCWD(context.Background(), base), testWorktreeView(wtRoot, "repo"))
	wantAbs := filepath.Clean(filepath.Join(wtRoot, "keep.go"))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		abs, rel, err := srv.resolveFilePath(ctx, "wt/keep.go")
		if err != nil || abs != wantAbs || rel != "repo/keep.go" {
			b.Fatalf("unexpected (%q, %q, %v)", abs, rel, err)
		}
	}
}

func BenchmarkResolvePathFilter_WorktreeNormalized(b *testing.B) {
	srv, base, _, wtRoot := newPathNormalizationBenchServer(b)
	ctx := withRequestView(WithSessionCWD(context.Background(), base), testWorktreeView(wtRoot, "repo"))
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": "wt/sub"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pf := srv.resolvePathFilter(ctx, req, fieldQuery{})
		if len(pf.paths) != 1 || pf.paths[0] != "sub" || pf.pinnedRepo != "repo" {
			b.Fatalf("unexpected (%v, %q)", pf.paths, pf.pinnedRepo)
		}
	}
}

// The repository has a top folder named like the tracked repository "sibling",
// so sibling/x.go::F stays a miss. Every answer about it names the full id.
func TestSymbolMissNamesOwnFolderSymbol(t *testing.T) {
	stack := newViewStackWithSibling(t)
	write := func(root, name, body string) string {
		file := filepath.Join(root, "sibling", name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(body), 0o644))
		return file
	}
	for repo, f := range map[string]struct{ root, name string }{
		"repo":  {stack.repoRoot, "Local"},
		"other": {filepath.Join(filepath.Dir(stack.repoRoot), "other"), "Hidden"},
	} {
		file := write(f.root, "x.go", "package sibling\n\nfunc "+f.name+"() {}\n")
		_, err := stack.srv.multiIndexer.IncrementalReindexRepoObserved(repo, []string{file}, nil)
		require.NoError(t, err)
	}
	// More namesakes than a "did you mean" list holds.
	var namesakes []string
	for _, dir := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		file := filepath.Join(stack.repoRoot, dir, "n.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte("package "+dir+"\n\nfunc Local() {}\n"), 0o644))
		namesakes = append(namesakes, file)
	}
	_, err := stack.srv.multiIndexer.IncrementalReindexRepoObserved("repo", namesakes, nil)
	require.NoError(t, err)
	write(stack.worktreeRoot, "x.go", "package sibling\n\nfunc Local() {}\n")
	require.NotNil(t, stack.srv.graph.GetNode("other/sibling/x.go::Hidden"))

	edit := func(id string) map[string]any {
		return map[string]any{"id": id, "old_source": "func", "new_source": "func "}
	}
	byID := func(id string) map[string]any { return map[string]any{"id": id} }
	srv := stack.srv
	calls := []struct {
		tool    string
		handler server.ToolHandlerFunc
		args    func(id string) map[string]any
	}{
		{"get_symbol", srv.handleGetSymbol, byID},
		{"get_symbol_source", srv.handleGetSymbolSource, byID},
		{"get_dependencies", srv.handleGetDependencies, byID},
		{"get_dependents", srv.handleGetDependents, byID},
		{"get_call_chain", srv.handleGetCallChain, byID},
		{"get_callers", srv.handleGetCallers, byID},
		{"get_callers", srv.handleGetCallers, func(id string) map[string]any { return map[string]any{"id": id, "compact": true} }},
		{"find_usages", srv.handleFindUsages, byID},
		{"batch_symbols", srv.handleBatchSymbols, func(id string) map[string]any { return map[string]any{"ids": []any{id}} }},
		{"get_cfg", srv.handleGetCFG, byID},
		{"edit_symbol", srv.handleEditSymbol, edit},
		{"batch_edit", srv.handleBatchEdit, func(id string) map[string]any {
			return map[string]any{"edits": []any{cloneArgsWith(edit(id), map[string]any{"op": "edit_symbol"})}}
		}},
		{"rename_symbol", srv.handleRenameSymbol, func(id string) map[string]any { return map[string]any{"id": id, "new_name": "Renamed"} }},
		{"move_symbol", srv.handleMoveSymbol, func(id string) map[string]any { return map[string]any{"id": id, "target_file": "keep.go"} }},
		{"inline_symbol", srv.handleInlineSymbol, byID},
		{"safe_delete_symbol", srv.handleSafeDeleteSymbol, byID},
	}
	// A linked worktree refuses these before it looks a symbol up.
	readOnlyThere := map[string]bool{"rename_symbol": true, "move_symbol": true, "inline_symbol": true, "safe_delete_symbol": true}
	for _, root := range []string{stack.repoRoot, stack.worktreeRoot} {
		for _, c := range calls {
			// Edits need a real checkout: TestSymbolMissNamesOwnFolderSymbolOnLinkedEdit.
			if root == stack.worktreeRoot && (c.tool == "edit_symbol" || c.tool == "batch_edit") {
				continue
			}
			t.Run(filepath.Base(root)+"/"+c.tool, func(t *testing.T) {
				ask := func(id string) string {
					res, err := stack.callHandler(t, root, c.tool, c.args(id), c.handler)
					require.NoError(t, err)
					return viewResultText(t, res)
				}
				answer := ask("sibling/x.go::Local")
				t.Log(answer)
				if root == stack.worktreeRoot && readOnlyThere[c.tool] {
					require.Contains(t, answer, "view_read_only")
					return
				}
				require.Contains(t, answer, "repo/sibling/x.go::Local")
				hidden := ask("sibling/x.go::Hidden")
				t.Log(hidden)
				require.NotContains(t, hidden, "other/")
			})
		}
	}
}

func TestSymbolMissNamesOwnFolderSymbolOnLinkedEdit(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	initRepo := func(name, workspace, symbol string) string {
		root := filepath.Join(base, name)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sibling"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".gortex.yaml"), []byte("workspace: "+workspace+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "sibling", "x.go"), []byte("package sibling\n\nfunc "+symbol+"() {}\n"), 0o644))
		checkoutMutationGit(t, root, "init", "--initial-branch=main")
		checkoutMutationGit(t, root, "add", "-A")
		checkoutMutationGit(t, root, "commit", "-m", "base")
		return root
	}
	primary := initRepo("repo", "x", "Local")
	checkoutMutationGit(t, primary, "worktree", "add", "-b", "feature", filepath.Join(base, "wt"))
	f := openRealCheckoutMutationFixture(t, base, nil, nil)
	for name, root := range map[string]string{
		"sibling": initRepo("sibling", "x", "Elsewhere"),
		"other":   initRepo("other", "y", "Hidden"),
	} {
		_, err := f.srv.lifecycle.Register(t.Context(), config.RepoEntry{Path: root, Name: name}, indexer.TrackSourceCLI)
		require.NoError(t, err)
	}
	require.NotNil(t, f.srv.graph.GetNode("other/sibling/x.go::Hidden"))

	edit := func(id string) map[string]any {
		return map[string]any{"id": id, "old_source": "func", "new_source": "func "}
	}
	for _, c := range []struct {
		tool    string
		handler server.ToolHandlerFunc
		args    func(id string) map[string]any
	}{
		{"edit_symbol", f.srv.handleEditSymbol, edit},
		{"batch_edit", f.srv.handleBatchEdit, func(id string) map[string]any {
			return map[string]any{"edits": []any{cloneArgsWith(edit(id), map[string]any{"op": "edit_symbol"})}}
		}},
	} {
		t.Run(c.tool, func(t *testing.T) {
			ask := func(id string) string {
				req := mcplib.CallToolRequest{}
				req.Params.Name = c.tool
				req.Params.Arguments = c.args(id)
				ctx := WithSessionCWD(WithSessionID(t.Context(), "own-folder-symbol-edit"), f.worktree)
				res, err := f.srv.wrapToolHandler(c.handler)(ctx, req)
				require.NoError(t, err)
				return viewResultText(t, res)
			}
			answer := ask("sibling/x.go::Local")
			t.Log(answer)
			require.Contains(t, answer, "repo/sibling/x.go::Local")
			hidden := ask("sibling/x.go::Hidden")
			t.Log(hidden)
			require.NotContains(t, hidden, "other/")
		})
	}
}
