//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestSourceSearchRequiresContainedRepositoryDomain(t *testing.T) {
	stack := newViewStack(t)
	view := &requestView{sourceRepoPrefix: "repo"}
	require.True(t, stack.srv.sourceSearchDomainContained(view, ResolvedScope{RepoAllow: map[string]bool{"repo": true}}))
	require.False(t, stack.srv.sourceSearchDomainContained(view, ResolvedScope{RepoAllow: map[string]bool{"repo": true, "other": true}}), "selected checkout cannot prove a broader search corpus")
	require.False(t, stack.srv.sourceSearchDomainContained(view, ResolvedScope{RepoAllow: map[string]bool{"other": true}}))
	require.False(t, stack.srv.sourceSearchDomainContained(view, ResolvedScope{}), "unscoped multi-repository search must retain all repositories")
}

func TestSourceNameSearchPendingUsesCurrentDeclarations(t *testing.T) {
	stack := newViewStack(t)
	require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "keep.go"), []byte("package repo\nfunc RenamedKeeper() {}\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "new.go"), []byte("package repo\nfunc KeeperAdded() {}\n"), 0644))
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	stack.srv.freshnessWaiter = &fakeFreshnessWaiter{answer: func(int, string, string) (*indexer.CheckoutRefreshTicket, error) {
		t.Fatal("declaration lookup waited for unrelated relationship publication")
		return nil, nil
	}}
	res, err := stack.callHandler(t, stack.worktreeRoot, "search_symbols", freshArgs(map[string]any{"query": "Keeper", "query_class": "symbol", requireExactArgName: true}, time.Second), stack.srv.handleSearchSymbols)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	var answer struct {
		Results []map[string]any `json:"results"`
		Ranking string           `json:"ranking"`
	}
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, res)), &answer))
	require.Equal(t, "lexical_name", answer.Ranking)
	require.Len(t, answer.Results, 2)
	require.Equal(t, "RenamedKeeper", answer.Results[0]["name"])
	require.Equal(t, "repo/keep.go::RenamedKeeper", answer.Results[0]["id"])
	require.Equal(t, "KeeperAdded", answer.Results[1]["name"])
	for _, result := range answer.Results {
		require.NotContains(t, result, "fan_in")
		require.NotContains(t, result, "fan_out")
	}
	rider := resultFreshness(t, res)
	require.Equal(t, false, rider["complete"])
	require.Equal(t, false, rider["fresh"])
	require.Equal(t, "graph_pending", rider["fresh_reason"])
	require.Equal(t, "declarations", rider["freshness_scope"])
	require.Equal(t, "pending", rider["graph_freshness"])
	require.NoError(t, os.Remove(filepath.Join(stack.worktreeRoot, "keep.go")))
	res, err = stack.callHandler(t, stack.worktreeRoot, "search_symbols", freshArgs(map[string]any{"query": "RenamedKeeper", "query_class": "symbol", requireExactArgName: true}, time.Second), stack.srv.handleSearchSymbols)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, res)), &answer))
	require.Empty(t, answer.Results, "disk deletion must remove the current declaration")
}

func TestSourceNameSearchShortCallerDeadline(t *testing.T) {
	srv, root := setupTestServer(t)
	view := &requestView{sourceScope: "declarations", viewRoot: root}
	ctx, cancel := context.WithTimeout(withRequestView(context.Background(), view), time.Second)
	defer cancel()
	res, err := srv.handleSearchSymbols(ctx, makeReq("search_symbols", map[string]any{"query": "helper", "format": "json"}))
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), "main.go::helper")
}

