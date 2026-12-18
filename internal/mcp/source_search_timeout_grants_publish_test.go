package mcp

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

func sourceGrantView(repo string) *requestView {
	return &requestView{
		rider:                 graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorAuto}),
		selectedAutomatically: true, sourceScope: "text", viewRoot: repo,
	}
}

func configureTimeoutGrants(t *testing.T, server *Server, repo string, bodies ...string) {
	t.Helper()
	dir := t.TempDir()
	grants := make([]config.FileGrant, 0, len(bodies))
	for i, body := range bodies {
		path := filepath.Join(dir, "note-"+string(rune('0'+i))+".md")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		grant, err := config.InspectFileGrant(path)
		require.NoError(t, err)
		grants = append(grants, grant)
	}
	configureTestFileGrants(t, server, repo, "notes", grants)
}

func TestSourceSearchTimeoutGrantInterruption(t *testing.T) {
	t.Run("keeps verified grant prefix and reports partial coverage", func(t *testing.T) {
		server, repo := setupTestServer(t)
		configureTimeoutGrants(t, server, repo, "grant needle one\n", "grant needle two\n")
		ctx := withRequestView(context.Background(), sourceGrantView(repo))
		grantReads := 0
		ctx = withSourceSearchHook(ctx, func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeGrantRead {
				grantReads++
				if grantReads == 2 {
					return errSourceSearchCutoff
				}
			}
			return nil
		})
		res, err := server.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "grant needle", "format": "json"}))
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Equal(t, float64(1), got["count"])
		match := got["matches"].([]any)[0].(map[string]any)
		require.Contains(t, match["text"], "grant needle one")
		require.NotContains(t, viewResultText(t, res), "grant needle two")
		require.Equal(t, false, got["count_is_exact"])
		require.Contains(t, got["partial_note"], "grant coverage is partial")
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "complete", evidence["coverage"])
		require.Equal(t, true, evidence["corpus_complete"])
		grantEvidence := got["grant_evidence"].(map[string]any)
		require.Equal(t, true, grantEvidence["verified_per_file"])
		require.Equal(t, false, grantEvidence["snapshot"])
		require.Equal(t, float64(1), grantEvidence["files_scanned"])
		require.Equal(t, "partial", grantEvidence["coverage"])
		require.Equal(t, "deadline_exceeded", grantEvidence["partial_reason"])
		require.Equal(t, 2, grantReads)

		grantReads = 0
		textCtx := withRequestView(context.Background(), sourceGrantView(repo))
		textCtx = withSourceSearchHook(textCtx, func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeGrantRead {
				grantReads++
				if grantReads == 2 {
					return errSourceSearchCutoff
				}
			}
			return nil
		})
		res, err = server.handleSearchText(textCtx, makeReq("search_text", map[string]any{"query": "grant needle", "format": "text"}))
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		text := viewResultText(t, res)
		require.Contains(t, text, "grant coverage partial: deadline_exceeded; count_is_exact=false")
		require.Contains(t, text, "grant_evidence: verified_per_file=true snapshot=false files_scanned=1 coverage=partial partial_reason=deadline_exceeded")
		require.Contains(t, text, "grant needle one")
		require.NotContains(t, text, "grant needle two")
	})

	t.Run("zero match grant-only interruption does not establish absence", func(t *testing.T) {
		server, repo := setupTestServer(t)
		configureTimeoutGrants(t, server, repo, "grant needle one\n")
		ctx := withRequestView(context.Background(), sourceGrantView(repo))
		ctx = withSourceSearchHook(ctx, func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeGrantRead {
				return errSourceSearchCutoff
			}
			return nil
		})
		res, err := server.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "grant needle", "format": "json"}))
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		require.Empty(t, got["matches"])
		require.Equal(t, false, got["count_is_exact"])
		require.Contains(t, got["partial_note"], "does not establish absence")
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "complete", evidence["coverage"])
		grantEvidence := got["grant_evidence"].(map[string]any)
		require.Equal(t, "partial", grantEvidence["coverage"])
		require.Equal(t, "deadline_exceeded", grantEvidence["partial_reason"])
		require.Equal(t, float64(0), grantEvidence["files_scanned"])

		ctx = withRequestView(context.Background(), sourceGrantView(repo))
		ctx = withSourceSearchHook(ctx, func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeGrantRead {
				return errSourceSearchCutoff
			}
			return nil
		})
		res, err = server.handleSearchText(ctx, makeReq("search_text", map[string]any{"query": "grant needle", "format": "text"}))
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		text := viewResultText(t, res)
		require.Contains(t, text, "grant coverage partial: deadline_exceeded; count_is_exact=false; zero matches does not establish absence")
		require.Contains(t, text, "grant_evidence: verified_per_file=true snapshot=false files_scanned=0 coverage=partial partial_reason=deadline_exceeded")
	})
}

