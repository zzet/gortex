//go:build !gortex_mcp_sharded || gortex_mcp_shard2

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
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"go.uber.org/zap"
)

func TestSourceSearchCoverage(t *testing.T) {
	srv, root := setupTestServer(t)
	const query = "func Test|go:embed"
	const target = "internal/citest/selection_test.go"
	require.NoError(t, os.MkdirAll(filepath.Join(root, "internal/citest"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "vendor"), 0o755))
	for name, body := range map[string]string{
		target:                  "package citest\nfunc TestPrivateSelection() {}\n",
		"internal/citest/a.go":  "package citest\n//go:embed one\n//go:embed two\n",
		"internal/citest/b.go":  "package citest\nfunc TestVisibleSelection() {}\n",
		"internal/citest/no.go": "package citest\nfunc Selection() {}\n",
		"vendor/hidden.go":      "package dep\nfunc TestPrivateSelection() {}\n",
		"binary.go":             "a\x00b\x01func TestBinary",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0o644))
	}
	srv.indexer.SetExcludePatterns([]string{"**/*_test.go", "vendor/"})
	ctx := withRequestView(t.Context(), &requestView{sourceScope: "text", viewRoot: root})
	for _, tc := range []struct {
		path, coverage string
		limit, count   int
		scanned        int
		verified       bool
	}{
		{target, "excluded_by_policy", 10, 0, 0, false},
		{"vendor", "excluded_by_policy", 10, 0, 0, false},
		{"internal/citest/absent_test.go", "excluded_by_policy", 10, 0, 0, false},
		{"internal/citest/absent.go", "no_eligible_files", 10, 0, 0, false},
		{target + ",missing", "no_eligible_files", 10, 0, 0, false},
		{"binary.go", "no_eligible_files", 10, 0, 0, true},
		{"internal/citest/no.go", "complete", 10, 0, 1, true},
		{"internal/citest", "limit_reached", 1, 1, 1, true},
		{"internal/citest", "complete", 10, 3, 3, true},
	} {
		t.Run(tc.path+"/"+tc.coverage, func(t *testing.T) {
			args := map[string]any{"query": query, "regexp": true, "path": tc.path, "limit": tc.limit, "format": "json"}
			res, err := srv.handleSearchText(ctx, makeReq("search_text", args))
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			got := resultJSON(t, res)
			require.Equal(t, float64(tc.count), got["count"])
			evidence := got["source_evidence"].(map[string]any)
			require.Equal(t, tc.verified, evidence["verified"])
			require.Equal(t, tc.coverage, evidence["coverage"])
			require.Equal(t, tc.coverage == "complete", evidence["corpus_complete"])
			require.Equal(t, float64(tc.scanned), evidence["files_scanned"])
			require.NotContains(t, viewResultText(t, res), "TestPrivateSelection")
			if tc.coverage == "limit_reached" {
				require.Equal(t, true, got["_truncated_by_limit"])
				require.Equal(t, false, got["count_is_exact"])
			}

			args["format"] = "text"
			res, err = srv.handleSearchText(ctx, makeReq("search_text", args))
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			text := viewResultText(t, res)
			require.Contains(t, text, "coverage="+tc.coverage)
			require.Contains(t, text, fmt.Sprintf("corpus_complete=%t files_scanned=%d", tc.coverage == "complete", tc.scanned))
			require.NotContains(t, text, "TestPrivateSelection")
		})
	}
}

func TestSourceSearchEmptyPythonPackage(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "pkg/sub"), 0o755))
	for _, path := range []string{"pkg/__init__.py", "pkg/sub/__init__.py"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, path), nil, 0o644))
	}
	ctx := withRequestView(t.Context(), &requestView{sourceScope: "text", viewRoot: root})
	res, err := srv.handleSearchText(ctx, makeReq("search_text", map[string]any{"path": "pkg", "query": "^$", "regexp": true}))
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	text := resultJSON(t, res)
	require.Empty(t, text["matches"], "zero bytes do not form a blank line")

	ctx = withRequestView(t.Context(), &requestView{sourceScope: "declarations", viewRoot: root})
	res, err = srv.handleSearchSymbols(ctx, makeReq("search_symbols", map[string]any{"path": "pkg", "query": "MissingName"}))
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	symbols := resultJSON(t, res)
	require.Empty(t, symbols["results"])
	for _, answer := range []map[string]any{text, symbols} {
		evidence := answer["source_evidence"].(map[string]any)
		require.Equal(t, float64(2), evidence["files_scanned"])
		require.Equal(t, "complete", evidence["coverage"])
		require.Equal(t, true, evidence["corpus_complete"])
	}
}

