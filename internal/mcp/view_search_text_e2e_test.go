//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reach"
)

// The end-to-end worktree fixture: a real git family whose primary checkout is
// the indexed corpus and whose linked worktree the daemon serves automatically.
//
// Nothing between the request and the bytes is stubbed. The checkout is
// registered through the lifecycle, so its coordinator is the one production
// starts, the generations are the production builder's, and the searcher the
// search reaches is the one that coordinator owns.

// newDormantWorktreeSearchStack leaves the worktree as the startup inventory
// does: registered and automatic, with no coordinator and no route.
func newDormantWorktreeSearchStack(t *testing.T) *worktreeSearchStack {
	t.Helper()
	stack := buildWorktreeSearchStack(t, "workspace: main-ws\n")
	ctx := context.Background()
	deadline := time.Now().Add(60 * time.Second)
	for {
		checkout, found, err := graphview.CheckoutForPath(ctx, stack.store.Catalog(), stack.srv.viewFamilies(ctx), stack.worktree)
		if err != nil {
			t.Fatalf("bind the worktree to a checkout: %v", err)
		}
		if found && graphview.ServesAutomaticView(checkout) {
			stack.checkoutID, stack.familyID = checkout.CheckoutID, checkout.FamilyID
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worktree at %s was never registered", stack.worktree)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if live := stack.lifecycle.LiveCoordinators(stack.familyID); live != 0 {
		t.Fatalf("the fixture worktree is not dormant: %d live coordinators", live)
	}
	return stack
}

// TestSearchTextRoutedViewSearchesTheCheckoutWorkingCopy is the end-to-end
// claim: a request routed to a worktree searches that worktree's bytes in both
// directions — it finds what only the worktree holds, and it misses what only
// the canonical checkout still holds.
func TestSearchTextRoutedViewSearchesTheCheckoutWorkingCopy(t *testing.T) {
	stack := newWorktreeSearchStack(t)

	previous := stack.dirtyGeneration(t)
	refWriteFiles(t, stack.worktree, map[string]string{
		"keep.go": "package repo\n\nfunc Keeper() {\n\t// zephyr-worktree-marker\n}\n",
	})
	if err := os.Remove(filepath.Join(stack.worktree, "gone.go")); err != nil {
		t.Fatalf("remove gone.go from the worktree: %v", err)
	}
	stack.awaitDirtyGenerationAfter(t, previous)

	if got := stack.search(t, stack.worktree, "zephyr-worktree-marker"); len(got) != 1 || got[0] != "repo/keep.go" {
		t.Errorf("the worktree's own edit answered %v, want repo/keep.go", got)
	}
	if got := stack.search(t, stack.primary, "zephyr-worktree-marker"); len(got) != 0 {
		t.Errorf("the canonical checkout holds the marker, so the hit above proves nothing: %v", got)
	}

	if got := stack.search(t, stack.worktree, "func Gone"); len(got) != 0 {
		t.Errorf("a file deleted in the worktree still answered: %v", got)
	}
	if got := stack.search(t, stack.primary, "func Gone"); len(got) != 1 || got[0] != "repo/gone.go" {
		t.Errorf("the canonical checkout answered %v for the deleted file, want repo/gone.go", got)
	}
}

// Before a dedicated base is published, an unchanged worktree file has no
// graph node if the main checkout has lost it. An excluded file has none either.
func TestSearchTextInWorktreeBeforeBasePublication(t *testing.T) {
	stack := buildWorktreeSearchStack(t, "workspace: main-ws\nindex:\n  exclude: [gone.go]\n")
	kept := filepath.Join(stack.primary, "keep.go")
	require.NoError(t, os.Remove(kept))
	stack.srv.multiIndexer.GetIndexer(refTestPrefix).EvictFile(kept)
	stack.checkoutID = stack.awaitRoutedCheckout(t)

	require.Nil(t, stack.store.GetNode("repo/keep.go"))
	require.Nil(t, stack.store.GetNode("repo/gone.go"))
	require.Empty(t, stack.search(t, stack.primary, "func "))
	require.Equal(t, []string{"repo/keep.go"}, stack.search(t, stack.worktree, "func "))
	res := stack.callFrom(t, stack.worktree, "search_text", map[string]any{
		"repo": refTestPrefix, "query": "func (Keeper|Gone)", "regexp": true,
	}, stack.srv.handleSearchText)
	requireOnlyTextMatch(t, res, "repo/keep.go")
	require.NotContains(t, viewResultText(t, res), `"symbol_id"`)
}

func TestSearchTextInWorktreeAfterPrimaryRename(t *testing.T) {
	stack := buildWorktreeSearchStack(t, "{}\n")
	kept, moved := filepath.Join(stack.primary, "keep.go"), filepath.Join(stack.primary, "moved.go")
	require.NoError(t, os.Rename(kept, moved))
	// Recover two paths in one answer, not just the first graph miss.
	require.NoError(t, os.Remove(filepath.Join(stack.primary, "gone.go")))
	_, err := stack.srv.multiIndexer.IncrementalReindexRepo(refTestPrefix, nil)
	require.NoError(t, err)
	sibling := writeViewRepo(t, filepath.Join(t.TempDir(), "sibling"), refTestPrefix, map[string]string{
		"other.go": "package sibling\n\nfunc Other() {}\n",
	})
	// Only an operator entry can put the sibling in the primary's workspace.
	_, err = stack.lifecycle.Register(t.Context(), config.RepoEntry{
		Path: sibling, Name: "sibling", Workspace: refTestPrefix,
	}, store_sqlite.IntentSourceCLITrack)
	require.NoError(t, err)
	stack.checkoutID = stack.awaitRoutedCheckout(t)

	require.Equal(t, []string{"repo/moved.go"}, stack.search(t, stack.primary, "func "))
	require.Equal(t, []string{"repo/gone.go", "repo/keep.go"}, stack.search(t, stack.worktree, "func "))
	res := stack.callFrom(t, stack.worktree, "search_text", map[string]any{
		"repo": "sibling", "query": "func Keeper",
	}, stack.srv.handleSearchText)
	require.Empty(t, searchTextMatchPaths(t, res))
}

// TestSourceReadActivatesDormantWorktree: a worktree that only ever receives
// source-lane reads must still be selected, or every identifier search keeps
// scanning its files instead of reaching the routed graph.
func TestSourceReadActivatesDormantWorktree(t *testing.T) {
	stack := newDormantWorktreeSearchStack(t)
	ctx := context.Background()

	if rider := stack.searchSymbolsRider(t, "Keeper"); rider["capability_scope"] != "declarations" {
		t.Fatalf("the dormant worktree's identifier search was not served by source declarations: %v", rider)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		route, found, err := stack.store.Catalog().GetCheckoutRoute(ctx, stack.checkoutID)
		if err != nil {
			t.Fatalf("read the worktree route: %v", err)
		}
		if found && route.State == store_sqlite.RouteActive && route.DirtyGenerationID != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a source-lane read never activated the dormant worktree (route found=%v state=%q coordinators=%d)",
				found, route.State, stack.lifecycle.LiveCoordinators(stack.familyID))
		}
		time.Sleep(50 * time.Millisecond)
	}
	rider := stack.searchSymbolsRider(t, "Keeper")
	if _, ok := rider["capability_scope"]; ok {
		t.Fatalf("the routed worktree's identifier search stayed on the source lane: %v", rider)
	}
	if rider["exact"] != true {
		t.Fatalf("the routed worktree's identifier search was not an exact graph answer: %v", rider)
	}
}