func callStackSearchTextWithHook(t *testing.T, stack *viewStack, args map[string]any, hook sourceSearchHook) (*mcplib.CallToolResult, error) {
	t.Helper()
	req := makeReq("search_text", args)
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), stack.worktreeRoot)
	ctx = withSourceSearchHook(ctx, hook)
	return stack.srv.wrapToolHandler(stack.srv.handleSearchText)(ctx, req)
}

func TestSourceSearchTimeoutPublicationIdentityRefusesLimitAndPartialPaths(t *testing.T) {
	for _, timeoutPath := range []bool{false, true} {
		for _, mutation := range []string{"root", "incarnation"} {
			name := "limit"
			if timeoutPath {
				name = "timeout"
			}
			t.Run(name+"/"+mutation, func(t *testing.T) {
				stack := newViewStack(t)
				dir := filepath.Join(stack.worktreeRoot, "bench", "load")
				require.NoError(t, os.MkdirAll(dir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"),
					[]byte("package benchmark\n// bench/load/README.md\n"), 0o644))
				routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
				mutated := false
				hook := func(stage sourceSearchStage, target string) error {
					if timeoutPath && stage == sourceSearchStageBeforeScanFile && !mutated {
						return errSourceSearchCutoff
					}
					if stage == sourceSearchStageBeforePublish && !mutated {
						mutated = true
						switch mutation {
						case "root":
							displaced := stack.worktreeRoot + "-displaced"
							require.NoError(t, os.Rename(stack.worktreeRoot, displaced))
							require.NoError(t, os.MkdirAll(stack.worktreeRoot, 0o755))
							t.Cleanup(func() {
								_ = os.RemoveAll(stack.worktreeRoot)
								_ = os.Rename(displaced, stack.worktreeRoot)
							})
						case "incarnation":
							raw, err := sql.Open("sqlite", stack.dbPath)
							require.NoError(t, err)
							defer raw.Close()
							_, err = raw.Exec("UPDATE checkouts SET incarnation = ? WHERE checkout_id = ?", "inc-displaced", viewTestWorktree)
							require.NoError(t, err)
						}
					}
					return nil
				}
				args := map[string]any{"query": "bench/load/README.md", "format": "json"}
				if !timeoutPath {
					args["limit"] = 1
				}
				res, err := callStackSearchTextWithHook(t, stack, args, hook)
				require.NoError(t, err)
				require.True(t, res.IsError, "result = %s", viewResultText(t, res))
				want := "physical root changed"
				if mutation == "incarnation" {
					want = "checkout identity changed"
				}
				require.Contains(t, viewResultText(t, res), want)
				require.True(t, mutated)
			})
		}
	}
}