func TestSourceSearchTombstoneIsNotNegativeEvidence(t *testing.T) {
	srv, root := setupTestServer(t)
	ctx := withRequestView(t.Context(), &requestView{sourceScope: "text", viewRoot: root})
	ctx = withOverlayRequestSnapshot(ctx, &overlayRequestSnapshot{canonical: true, files: []daemon.OverlayFile{
		{Path: filepath.Join(root, "main.go"), Deleted: true},
	}})
	res, err := srv.handleSearchText(ctx, makeReq("search_text", map[string]any{"path": "main.go", "query": "helper"}))
	require.NoError(t, err)
	require.Empty(t, searchTextMatchPaths(t, res))
	evidence := resultJSON(t, res)["source_evidence"].(map[string]any)
	require.Equal(t, "no_eligible_files", evidence["coverage"])
	require.Equal(t, false, evidence["corpus_complete"])
}

func TestSourceSearchPendingScopePrecedesLimit(t *testing.T) {
	stack := newViewStack(t)
	require.NoError(t, os.MkdirAll(filepath.Join(stack.worktreeRoot, "selected"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "aaa.go"), []byte("package outside\n// needle outside\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "selected", "new.go"), []byte("package selected\n// needle current addition\n"), 0644))
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	stack.srv.freshnessWaiter = &fakeFreshnessWaiter{answer: func(int, string, string) (*indexer.CheckoutRefreshTicket, error) {
		t.Fatal("scoped text search waited for relationship publication")
		return nil, nil
	}}
	args := freshArgs(map[string]any{"query": "needle", "path": "selected", "limit": 1, requireExactArgName: true}, time.Second)
	res, err := stack.callHandler(t, stack.worktreeRoot, "search_text", args, stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/selected/new.go"}, searchTextMatchPaths(t, res))
	require.Contains(t, viewResultText(t, res), "needle current addition")
	require.NotContains(t, viewResultText(t, res), "needle outside")
	rider := resultFreshness(t, res)
	require.Equal(t, false, rider["complete"])
	require.Equal(t, false, rider["fresh"])
	require.Equal(t, "graph_pending", rider["fresh_reason"])
	require.Equal(t, "text", rider["freshness_scope"])
	require.Equal(t, "pending", rider["graph_freshness"])
}

func TestSourceSearchUTF16UsesDecodedTextAndRawEvidence(t *testing.T) {
	srv, root := setupTestServer(t)
	raw := utf16LEWithBOM(t, "package current\r\n// encodingneedle decoded source\r\n")
	path := filepath.Join(root, "current.go")
	require.NoError(t, os.WriteFile(path, raw, 0644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "asset.png"), raw, 0644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "binary.go"), append([]byte{'a', 0, 'b', 1}, []byte("encodingneedle")...), 0644))
	view := &requestView{sourceScope: "text", viewRoot: root}
	ctx := withRequestView(t.Context(), view)
	corpus, err := srv.sourceSearchSnapshot(ctx, view, nil, ResolvedScope{})
	require.NoError(t, err)
	var captured []byte
	for _, file := range corpus.files {
		if file.path == "current.go" {
			captured = file.content
		}
	}
	require.Equal(t, raw, captured)
	res, err := srv.handleSearchText(ctx, newSearchTextRequest("encodingneedle"))
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"current.go"}, searchTextMatchPaths(t, res))
	var answer struct {
		Matches []struct {
			Line int    `json:"line"`
			Text string `json:"text"`
		} `json:"matches"`
		Evidence struct {
			Verified bool `json:"verified"`
			Complete bool `json:"corpus_complete"`
		} `json:"source_evidence"`
	}
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, res)), &answer))
	require.Len(t, answer.Matches, 1)
	require.Equal(t, 2, answer.Matches[0].Line)
	require.Equal(t, "// encodingneedle decoded source", answer.Matches[0].Text)
	require.True(t, answer.Evidence.Verified)
	require.True(t, answer.Evidence.Complete)
	disk, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, disk)
}