// In a large repository, parsing every file that may hold a name takes longer
// than the default wait. Only a deadline the caller asked for ends it, and then
// the file in which the index knows the name is still parsed.
func TestSourceNameSearchParsesPastTheDefaultWait(t *testing.T) {
	// The process-wide idle-heap release would still run when the bubble ends.
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	synctest.Test(t, func(t *testing.T) {
		srv, root := setupTestServerWithRegistry(t, reg)
		t.Cleanup(srv.DrainBackground)
		require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"), []byte("package main\nfunc helperOne() {}\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "b.go"), []byte("package main\n// See helper.\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "other.go"), []byte("package main\nfunc helperTwo() {}\n"), 0o644))
		extractor, ok := srv.indexer.Registry().GetByLanguage("go")
		require.True(t, ok)
		srv.indexer.Registry().Register(&sourceNameCountingExtractor{Extractor: extractor, wait: 2 * freshnessDefaultWait / 3})
		for _, tc := range []struct {
			name string
			ask  func(ctx context.Context, view *requestView, deadline time.Time) context.Context
		}{
			{"nothing", nil},
			{"require_fresh", func(ctx context.Context, view *requestView, deadline time.Time) context.Context {
				view.freshness = &requestFreshnessOutcome{deadline: deadline}
				return ctx
			}},
			{"wait_deadline", func(ctx context.Context, view *requestView, deadline time.Time) context.Context {
				view.sourceRequestFreshness = requestFreshness{deadline: deadline, hasDeadline: true}
				return ctx
			}},
			{"require_fresh and require_exact", func(ctx context.Context, view *requestView, deadline time.Time) context.Context {
				view.sourceRequestFreshness = requestFreshness{requireFresh: true, requireExact: true}
				return context.WithValue(ctx, freshSymbolDeadlineKey{}, deadline)
			}},
		} {
			view := &requestView{sourceScope: "declarations", viewRoot: root}
			ctx := withRequestView(t.Context(), view)
			if tc.ask != nil {
				ctx = tc.ask(ctx, view, time.Now().Add(freshnessDefaultWait))
			}
			req := makeReq("search_symbols", map[string]any{"query": "helper", "format": "json"})
			res, err := srv.handleSourceSearchSymbols(ctx, req, view, "helper", pathFilterResult{}, ResolvedScope{})
			require.NoError(t, err, tc.name)
			text := viewResultText(t, res)
			if view.sourceRequestFreshness.requireExact {
				require.True(t, res.IsError, "%s: %s", tc.name, text)
				require.Contains(t, text, "search_symbols: context deadline exceeded, files parsed: 2;", tc.name)
				continue
			}
			answer := resultJSON(t, res)
			require.Contains(t, text, "a.go::helperOne", tc.name)
			require.Contains(t, text, "main.go::helper", tc.name)
			evidence := answer["source_evidence"].(map[string]any)
			if tc.ask == nil {
				require.Contains(t, text, "other.go::helperTwo")
				require.Equal(t, "complete", evidence["coverage"])
				continue
			}
			require.NotContains(t, text, "other.go::helperTwo", tc.name)
			require.Equal(t, "partial", evidence["coverage"], tc.name)
			require.Equal(t, float64(3), evidence["files_parsed"], tc.name)
		}
	})
}

func TestSourceNameSearchCoverage(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "hidden_test.go"), []byte("package main\nfunc TestHidden() {}\n"), 0o644))
	srv.indexer.SetExcludePatterns([]string{"**/*_test.go"})
	ctx := withRequestView(t.Context(), &requestView{sourceScope: "declarations", viewRoot: root})
	for _, tc := range []struct {
		path, coverage string
		scanned        int
	}{
		{"main.go", "complete", 1},
		{"absent.go", "no_eligible_files", 0},
		{"hidden_test.go", "excluded_by_policy", 0},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res, err := srv.handleSearchSymbols(ctx, makeReq("search_symbols", map[string]any{"query": "TestHidden", "path": tc.path}))
			require.NoError(t, err)
			require.False(t, res.IsError, viewResultText(t, res))
			got := resultJSON(t, res)
			require.Empty(t, got["results"])
			evidence := got["source_evidence"].(map[string]any)
			require.Equal(t, tc.coverage, evidence["coverage"])
			require.Equal(t, tc.coverage == "complete", evidence["corpus_complete"])
			require.Equal(t, float64(tc.scanned), evidence["files_scanned"])
			require.Equal(t, float64(0), evidence["files_parsed"])
		})
	}
}

