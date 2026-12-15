package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// Graph reads in a linked worktree while a checkout mutation holds its route
// pending. The edit has been acknowledged and its projection published, but
// the build that republishes the route is blocked in the parser.

const (
	linkedPendingPath = "repo/edit.go"
	linkedPendingID   = linkedPendingPath + "::LifecycleBlocked"
)

type blockedLinkedEdit struct {
	ctx     context.Context
	written *mcplib.CallToolResult
	pending store_sqlite.CheckoutRoute
	owner   *projectionEntry
}

// startBlockedLinkedEdit makes the routed edit New -> LifecycleBlocked from
// the worktree in the given session and returns once the edit's build is held
// in the parser with the route withdrawn.
func startBlockedLinkedEdit(t *testing.T, f *realCheckoutMutationFixture, blocker *lifecycleBlockingExtractor, session string) blockedLinkedEdit {
	t.Helper()
	ctx := WithSessionCWD(guardE2ESession(t, f.srv, session), f.worktree)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	t.Cleanup(cancel)
	written := guardE2ECall(t, f.srv, ctx, 2, "edit_file", map[string]any{
		"path": linkedPendingPath, "old_string": "func New() {}", "new_string": "func LifecycleBlocked() {}", "format": "json",
	})
	ack := lifecycleResultPayload(t, written)
	require.Equal(t, "committed", ack["disk_status"])
	require.Equal(t, "pending", ack["graph_status"])
	require.Equal(t, true, ack["readback_exact"])
	select {
	case <-blocker.entered:
	case <-ctx.Done():
		t.Fatal("the linked refresh did not enter the real post-disk parser")
	}
	pending, found, err := f.store.Catalog().GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.RoutePending, pending.State)
	require.Positive(t, pending.CommitGenerationID)
	require.Zero(t, pending.DirtyGenerationID)
	withdrawn, found := f.srv.lifecycle.WithdrawnWorkingTree(f.checkoutID)
	require.True(t, found, "the edit's Prepare must record the working tree it withdrew")
	require.Equal(t, pending, withdrawn.Route)
	require.Positive(t, withdrawn.DirtyGenerationID)
	owner := liveEntry(pendingFileProjections, filepath.Join(f.worktree, "edit.go"))
	require.NotNil(t, owner)
	require.NotNil(t, owner.layer.NodeByID(linkedPendingID), "the edit owns the new symbol")
	return blockedLinkedEdit{ctx: ctx, written: written, pending: pending, owner: owner}
}

// linkedPendingRider reads the freshness rider from a JSON body or, for a
// payload with no home for it, from the envelope.
func linkedPendingRider(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	if text, ok := singleTextContent(res); ok {
		var body map[string]any
		if json.Unmarshal([]byte(text), &body) == nil {
			if rider, _ := body["freshness"].(map[string]any); rider != nil {
				return rider
			}
		}
	}
	if rider := metaFreshness(t, res); rider != nil {
		return rider
	}
	t.Fatalf("the result carries no freshness rider: %+v", res.Content)
	return nil
}

func requireWithdrawnTreeAnswer(t *testing.T, f *realCheckoutMutationFixture, tool string, res *mcplib.CallToolResult) {
	t.Helper()
	rider := linkedPendingRider(t, res)
	require.Equal(t, "worktree:"+f.checkoutID, rider["actual_view"], "%s: %+v", tool, rider)
	require.Equal(t, true, rider["exact"], "%s: %+v", tool, rider)
	require.Empty(t, rider["fallback_reason"], "%s: %+v", tool, rider)
}

func linkedPendingEnv(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_PROJECTION", "1")
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
	selectedProjectionRegistry(t)
}

