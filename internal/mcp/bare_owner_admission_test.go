package mcp

import (
	"testing"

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
			err := f.srv.checkBareOwnerSelection(WithSessionCWD(t.Context(), tc.cwd), tc.view, makeReq("find_files", map[string]any{}), fences)
			require.ErrorContains(t, err, string(graphview.CodeViewBuilding))
		})
	}
	other := graphview.Selector{Kind: graphview.SelectorBase, GraphID: "other-graph"}
	require.NoError(t, f.srv.checkBareOwnerSelection(t.Context(), other, makeReq("find_files", nil), fences))
	sibling := makeReq("search_text", map[string]any{"repo": "sibling", "query": "work"})
	require.NoError(t, f.srv.checkBareOwnerSelection(WithSessionCWD(t.Context(), f.siblingRoot), graphview.Selector{Kind: graphview.SelectorAuto}, sibling, fences))
	fences[0].OperatorRequired = true
	fences[0].Reason = "the recorded HEAD worktree was removed"
	err := f.srv.checkBareOwnerSelection(t.Context(), graphview.Selector{Kind: graphview.SelectorBase, GraphID: f.graphID}, makeReq("find_files", nil), fences)
	require.ErrorContains(t, err, string(graphview.CodeCheckoutInaccessible))
	require.ErrorContains(t, err, fences[0].Reason)
}
