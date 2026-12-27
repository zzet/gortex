//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

// changedSinceIndexed indexes a repository and then changes its files: what a
// new checkout looks like while only the primary's index is ready.
func changedSinceIndexed(t *testing.T) (*Server, string) {
	t.Helper()
	srv, root := setupTestServer(t)
	write := func(name, body string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("package main\n"+body), 0o644))
	}
	write("app/[id]/kept.go", "func TargetKept() {}\n")
	write("renamed.go", "func TargetOld() {}\n")
	write("hidden.go", "func TargetHidden() {}\n")
	write("gone.go", "func TargetGone() {}\n")
	_, err := srv.indexer.Index(root)
	require.NoError(t, err)
	write("app/[id]/kept.go", "\nfunc TargetKept() {}\n")
	write("renamed.go", "func TargetNew() {}\n")
	require.NoError(t, os.Remove(filepath.Join(root, "gone.go")))
	write("saved.go", "func TargetSaved() {}\n")
	write("unknown.go", "func TargetUnknown() {}\n")
	srv.indexer.SetExcludePatterns([]string{"hidden.go"})
	return srv, root
}

// failFirstRead lets the first attempt to read every file end with failure.
func failFirstRead(ctx context.Context, failure error) context.Context {
	failed := false
	return withSourceSearchHook(ctx, func(stage sourceSearchStage, _ string) error {
		if stage != sourceSearchStageBeforeInventory || failed {
			return nil
		}
		failed = true
		return failure
	})
}

func namesAndLines(answer map[string]any) []string {
	rows := []string{}
	for _, raw := range answer["results"].([]any) {
		row := raw.(map[string]any)
		rows = append(rows, fmt.Sprintf("%v:%v", row["name"], row["start_line"]))
	}
	return rows
}

// The index says where to look, the files say what is there: no old line, old
// name, deleted or excluded file, and nothing is claimed to be absent.
func TestSourceNameSearchPartialAnswer(t *testing.T) {
	srv, root := changedSinceIndexed(t)
	fresh := func(view *requestView) {
		view.freshness = &requestFreshnessOutcome{deadline: time.Now().Add(time.Minute)}
	}
	strict := func(view *requestView) {
		fresh(view)
		view.sourceRequestFreshness = requestFreshness{requireFresh: true, requireExact: true}
	}
	complete := func(view *requestView) {
		view.sourceCapabilities.required = []graphview.CapabilityID{graphview.CapSearchSymbols}
	}
	for _, tc := range []struct {
		name, query string
		ask         func(*requestView)
		rows        []string // nil: an error
		note        string
	}{
		{"default limit", "Target", nil, []string{"TargetKept:3", "TargetNew:2", "TargetSaved:2"}, "other files may hold more"},
		{"name the index does not know", "TargetUnknown", nil, []string{}, "does not establish absence"},
		{"require_fresh", "TargetKept", fresh, []string{"TargetKept:3"}, "other files may hold more"},
		{"require_fresh and require_exact", "TargetKept", strict, nil, ""},
		{"required capability", "TargetKept", complete, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv.slowSourceReads.known = nil
			view := &requestView{sourceScope: "declarations", viewRoot: root, sourcePendingPaths: []string{"saved.go"}}
			if tc.ask != nil {
				tc.ask(view)
			}
			ctx := failFirstRead(withRequestView(t.Context(), view), context.DeadlineExceeded)
			res, err := srv.handleSearchSymbols(ctx, makeReq("search_symbols", map[string]any{"query": tc.query, "format": "json"}))
			require.NoError(t, err)
			if tc.rows == nil {
				require.True(t, res.IsError, viewResultText(t, res))
				require.Contains(t, viewResultText(t, res), "search_symbols: context deadline exceeded, files parsed: 0; set a later wait_deadline")
				return
			}
			answer := resultJSON(t, res)
			require.Equal(t, tc.rows, namesAndLines(answer))
			require.Equal(t, false, answer["count_is_exact"])
			require.Contains(t, answer["partial_note"], tc.note)
			evidence := answer["source_evidence"].(map[string]any)
			require.Equal(t, "partial", evidence["coverage"])
			require.Equal(t, "deadline_exceeded", evidence["partial_reason"])
			require.Equal(t, false, evidence["corpus_complete"])
			if view.freshness != nil {
				require.False(t, view.freshness.fresh)
				require.Equal(t, freshReasonDeadlineExceeded, view.freshness.reason)
			}
		})
	}
}

func TestSourceNameSearchRequestEndIsNotAPartialAnswer(t *testing.T) {
	srv, root := changedSinceIndexed(t)
	ctx, cancel := context.WithTimeout(withRequestView(t.Context(), &requestView{sourceScope: "declarations", viewRoot: root}), 20*time.Millisecond)
	defer cancel()
	hooked := withSourceSearchHook(ctx, func(sourceSearchStage, string) error {
		<-ctx.Done()
		return ctx.Err()
	})
	res, err := srv.handleSearchSymbols(hooked, makeReq("search_symbols", map[string]any{"query": "Target"}))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, res)
	require.Empty(t, srv.slowSourceReads.known, "a request with less time than the default says nothing about the checkout")
}