func TestSourceSearchTimeoutFallbackPreservesDefaultCeiling(t *testing.T) {
	stack := newViewStack(t)
	routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), stack.worktreeRoot)
	req := makeReq("search_text", map[string]any{"query": "Keeper"})
	view, viewErr := stack.srv.resolveSourceRequestView(ctx, graphview.Selector{Kind: graphview.SelectorAuto}, &req, "search_text", requestFreshness{}, capabilityRequest{})
	require.NoError(t, viewErr)
	require.NotNil(t, view)
	deadline := time.Now().Add(3 * time.Second)
	ctx = withSourceSearchFallbackDeadline(ctx, deadline)
	waiter := &fakeFreshnessWaiter{answerCtx: func(waitCtx context.Context, _ int, _, _ string) (*indexer.CheckoutRefreshTicket, error) {
		actual, ok := waitCtx.Deadline()
		require.True(t, ok)
		require.Equal(t, deadline, actual, "fallback must keep the derived ceiling even when view.freshness is nil")
		return nil, indexer.ErrCheckoutRefreshStopped
	}}
	stack.srv.freshnessWaiter = waiter
	res, err := stack.srv.fallbackSourceSearch(ctx, req, view, func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		t.Fatal("exact fallback served an unsettled graph")
		return nil, nil
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Len(t, waiter.observed(), 1)
}

func TestSourceSearchTimeoutFreshnessSemantics(t *testing.T) {
	newStack := func(t *testing.T) *viewStack {
		t.Helper()
		stack := newViewStack(t)
		dir := filepath.Join(stack.worktreeRoot, "bench", "load")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"),
			[]byte("package benchmark\n// bench/load/README.md\n"), 0o644))
		routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RoutePending)
		stack.srv.freshnessWaiter = &fakeFreshnessWaiter{answer: func(int, string, string) (*indexer.CheckoutRefreshTicket, error) {
			t.Fatal("source text search waited for graph publication")
			return nil, nil
		}}
		return stack
	}

	t.Run("missed freshness deadline reports fresh false", func(t *testing.T) {
		stack := newStack(t)
		args := freshArgs(map[string]any{"query": "bench/load/README.md", "format": "json"}, 5*time.Second)
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeScanFile {
				return errSourceSearchCutoff
			}
			return nil
		}
		res, err := callStackSearchTextWithHook(t, stack, args, hook)
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "partial", evidence["coverage"])
		require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
		rider := resultFreshness(t, res)
		require.Equal(t, false, rider["fresh"], "rider = %v", rider)
		require.Equal(t, "deadline_exceeded", rider["fresh_reason"])
	})

	t.Run("verified limited page retains fresh true", func(t *testing.T) {
		stack := newStack(t)
		args := freshArgs(map[string]any{"query": "bench/load/README.md", "limit": 1, "format": "json"}, 5*time.Second)
		res, err := callStackSearchTextWithHook(t, stack, args, func(sourceSearchStage, string) error { return nil })
		require.NoError(t, err)
		require.False(t, res.IsError, viewResultText(t, res))
		got := resultJSON(t, res)
		evidence := got["source_evidence"].(map[string]any)
		require.Equal(t, "limit_reached", evidence["coverage"])
		require.Equal(t, true, got["_truncated_by_limit"])
		require.Equal(t, false, got["count_is_exact"])
		rider := resultFreshness(t, res)
		require.Equal(t, true, rider["fresh"], "rider = %v", rider)
	})

	t.Run("strict stale refusal uses typed deadline refusal", func(t *testing.T) {
		stack := newStack(t)
		args := freshArgs(map[string]any{"query": "bench/load/README.md", "require_exact": true, "format": "json"}, 5*time.Second)
		hook := func(stage sourceSearchStage, target string) error {
			if stage == sourceSearchStageBeforeScanFile {
				return errSourceSearchCutoff
			}
			return nil
		}
		res, err := callStackSearchTextWithHook(t, stack, args, hook)
		require.NoError(t, err)
		require.True(t, res.IsError, "result = %s", viewResultText(t, res))
		text := viewResultText(t, res)
		require.Contains(t, text, "view_building")
		require.Contains(t, text, "wait_deadline")
		require.Contains(t, text, "require_exact")
	})
}