func TestSourceNameSearchPaginationKeepsCompletedCoverage(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "other.go"), []byte("package main\nfunc helperTwo() {}\n"), 0o644))
	ctx := withRequestView(t.Context(), &requestView{sourceScope: "declarations", viewRoot: root})
	res, err := srv.handleSearchSymbols(ctx, makeReq("search_symbols", map[string]any{"query": "helper", "limit": 1}))
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	got := resultJSON(t, res)
	require.Equal(t, true, got["truncated"])
	require.NotEmpty(t, got["next_cursor"])
	evidence := got["source_evidence"].(map[string]any)
	require.Equal(t, float64(2), evidence["files_scanned"])
	require.Equal(t, true, evidence["corpus_complete"])
	require.Equal(t, "complete", evidence["coverage"])
}

func TestSourceNameSearchQualifiedNamePrefilter(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "client.go"), []byte("\xef\xbb\xbfpackage main\ntype Client struct{}\nfunc (c Client) Send() {}\n"), 0644))
	view := &requestView{sourceScope: "declarations", viewRoot: root}
	ctx := withRequestView(context.Background(), view)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"query": "Client.Send", "path": "client.go"}
	res, err := srv.handleSourceSearchSymbols(ctx, req, view, "Client.Send", pathFilterResult{paths: []string{"client.go"}}, ResolvedScope{})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), "client.go::Client.Send")
}