// A checkout whose files could not all be read costs the limit once, not once
// per search. A path or a limit of the caller's own still reads every file.
func TestSourceNameSearchRemembersASlowRead(t *testing.T) {
	srv, root := changedSinceIndexed(t)
	search := func(ctx context.Context, view *requestView, path string) (coverage any, rows []string) {
		t.Helper()
		view.sourceScope, view.viewRoot = "declarations", root
		args := map[string]any{"query": "TargetUnknown", "format": "json"}
		if path != "" {
			args["path"] = path
		}
		res, err := srv.handleSearchSymbols(withRequestView(ctx, view), makeReq("search_symbols", args))
		require.NoError(t, err)
		answer := resultJSON(t, res)
		return answer["source_evidence"].(map[string]any)["coverage"], namesAndLines(answer)
	}
	found := []string{"TargetUnknown:2"}

	coverage, rows := search(failFirstRead(t.Context(), context.DeadlineExceeded), &requestView{}, "")
	require.Equal(t, "partial", coverage)
	require.Empty(t, rows)
	unread := withSourceSearchHook(t.Context(), func(sourceSearchStage, string) error {
		t.Error("the files were read again")
		return nil
	})
	coverage, rows = search(unread, &requestView{}, "")
	require.Equal(t, "partial", coverage)
	require.Empty(t, rows)

	coverage, rows = search(t.Context(), &requestView{}, "unknown.go")
	require.Equal(t, "complete", coverage)
	require.Equal(t, found, rows)
	asked := &requestView{sourceRequestFreshness: requestFreshness{deadline: time.Now().Add(time.Minute), hasDeadline: true}}
	coverage, rows = search(t.Context(), asked, "")
	require.Equal(t, "complete", coverage)
	require.Equal(t, found, rows)
	coverage, _ = search(t.Context(), &requestView{sourceCheckoutIncarnation: "new"}, "")
	require.Equal(t, "complete", coverage, "another checkout is not slow")

	require.Len(t, srv.slowSourceReads.known, 1)
	for key, read := range srv.slowSourceReads.known {
		read.until = time.Now()
		srv.slowSourceReads.known[key] = read
	}
	coverage, rows = search(t.Context(), &requestView{}, "")
	require.Equal(t, "complete", coverage)
	require.Equal(t, found, rows)
}

func TestSourceNameSearchPartialAnswerThroughTheCheckout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		route   store_sqlite.RouteState
		failure error
		args    map[string]any
		rows    []string
		reason  string
	}{
		{"index of the primary", store_sqlite.RoutePending, context.DeadlineExceeded, map[string]any{"query": "Keeper"}, []string{"Keeper:4"}, "deadline_exceeded"},
		{"explicit selector", store_sqlite.RoutePending, context.DeadlineExceeded, worktreeViewArgs(), []string{"Keeper:4"}, "deadline_exceeded"},
		{"name of the checkout before its index", store_sqlite.RoutePending, context.DeadlineExceeded, map[string]any{"query": "Fresh"}, []string{}, "deadline_exceeded"},
		{"index of the checkout", store_sqlite.RouteActive, context.DeadlineExceeded, map[string]any{"query": "Fresh", "path": "added.go"}, []string{"Fresh:2"}, "deadline_exceeded"},
		{"too many files", store_sqlite.RoutePending, fmt.Errorf("%w: test", indexer.ErrSourceSearchBudget), map[string]any{"query": "Keeper"}, []string{"Keeper:4"}, "resource_budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := newSearchViewStack(t)
			stack.srv.freshnessWaiter = &fakeFreshnessWaiter{} // no index will be ready
			require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "keep.go"), []byte("package repo\n\n// Moved down.\nfunc Keeper() {}\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "added.go"), []byte("package repo\nfunc Fresh() {}\n"), 0o644))
			routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, tc.route)
			args := map[string]any{"query": "Keeper", "format": "json"}
			for name, value := range tc.args {
				args[name] = value
			}
			ctx := WithSessionCWD(WithSessionID(t.Context(), viewTestSession), stack.worktreeRoot)
			res, err := stack.srv.wrapToolHandler(stack.srv.handleSearchSymbols)(failFirstRead(ctx, tc.failure), makeReq("search_symbols", args))
			require.NoError(t, err)
			answer := resultJSON(t, res)
			require.Equal(t, tc.rows, namesAndLines(answer))
			evidence := answer["source_evidence"].(map[string]any)
			require.Equal(t, "partial", evidence["coverage"])
			require.Equal(t, tc.reason, evidence["partial_reason"])
			rider := resultFreshness(t, res)
			require.Equal(t, true, rider["exact"], "every row was read from the selected checkout")
			require.Equal(t, viewTestWorktree, rider["checkout_id"])
			require.Equal(t, "declarations", rider["freshness_scope"])
		})
	}
}