// Every read admitted to the withdrawn working tree answers the acknowledged
// edit, exactly and from the linked checkout, and binds the edited file's
// projection. A read that binds no projection keeps the labelled fallback.
func TestLinkedPendingGraphReadsServeProjection(t *testing.T) {
	linkedPendingEnv(t)
	f, blocker := newBlockedLifecycleFixture(t)
	edit := startBlockedLinkedEdit(t, f, blocker, "linked-pending-graph")
	ctx := edit.ctx

	rows := []struct {
		tool string
		args map[string]any
		// names says the payload lists the edited symbol itself. The
		// relation walks of a symbol nothing calls may list nothing.
		names bool
	}{
		{"get_file_summary", map[string]any{"path": linkedPendingPath, "format": "json"}, true},
		{"get_editing_context", map[string]any{"path": linkedPendingPath, "format": "json"}, true},
		{"get_symbol", map[string]any{"id": linkedPendingID, "format": "json"}, true},
		// debug output is a shape the source lane declines, so the graph
		// path answers this query.
		{"search_symbols", map[string]any{"query": "LifecycleBlocked", "debug": true, "format": "json"}, true},
		{"get_callers", map[string]any{"id": linkedPendingID, "format": "json"}, false},
		{"get_call_chain", map[string]any{"id": linkedPendingID, "format": "json"}, false},
	}
	// The allowlist and this table must name the same reads, so a read added
	// to the allowlist cannot skip the binding check below.
	tools := make([]string, 0, len(rows))
	for _, row := range rows {
		tools = append(tools, row.tool)
	}
	allowed := make([]string, 0, len(linkedPendingReadTools))
	for tool := range linkedPendingReadTools {
		allowed = append(allowed, tool)
	}
	require.ElementsMatch(t, allowed, tools)

	editedKey := pathkey.MutationKey(filepath.Join(f.worktree, "edit.go"))
	id := 10
	for _, row := range rows {
		before := viewmetrics.Read()
		res := guardE2ECall(t, f.srv, ctx, id, row.tool, row.args)
		after := viewmetrics.Read()
		id++
		text := viewResultText(t, res)
		requireWithdrawnTreeAnswer(t, f, row.tool, res)
		if row.names {
			require.False(t, res.IsError, "%s: %s", row.tool, text)
			require.Contains(t, text, "LifecycleBlocked", "%s did not see the acknowledged edit", row.tool)
			require.NotContains(t, text, "edit.go::New", "%s answered from the withdrawn layer's copy of the edited file", row.tool)
			require.NotContains(t, text, "edit.go::Old", "%s answered from the primary checkout", row.tool)
		}
		require.Equal(t, int64(1), servedDelta(before, after, viewmetrics.ViewWorktreePending), "%s", row.tool)
		require.Zero(t, servedDelta(before, after, viewmetrics.ViewBase), "%s", row.tool)
		require.Zero(t, fallbackDelta(before, after, graphview.CodeViewBuilding), "%s", row.tool)

		// The same read again, with request facts the test can inspect: the
		// handler must have bound the edited file's projection.
		facts := &requestProjectionFacts{entries: make(map[string]*projectionEntry)}
		bound := guardE2ECall(t, f.srv, context.WithValue(ctx, requestProjectionFactsKey{}, facts), id, row.tool, row.args)
		id++
		requireWithdrawnTreeAnswer(t, f, row.tool, bound)
		facts.mu.RLock()
		entry := facts.entries[editedKey]
		facts.mu.RUnlock()
		require.NotNil(t, entry, "%s read without binding the edited file's projection", row.tool)
	}

	// find_usages binds no projection, so the withdrawn layer would answer it
	// pre-edit. It keeps the labelled base fallback.
	before := viewmetrics.Read()
	usages := guardE2ECall(t, f.srv, ctx, id, "find_usages", map[string]any{"id": linkedPendingID, "format": "json"})
	after := viewmetrics.Read()
	id++
	rider := linkedPendingRider(t, usages)
	require.Equal(t, "worktree:"+f.checkoutID, rider["requested_view"])
	require.Equal(t, string(graphview.SelectorBase), rider["actual_view"])
	require.Equal(t, false, rider["exact"])
	require.Equal(t, graphview.CodeViewBuilding, rider["fallback_reason"])
	require.Zero(t, servedDelta(before, after, viewmetrics.ViewWorktreePending))
	require.Equal(t, int64(1), fallbackDelta(before, after, graphview.CodeViewBuilding))

	stillPending, found, err := f.store.Catalog().GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, edit.pending, stillPending, "the reads must leave the withdrawn route alone")

	blocker.unblock()
	f.awaitMutation(t, f.worktree, edit.written)
	before = viewmetrics.Read()
	published := guardE2ECall(t, f.srv, ctx, id, "get_file_summary", map[string]any{"path": linkedPendingPath, "format": "json"})
	after = viewmetrics.Read()
	requireWithdrawnTreeAnswer(t, f, "get_file_summary", published)
	require.Contains(t, viewResultText(t, published), "LifecycleBlocked")
	require.Equal(t, int64(1), servedDelta(before, after, viewmetrics.ViewWorktree))
	require.Zero(t, servedDelta(before, after, viewmetrics.ViewWorktreePending))
}

