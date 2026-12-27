//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// The first request after a restart gets a view selected before the worktree's
// coordinator has looked at the files. When a text search of this request
// waits for that look, the answer is read through a view selected after it and
// labelled with that one.

const firstLookMarker = "zephyrFoundByTheFirstLook"

// changedWhileStopped restarts the daemon of a worktree that got a new file in
// the meantime. Nothing has looked at the worktree since.
func changedWhileStopped(t *testing.T, commit bool) *worktreeSearchStack {
	t.Helper()
	stack := newWorktreeSearchStack(t).restartDormant(t)
	// Long, so a slow machine does not decide the test.
	stack.lifecycle.SetSearchActivationWait(30 * time.Second)
	stack.srv.sourceLiteralRecallBudgetOverride = 30 * time.Second
	refWriteFiles(t, stack.worktree, map[string]string{
		"later.go": "package repo\n\nfunc Later() string {\n\treturn \"" + firstLookMarker + "\"\n}\n",
	})
	if commit {
		refGit(t, stack.worktree, "add", "later.go")
		refGit(t, stack.worktree, "commit", "-m", "later")
	}
	return stack
}

func TestFirstTextSearchIsAnsweredThroughTheViewItWaitedFor(t *testing.T) {
	for _, tc := range []struct {
		name           string
		commit, editor bool
		args           map[string]any
	}{
		{name: "a commit", commit: true, args: map[string]any{"query": firstLookMarker}},
		{name: "a file that is only saved", args: map[string]any{"query": firstLookMarker}},
		{name: "a regular expression", args: map[string]any{"query": `zephyrFound[A-Z]\w+`, "regexp": true}},
		// The unsaved text of an editor lies over the view.
		{name: "an open editor", commit: true, editor: true, args: map[string]any{"query": firstLookMarker}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := changedWhileStopped(t, tc.commit)
			if tc.editor {
				unsaved := daemon.NewOverlayManager(time.Minute)
				if err := unsaved.RegisterWithID(wtSearchSession, "main-ws"); err != nil {
					t.Fatalf("register the editor: %v", err)
				}
				if err := unsaved.Push(wtSearchSession, daemon.OverlayFile{
					Path:    filepath.Join(stack.worktree, "keep.go"),
					Content: "package repo\n\nfunc Keeper() { println() }\n",
				}, nil); err != nil {
					t.Fatalf("push the unsaved text: %v", err)
				}
				stack.srv.SetOverlayManager(unsaved)
			}

			res := stack.callFrom(t, stack.worktree, "search_text", tc.args, stack.srv.handleSearchText)
			if paths := searchTextMatchPaths(t, res); len(paths) != 1 || paths[0] != "repo/later.go" {
				t.Fatalf("the first search answered %v, want repo/later.go", paths)
			}
			if text := viewResultText(t, res); !strings.Contains(text, "repo/later.go::Later") {
				t.Errorf("the line is not attributed to its function: %s", text)
			}
			if label := resultFreshness(t, res); label["exact"] != true || label["fallback_reason"] != nil {
				t.Errorf("the answer is labelled %v, want the view it was read through", label)
			}
		})
	}
}

// search_symbols runs a text search when no symbol has the name. The view it
// waited for can have the symbol, or the line with the name.
func TestFirstSymbolSearchIsAnsweredThroughTheViewItWaitedFor(t *testing.T) {
	t.Run("a name in the text", func(t *testing.T) {
		stack := changedWhileStopped(t, true)
		answer := stack.searchSymbols(t, stack.worktree, firstLookMarker)
		if answer.ContentMatches == nil || len(answer.ContentMatches.Matches) != 1 ||
			answer.ContentMatches.Matches[0].Path != "repo/later.go" {
			t.Fatalf("the first search answered %+v, want the line in repo/later.go", answer)
		}
	})
	t.Run("a symbol", func(t *testing.T) {
		stack := changedWhileStopped(t, true)
		answer := stack.searchSymbols(t, stack.worktree, "Later")
		for _, symbol := range answer.Results {
			if symbol.Name == "Later" {
				return
			}
		}
		t.Fatalf("the first search answered %+v, want the function Later", answer)
	})
}

// explore looks for the quoted words of a task in the text.
func TestFirstExploreIsAnsweredThroughTheViewItWaitedFor(t *testing.T) {
	stack := changedWhileStopped(t, true)
	res := stack.callFrom(t, stack.worktree, "explore",
		map[string]any{"task": `which function returns "` + firstLookMarker + `"`}, stack.srv.handleExplore)
	if text := viewResultText(t, res); !strings.Contains(text, "later.go") {
		t.Fatalf("the first explore does not name later.go: %s", text)
	}
}

// The worktree can change again before the second view is selected. Nothing
// else answers for it then.
func TestSearchIsRefusedWhenItsViewCannotBeSelectedAgain(t *testing.T) {
	stack := newWorktreeSearchStack(t).restartDormant(t)
	catalog := stack.store.Catalog()
	route, found, err := catalog.GetCheckoutRoute(context.Background(), stack.checkoutID)
	if err != nil || !found {
		t.Fatalf("read the worktree route: found=%v err=%v", found, err)
	}
	if err := catalog.FlipCheckoutRouteSlot(context.Background(), store_sqlite.FlipCheckoutRouteSlotRequest{
		CheckoutID:         stack.checkoutID,
		Slot:               store_sqlite.RouteSlotDirty,
		State:              store_sqlite.RoutePending,
		ExpectedRouteEpoch: route.RouteEpoch,
	}); err != nil {
		t.Fatalf("withdraw the working tree: %v", err)
	}

	before := &requestView{
		requestedSelector: graphview.Selector{Kind: graphview.SelectorAuto},
		rider:             coherenceRider(stack.checkoutID),
	}
	before.olderThanTextLook.Store(true)
	ctx := WithSessionCWD(WithSessionID(context.Background(), wtSearchSession), stack.worktree)
	res, again, err := stack.srv.searchAgainAfterFirstLook(withRequestView(ctx, before), newSearchTextRequest("Keeper"),
		func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			t.Error("the search ran through a view that is not the worktree's")
			return mcplib.NewToolResultText("{}"), nil
		})
	if err != nil || !again {
		t.Fatalf("again=%v err=%v, want a refusal", again, err)
	}
	assertToolError(t, res, graphview.CodeViewBuilding)
}

// A request can hand its answer to another view more than once.
func TestTheLastViewOfARequestLabelsItsAnswer(t *testing.T) {
	stack := newViewStack(t)
	res, err := stack.callWithView(t, stack.repoRoot, "search_text", worktreeViewArgs(),
		func(ctx context.Context) (*mcplib.CallToolResult, error) {
			second := &requestView{rider: coherenceRider("second")}
			second.sourceFallback = &requestView{rider: coherenceRider("last")}
			requestViewFromContext(ctx).sourceFallback = second
			return mcplib.NewToolResultText("{}"), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if got := resultFreshness(t, res)["checkout_id"]; got != "last" {
		t.Fatalf("the answer is labelled with the checkout %v, want the last one", got)
	}
}