// TestSourceReadDoesNotActivateOutOfScopeOrRetiredCheckout: a request the
// source lane does not prove, or a retired route, never wakes a coordinator.
func TestSourceReadDoesNotActivateOutOfScopeOrRetiredCheckout(t *testing.T) {
	resolve := func(stack *worktreeSearchStack, args map[string]any) (*requestView, error) {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "search_symbols"
		req.Params.Arguments = args
		ctx := WithSessionCWD(WithSessionID(context.Background(), wtSearchSession), stack.worktree)
		return stack.srv.resolveSourceRequestView(ctx, graphview.Selector{Kind: graphview.SelectorAuto}, &req, "search_symbols", requestFreshness{}, capabilityRequest{})
	}
	// Activation installs its coordinator promptly; a quiet window this long
	// would observe one.
	assertDormant := func(t *testing.T, stack *worktreeSearchStack) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if live := stack.lifecycle.LiveCoordinators(stack.familyID); live != 0 {
				t.Fatalf("the checkout was activated: %d live coordinators", live)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	t.Run("out_of_scope", func(t *testing.T) {
		stack := newDormantWorktreeSearchStack(t)
		// Refused or declined, the source lane proves nothing for this domain.
		if view, _ := resolve(stack, map[string]any{"query": "Keeper", "repo": "elsewhere"}); view != nil {
			t.Fatalf("an uncontained repository domain was served by the source lane")
		}
		assertDormant(t, stack)
	})
	t.Run("retired", func(t *testing.T) {
		stack := newDormantWorktreeSearchStack(t)
		ctx := context.Background()
		graphs, err := stack.store.Catalog().ListDedicatedGraphs(ctx, stack.familyID)
		if err != nil || len(graphs) == 0 {
			t.Fatalf("list the family graphs: %d %v", len(graphs), err)
		}
		if err := stack.store.Catalog().UpsertCheckoutRoute(ctx, store_sqlite.CheckoutRoute{
			CheckoutID: stack.checkoutID, GraphID: graphs[0].GraphID, State: store_sqlite.RouteRetired,
		}); err != nil {
			t.Fatalf("retire the route: %v", err)
		}
		if view, err := resolve(stack, map[string]any{"query": "Keeper"}); err != nil || view == nil || view.sourceScope != "declarations" {
			t.Fatalf("the retired route's identifier search was not served by source declarations: %v", err)
		}
		assertDormant(t, stack)
	})
}

// A linked worktree reads its unchanged files from the indexed repository, so
// relations an edit there still owes are missing from the worktree's impact.
func TestWorktreeImpactReportsParkedRelationsOfItsBase(t *testing.T) {
	stack := newWorktreeSearchStack(t)
	previous := stack.dirtyGeneration(t)
	refWriteFiles(t, stack.worktree, map[string]string{"user.go": "package repo\n\nfunc User() { Keeper() }\n"})
	stack.awaitDirtyGenerationAfter(t, previous)
	impact := func(extra map[string]any) (bool, string) {
		args := map[string]any{"ids": "repo/keep.go::Keeper", "format": "json"}
		for key, value := range extra {
			args[key] = value
		}
		res, text := invokeTool(t, stack.srv, WithSessionCWD(WithSessionID(t.Context(), "worktree"), stack.worktree), "explain_change_impact", args)
		return res.IsError, text
	}
	refused, text := impact(nil)
	require.False(t, refused, text)
	require.Contains(t, text, "repo/user.go::User", "the answer reads the worktree")
	require.Contains(t, text, `"complete":true`)

	reach.ParkRepoTopology(stack.store, refTestPrefix)
	defer reach.UnparkRepoTopology(stack.store, refTestPrefix)
	refused, text = impact(nil)
	require.False(t, refused, text)
	require.Contains(t, text, `"pending":true`)
	require.Contains(t, text, `"complete":false`)
	refused, text = impact(map[string]any{"require_fresh": true, "wait_deadline": time.Now().Add(200 * time.Millisecond).UTC().Format(time.RFC3339Nano)})
	require.True(t, refused, text)
}