// Agents read each other's edits: a session that did not make the edit, reading
// in the same checkout incarnation, is admitted too. Its answer is the edited
// file projected from disk bytes, exact, and counted as a pending-worktree read.
func TestLinkedPendingReadAdmitsAnotherSessionsRead(t *testing.T) {
	linkedPendingEnv(t)
	f, blocker := newBlockedLifecycleFixture(t)
	edit := startBlockedLinkedEdit(t, f, blocker, "linked-pending-editor")
	reader := WithSessionCWD(guardE2ESession(t, f.srv, "linked-pending-reader"), f.worktree)
	reader, cancel := context.WithTimeout(reader, 30*time.Second)
	defer cancel()

	editedKey := pathkey.MutationKey(filepath.Join(f.worktree, "edit.go"))
	id := 10
	for _, tool := range []string{"get_file_summary", "get_editing_context"} {
		args := map[string]any{"path": linkedPendingPath, "format": "json"}
		before := viewmetrics.Read()
		facts := &requestProjectionFacts{entries: make(map[string]*projectionEntry)}
		res := guardE2ECall(t, f.srv, context.WithValue(reader, requestProjectionFactsKey{}, facts), id, tool, args)
		after := viewmetrics.Read()
		id++
		text := viewResultText(t, res)
		require.False(t, res.IsError, "%s: %s", tool, text)
		requireWithdrawnTreeAnswer(t, f, tool, res)
		require.Contains(t, text, "LifecycleBlocked", "%s from another session did not see the acknowledged edit", tool)
		require.NotContains(t, text, "edit.go::New", "%s answered from the withdrawn layer's copy of the edited file", tool)
		require.NotContains(t, text, "edit.go::Old", "%s answered from the primary checkout", tool)
		require.Equal(t, int64(1), servedDelta(before, after, viewmetrics.ViewWorktreePending), "%s", tool)
		require.Zero(t, fallbackDelta(before, after, graphview.CodeViewBuilding), "%s", tool)
		facts.mu.RLock()
		entry := facts.entries[editedKey]
		facts.mu.RUnlock()
		require.NotNil(t, entry, "%s read without binding the edited file's projection", tool)
	}

	stillPending, found, err := f.store.Catalog().GetCheckoutRoute(edit.ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, edit.pending, stillPending, "the reads must leave the withdrawn route alone")
	blocker.unblock()
	f.awaitMutation(t, f.worktree, edit.written)
}