func TestSourceNameSearchListsBindingsAfterDeclarations(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"), []byte("package main\nfunc first(idx int) int {\n\tidx2 := idx\n\treturn idx2\n}\nfunc second(idx int) int { return idx }\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "z.go"), []byte("package main\nfunc idx() {}\nvar idxCount int\n"), 0644))
	view := &requestView{sourceScope: "declarations", viewRoot: root}
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"query": "idx", "max_per_file": 10}
	res, err := srv.handleSourceSearchSymbols(withRequestView(t.Context(), view), req, view, "idx", pathFilterResult{}, ResolvedScope{})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	var answer struct {
		Results []map[string]any `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, res)), &answer))
	var kinds []string
	for _, result := range answer.Results {
		kinds = append(kinds, fmt.Sprint(result["kind"], ":", result["id"]))
	}
	require.GreaterOrEqual(t, len(kinds), 3, kinds)
	require.Equal(t, "function:z.go::idx", kinds[0], "the exact declaration leads")
	require.Equal(t, "variable:z.go::idxCount", kinds[1], "a partial declaration still precedes the bindings")
	for _, k := range kinds[2:] {
		require.Regexp(t, `^(param|local):a\.go::`, k, kinds)
	}
}

func TestSourceNameSearchUTF16Declarations(t *testing.T) {
	srv, root := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "current.go"), utf16LEWithBOM(t, "package main\nfunc DecodedDeclaration() {}\n"), 0644))
	view := &requestView{sourceScope: "declarations", viewRoot: root}
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"query": "DecodedDeclaration", "path": "current.go"}
	res, err := srv.handleSourceSearchSymbols(withRequestView(t.Context(), view), req, view, "DecodedDeclaration", pathFilterResult{paths: []string{"current.go"}}, ResolvedScope{})
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	require.Contains(t, viewResultText(t, res), "current.go::DecodedDeclaration")
}

func TestSourceNameSearchRetainsGraphDispatchForGraphRequirements(t *testing.T) {
	stack := newViewStack(t)
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), stack.worktreeRoot)
	resolve := func(args map[string]any, capabilities capabilityRequest) *requestView {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Arguments = args
		view, err := stack.srv.resolveSourceRequestView(ctx, graphview.Selector{Kind: graphview.SelectorAuto}, &req, "search_symbols", requestFreshness{}, capabilities)
		require.NoError(t, err)
		return view
	}
	require.Nil(t, resolve(map[string]any{"query": "Keeper"}, capabilityRequest{}), "stable global lookup retains the warm indexed route")
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	require.NotNil(t, resolve(map[string]any{"query": "Keeper"}, capabilityRequest{}))
	require.Nil(t, resolve(map[string]any{"query": "how request validation works", "query_class": "concept"}, capabilityRequest{}))
	require.Nil(t, resolve(map[string]any{"query": "Keeper", "assist": "deep"}, capabilityRequest{}))
	require.Nil(t, resolve(map[string]any{"query": "Keeper", "assist": "on"}, capabilityRequest{}))
	require.Nil(t, resolve(map[string]any{"query": "how request validation works", "query_class": "symbol"}, capabilityRequest{}), "pinning symbol class cannot turn a concept into literal declaration lookup")
	require.Nil(t, resolve(map[string]any{"query": "Keeper"}, capabilityRequest{required: []graphview.CapabilityID{graphview.CapSyntaxGraph}}))
	require.Nil(t, resolve(map[string]any{"query": "Keeper"}, capabilityRequest{requireComplete: true}))
}

func TestSourceNameGoEscapesDoNotParseUnrelatedFiles(t *testing.T) {
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	srv, root := setupTestServerWithRegistry(t, reg)
	extractor, ok := srv.indexer.Registry().GetByLanguage("go")
	require.True(t, ok)
	counting := &sourceNameCountingExtractor{Extractor: extractor}
	srv.indexer.Registry().Register(counting)
	for i := 0; i < 22; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("escaped%d.go", i)), []byte("package main\nconst Escaped = \"\\u0041\\U00000042\"\n"), 0644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "target.go"), []byte("package main\nfunc MatchedName() {}\nfunc Étude() {}\n"), 0644))
	view := &requestView{sourceScope: "declarations", viewRoot: root}
	ctx := withRequestView(context.Background(), view)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"query": "MatchedName"}
	result, err := srv.handleSourceSearchSymbols(ctx, req, view, "MatchedName", pathFilterResult{}, ResolvedScope{})
	require.NoError(t, err)
	require.False(t, result.IsError, viewResultText(t, result))
	require.Equal(t, []string{"target.go"}, counting.snapshotPaths())
	var answer map[string]any
	require.NoError(t, json.Unmarshal([]byte(viewResultText(t, result)), &answer))
	evidence := answer["source_evidence"].(map[string]any)
	require.Equal(t, float64(24), evidence["files_scanned"])
	require.Equal(t, float64(1), evidence["files_parsed"])
	require.Contains(t, viewResultText(t, result), "target.go::MatchedName")
	counting.resetPaths()
	result, err = srv.handleSourceSearchSymbols(ctx, req, view, "étude", pathFilterResult{}, ResolvedScope{})
	require.NoError(t, err)
	require.False(t, result.IsError, viewResultText(t, result))
	require.Equal(t, []string{"target.go"}, counting.snapshotPaths())
	require.Contains(t, viewResultText(t, result), "target.go::Étude")
}

func TestSourceNameNonGoEscapesKeepConservativeExtraction(t *testing.T) {
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	srv, root := setupTestServerWithRegistry(t, reg)
	extractor, ok := srv.indexer.Registry().GetByLanguage("java")
	require.True(t, ok)
	counting := &sourceNameCountingExtractor{Extractor: extractor}
	srv.indexer.Registry().Register(counting)
	require.NoError(t, os.WriteFile(filepath.Join(root, "escaped.java"), []byte("class Escaped { String token = \"\\u0041\"; }\n"), 0644))
	view := &requestView{sourceScope: "declarations", viewRoot: root}
	ctx := withRequestView(context.Background(), view)
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"query": "AbsentName"}
	result, err := srv.handleSourceSearchSymbols(ctx, req, view, "AbsentName", pathFilterResult{}, ResolvedScope{})
	require.NoError(t, err)
	require.False(t, result.IsError, viewResultText(t, result))
	require.Equal(t, []string{"escaped.java"}, counting.snapshotPaths())
}