func TestSourceSearchUsesCurrentDiskAndPinnedOverlayInventory(t *testing.T) {
	srv, root := setupTestServer(t)
	// Indexed bytes must not survive a disk deletion or an editor tombstone.
	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "disk.go"), []byte("package current\n// needle disk addition\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "deleted.go"), []byte("package old\n// needle tombstoned\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "replaced.go"), []byte("package old\n// needle obsolete\n"), 0644))
	ctx := withRequestView(context.Background(), &requestView{sourceScope: "text", viewRoot: root})
	ctx = withOverlayRequestSnapshot(ctx, &overlayRequestSnapshot{canonical: true, files: []daemon.OverlayFile{
		{Path: filepath.Join(root, "editor.go"), Content: "package editor\n// needle editor addition\n"},
		{Path: filepath.Join(root, "deleted.go"), Deleted: true},
		{Path: filepath.Join(root, "replaced.go"), Content: "package editor\n// needle editor replacement\n"},
	}})
	res, err := srv.handleSearchText(ctx, newSearchTextRequest("needle"))
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"disk.go", "editor.go", "replaced.go"}, searchTextMatchPaths(t, res))
	text := viewResultText(t, res)
	require.Contains(t, text, "needle disk addition")
	require.Contains(t, text, "needle editor addition")
	require.Contains(t, text, "needle editor replacement")
	require.NotContains(t, text, "obsolete")
	require.NotContains(t, text, "tombstoned")
	var answer struct {
		Evidence struct {
			Verified bool `json:"verified"`
			Complete bool `json:"corpus_complete"`
		} `json:"source_evidence"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &answer))
	require.True(t, answer.Evidence.Verified)
	require.True(t, answer.Evidence.Complete)
	res, err = srv.handleSearchText(ctx, newSearchTextRequest("helper"))
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Empty(t, searchTextMatchPaths(t, res), "deleted indexed main.go must not contribute hits")
}

func TestSourceSearchSnapshotRejectsByteBudgetWithoutPartialProof(t *testing.T) {
	srv, root := setupTestServer(t)
	srv.indexer = indexer.New(srv.graph, testRegistry(), config.IndexConfig{MaxFileSize: sourceSearchMaxBytes * 2}, zap.NewNop())
	path := filepath.Join(root, "large.go")
	require.NoError(t, os.WriteFile(path, []byte("package large\n"), 0644))
	// A sparse file reaches the bound without allocating a large test buffer.
	require.NoError(t, os.Truncate(path, sourceSearchMaxBytes+1))
	view := &requestView{sourceScope: "text", viewRoot: root}
	ctx := withRequestView(context.Background(), view)
	files, err := srv.sourceSearchSnapshot(ctx, view, []string{"large.go"}, ResolvedScope{})
	require.ErrorIs(t, err, indexer.ErrSourceSearchBudget)
	require.Nil(t, files)
}

func TestSourceSearchRegexpUsesPhysicalLines(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "lines.go"), []byte("package lines\r\n// marker\r\n"), 0644))
	ctx := withRequestView(context.Background(), &requestView{sourceScope: "text", viewRoot: root})
	req := newSearchTextRequest("^// marker$")
	req.Params.Arguments = map[string]any{"query": "^// marker$", "regexp": true, "path": "lines.go"}
	res, err := srv.handleSearchText(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	var answer struct {
		Matches []struct {
			Line int    `json:"line"`
			Text string `json:"text"`
		} `json:"matches"`
	}
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, res)), &answer))
	require.Len(t, answer.Matches, 1)
	require.Equal(t, 2, answer.Matches[0].Line)
	require.Equal(t, "// marker", answer.Matches[0].Text)
	req.Params.Arguments = map[string]any{"query": "^$", "regexp": true, "path": "lines.go"}
	res, err = srv.handleSearchText(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Empty(t, searchTextMatchPaths(t, res), "final newline must not invent an empty source line")
}

func TestSourceSearchWarmGlobalKeepsIndexedRoute(t *testing.T) {
	stack := newViewStack(t)
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), stack.worktreeRoot)
	req := newSearchTextRequest("Keeper")
	selector := graphview.Selector{Kind: graphview.SelectorAuto}
	view, err := stack.srv.resolveSourceRequestView(ctx, selector, &req, "search_text", requestFreshness{}, capabilityRequest{})
	require.NoError(t, err)
	require.Nil(t, view, "stable global search must retain the indexed route")
	req.Params.Arguments = map[string]any{"query": "Keeper", "path": "keep.go"}
	view, err = stack.srv.resolveSourceRequestView(ctx, selector, &req, "search_text", requestFreshness{}, capabilityRequest{})
	require.NoError(t, err)
	require.NotNil(t, view)
	require.Equal(t, "text", view.sourceScope)
}

func TestSourceSearchFallbackWaitsWithinOriginalDeadline(t *testing.T) {
	stack := newViewStack(t)
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), stack.worktreeRoot)
	req := newSearchTextRequest("Keeper")
	req.Params.Arguments = map[string]any{"query": "Keeper", "path": "keep.go"}
	deadline := time.Now().Add(time.Second)
	freshness := requestFreshness{requireFresh: true, requireExact: true, deadline: deadline, hasDeadline: true}
	view, err := stack.srv.resolveSourceRequestView(ctx, graphview.Selector{Kind: graphview.SelectorAuto}, &req, "search_text", freshness, capabilityRequest{})
	require.NoError(t, err)
	require.NotNil(t, view)
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	waiter := &fakeFreshnessWaiter{answerCtx: func(waitCtx context.Context, _ int, _, _ string) (*indexer.CheckoutRefreshTicket, error) {
		actual, ok := waitCtx.Deadline()
		require.True(t, ok)
		require.Equal(t, deadline, actual, "fallback must preserve the caller's absolute wait budget")
		return nil, indexer.ErrCheckoutRefreshStopped
	}}
	stack.srv.freshnessWaiter = waiter
	res, err := stack.srv.fallbackSourceSearch(withRequestView(ctx, view), req, view, func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		t.Fatal("exact source fallback served an unsettled graph")
		return nil, nil
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Len(t, waiter.observed(), 1, "fallback should wait internally rather than ask the caller to retry")
}

func TestSourceSearchWorktreeKeepsRepoEntryExclude(t *testing.T) {
	stack := newViewStack(t)
	cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), "global.yaml"))
	require.NoError(t, err)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: stack.repoRoot, Name: "repo", Exclude: []string{"selected/secrets/**"}}})
	cm.LoadWorkspaceConfig("repo", stack.repoRoot)
	stack.srv.configManager = cm
	require.NoError(t, os.MkdirAll(filepath.Join(stack.worktreeRoot, "selected", "secrets"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "selected", "secrets", "key.go"), []byte("package secrets\n// excludedneedle secret\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "selected", "public.go"), []byte("package public\n// excludedneedle public\n"), 0o644))
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	res, err := stack.callHandler(t, stack.worktreeRoot, "search_text", freshArgs(map[string]any{"query": "excludedneedle", "path": "selected", requireExactArgName: true}, time.Second), stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Equal(t, []string{"repo/selected/public.go"}, searchTextMatchPaths(t, res))
	res, err = stack.callHandler(t, stack.worktreeRoot, "search_text", freshArgs(map[string]any{"query": "excludedneedle", "path": "repo/selected/secrets/key.go", requireExactArgName: true}, time.Second), stack.srv.handleSearchText)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Empty(t, searchTextMatchPaths(t, res))
	require.Equal(t, "excluded_by_policy", resultJSON(t, res)["source_evidence"].(map[string]any)["coverage"])
	require.Equal(t, "pending", resultFreshness(t, res)["graph_freshness"])
}