// The withdrawn working tree carries every other uncommitted change of the
// checkout. A stack of the commit generation alone, or the primary's corpus,
// would lose the file the edit never touched.
func TestLinkedPendingReadKeepsOtherUncommittedChanges(t *testing.T) {
	linkedPendingEnv(t)
	f, blocker := newBlockedLifecycleFixtureWithSetup(t, func(_ *indexer.CheckoutLifecycle, worktree string) {
		require.NoError(t, os.WriteFile(filepath.Join(worktree, "other.go"), []byte("package repo\n\nfunc OtherDirty() {}\n"), 0o644))
	})
	edit := startBlockedLinkedEdit(t, f, blocker, "linked-pending-other")

	summary := guardE2ECall(t, f.srv, edit.ctx, 10, "get_file_summary", map[string]any{"path": "repo/other.go", "format": "json"})
	requireWithdrawnTreeAnswer(t, f, "get_file_summary", summary)
	require.False(t, summary.IsError, viewResultText(t, summary))
	require.Contains(t, viewResultText(t, summary), "OtherDirty")

	search := guardE2ECall(t, f.srv, edit.ctx, 11, "search_symbols", map[string]any{"query": "OtherDirty", "debug": true, "format": "json"})
	requireWithdrawnTreeAnswer(t, f, "search_symbols", search)
	require.False(t, search.IsError, viewResultText(t, search))
	require.Contains(t, viewResultText(t, search), "OtherDirty")

	blocker.unblock()
	f.awaitMutation(t, f.worktree, edit.written)
}

