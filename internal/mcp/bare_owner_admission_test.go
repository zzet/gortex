//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func TestBareOwnerSelectionRefusesOnlyAffectedViews(t *testing.T) {
	f := newViewStackWithSibling(t)
	fences := []store_sqlite.BareOwnerTransition{{
		BareOwnerObservation: store_sqlite.BareOwnerObservation{
			Graph: store_sqlite.DedicatedGraph{GraphID: f.graphID, RepoPrefix: "repo", FamilyID: viewTestFamily},
		},
		Phase: store_sqlite.BareOwnerRebuilding,
	}}
	for _, tc := range []struct {
		name, cwd string
		view      graphview.Selector
	}{
		{"owner", f.repoRoot, graphview.Selector{Kind: graphview.SelectorAuto}},
		{"feature by cwd", f.worktreeRoot, graphview.Selector{Kind: graphview.SelectorAuto}},
		{"feature by id", f.repoRoot, graphview.Selector{Kind: graphview.SelectorWorktree, CheckoutID: viewTestWorktree}},
		{"feature by path", f.repoRoot, graphview.Selector{Kind: graphview.SelectorWorktree, Path: f.worktreeRoot}},
		{"base", f.repoRoot, graphview.Selector{Kind: graphview.SelectorBase, GraphID: f.graphID}},
		{"ref", f.repoRoot, graphview.Selector{Kind: graphview.SelectorGitRef, GraphID: f.graphID, Value: "refs/heads/main"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.srv.checkBareOwnerSelection(WithSessionCWD(t.Context(), tc.cwd), tc.view, makeReq("find_files", map[string]any{}), fences)
			require.ErrorContains(t, err, string(graphview.CodeViewBuilding))
		})
	}
	other := graphview.Selector{Kind: graphview.SelectorBase, GraphID: "other-graph"}
	excluded, err := f.srv.checkBareOwnerSelection(t.Context(), other, makeReq("find_files", nil), fences)
	require.NoError(t, err)
	require.Empty(t, excluded)
	siblingCtx := WithSessionCWD(t.Context(), f.siblingRoot)
	auto := graphview.Selector{Kind: graphview.SelectorAuto}
	sibling := makeReq("search_text", map[string]any{"repo": "sibling", "query": "work"})
	excluded, err = f.srv.checkBareOwnerSelection(siblingCtx, auto, sibling, fences)
	require.NoError(t, err)
	require.Empty(t, excluded)

	unscoped := makeReq("find_usages", map[string]any{"id": "sibling/sibling.go::Sibling"})
	excluded, err = f.srv.checkBareOwnerSelection(siblingCtx, auto, unscoped, fences)
	require.NoError(t, err, "an unscoped request from another repository was refused for the pending graph")
	require.Equal(t, fences, excluded)
	scope, err := f.srv.resolveScopeForRequest(withBareOwnerExclusions(siblingCtx, excluded), unscoped, IntentReach)
	require.NoError(t, err)
	require.False(t, scope.RepoAllow["repo"], "the pending graph stayed in the request's repositories")
	require.True(t, scope.RepoAllow["sibling"])
	res := attachBareOwnerExclusionNote(withBareOwnerExclusions(siblingCtx, excluded), &mcp.CallToolResult{StructuredContent: map[string]any{}})
	require.Equal(t, []string{"repo"}, res.StructuredContent.(map[string]any)["_excluded_repositories"])
	require.Contains(t, res.Content[len(res.Content)-1].(mcp.TextContent).Text, "leaves out repo")

	named := makeReq("find_usages", map[string]any{"id": "sibling/sibling.go::Sibling", "repo": "repo"})
	_, err = f.srv.checkBareOwnerSelection(siblingCtx, auto, named, fences)
	require.ErrorContains(t, err, string(graphview.CodeViewBuilding), "a request naming only the pending graph was answered")

	fences[0].OperatorRequired = true
	fences[0].Reason = "the recorded HEAD worktree was removed"
	_, err = f.srv.checkBareOwnerSelection(t.Context(), graphview.Selector{Kind: graphview.SelectorBase, GraphID: f.graphID}, makeReq("find_files", nil), fences)
	require.ErrorContains(t, err, string(graphview.CodeCheckoutInaccessible))
	require.ErrorContains(t, err, fences[0].Reason)
}