// A request admitted to the withdrawn working tree keeps that leased stack
// while the route republishes and the edit's projection retires underneath
// it. The file it then reads is projected again from disk and never served
// from the withdrawn layer, which still holds the pre-edit copy.
func TestLinkedPendingReadReprojectsAfterRetirement(t *testing.T) {
	linkedPendingEnv(t)
	f, blocker := newBlockedLifecycleFixture(t)
	edit := startBlockedLinkedEdit(t, f, blocker, "linked-pending-retire")
	abs := filepath.Join(f.worktree, "edit.go")

	// The hook runs on the request's goroutine, which may not be the test's,
	// so it records failures instead of failing the test itself.
	var (
		runs    atomic.Int32
		hookMu  sync.Mutex
		hookErr error
	)
	fail := func(err error) {
		hookMu.Lock()
		hookErr = errors.Join(hookErr, err)
		hookMu.Unlock()
	}
	withdrawnRouteViewSelected = func(_ context.Context, checkoutID string) {
		if checkoutID != f.checkoutID || runs.Add(1) != 1 {
			return
		}
		blocker.unblock()
		deadline := time.Now().Add(20 * time.Second)
		for {
			route, found, err := f.store.Catalog().GetCheckoutRoute(context.Background(), f.checkoutID)
			if err == nil && found && graphview.RouteReady(route) {
				break
			}
			if time.Now().After(deadline) {
				fail(errors.New("the edit's build never republished the route"))
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		// Give the edit's own receipt a moment to retire its projection, and
		// drop it if it has not, so the read below always finds it gone.
		retired := time.Now().Add(2 * time.Second)
		for liveEntry(pendingFileProjections, abs) == edit.owner && time.Now().Before(retired) {
			time.Sleep(10 * time.Millisecond)
		}
		pendingFileProjections.drop(edit.owner)
		if liveEntry(pendingFileProjections, abs) == edit.owner {
			fail(errors.New("the edit's projection is still live"))
		}
	}
	t.Cleanup(func() { withdrawnRouteViewSelected = nil })

	before := viewmetrics.Read()
	res := guardE2ECall(t, f.srv, edit.ctx, 10, "get_file_summary", map[string]any{"path": linkedPendingPath, "format": "json"})
	after := viewmetrics.Read()
	hookMu.Lock()
	err := hookErr
	hookMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, int32(1), runs.Load(), "the read was not admitted to the withdrawn working tree")
	require.Equal(t, int64(1), servedDelta(before, after, viewmetrics.ViewWorktreePending))

	text := viewResultText(t, res)
	require.False(t, res.IsError, text)
	require.Contains(t, text, "LifecycleBlocked", "the retired file was not projected again from disk")
	require.NotContains(t, text, "edit.go::New", "the retired file was read from the withdrawn layer")

	f.awaitMutation(t, f.worktree, edit.written)
}

func TestLinkedPendingGraphReadRequiresProjectionBindingForExactness(t *testing.T) {
	linkedPendingEnv(t)
	f, blocker := newBlockedLifecycleFixture(t)
	edit := startBlockedLinkedEdit(t, f, blocker, "linked-pending-writer")
	answer := probeWorktreeSymbols(t, f, f.worktree, nil, "repo/edit.go::New", linkedPendingID)
	require.Equal(t, "worktree:"+f.checkoutID, answer.rider["actual_view"])
	require.True(t, answer.old, "the probe reads the withdrawn graph directly")
	require.False(t, answer.current)
	require.Equal(t, false, answer.rider["exact"])
	require.Equal(t, "pending", answer.rider["graph_freshness"])

	reader := WithSessionCWD(guardE2ESession(t, f.srv, "linked-pending-reader"), f.worktree)
	projected := guardE2ECall(t, f.srv, reader, 10, "search_symbols", map[string]any{
		"query": "LifecycleBlocked", "debug": true, "format": "json",
	})
	requireWithdrawnTreeAnswer(t, f, "search_symbols", projected)
	require.False(t, projected.IsError, viewResultText(t, projected))
	require.Contains(t, viewResultText(t, projected), linkedPendingID)
	require.Equal(t, true, resultFreshness(t, projected)["exact"])

	strict := guardE2ECall(t, f.srv, reader, 11, "search_symbols", map[string]any{
		"query": "LifecycleBlocked", "debug": true, "format": "json", "require_exact": true,
	})
	require.True(t, strict.IsError)
	require.Contains(t, viewResultText(t, strict), graphview.CodeViewBuilding)

	blocker.unblock()
	f.awaitMutation(t, f.worktree, edit.written)
}

func TestLinkedPendingSearchReportsPendingWhenProjectionRetiresBeforeBinding(t *testing.T) {
	linkedPendingEnv(t)
	f, blocker := newBlockedLifecycleFixture(t)
	edit := startBlockedLinkedEdit(t, f, blocker, "linked-pending-writer")
	var selected atomic.Bool
	var retired atomic.Bool
	withdrawnRouteViewSelected = func(ctx context.Context, checkoutID string) {
		if checkoutID != f.checkoutID || selected.Swap(true) {
			return
		}
		blocker.unblock()
		deadline := time.Now().Add(10 * time.Second)
		for ctx.Err() == nil && time.Now().Before(deadline) {
			route, found, err := f.store.Catalog().GetCheckoutRoute(ctx, checkoutID)
			if err == nil && found && graphview.RouteReady(route) {
				pendingFileProjections.drop(edit.owner)
				retired.Store(true)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Cleanup(func() { withdrawnRouteViewSelected = nil })

	reader := WithSessionCWD(guardE2ESession(t, f.srv, "linked-pending-search-reader"), f.worktree)
	res := guardE2ECall(t, f.srv, reader, 10, "search_symbols", map[string]any{
		"query": "New", "debug": true, "format": "json",
	})
	require.True(t, retired.Load(), "the registered search must hold the withdrawn route through retirement")
	require.False(t, res.IsError, viewResultText(t, res))
	rider := linkedPendingRider(t, res)
	require.Equal(t, "worktree:"+f.checkoutID, rider["actual_view"])
	require.Equal(t, false, rider["exact"], "the withdrawn search no longer has the acknowledged projection")
	require.Equal(t, "pending", rider["graph_freshness"])
	require.Equal(t, "pending", resultFreshness(t, res)["graph_freshness"],
		"the registered JSON read must keep its pending state in the body")
	f.awaitMutation(t, f.worktree, edit.written)
}
