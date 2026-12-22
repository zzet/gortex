//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

func TestNewWorktreeSearchDiscoversCheckoutWithoutTracking(t *testing.T) {
	for _, name := range []string{"direct_handler", "daemon_scope_handshake"} {
		t.Run(name, func(t *testing.T) {
			testNewWorktreeAgentLifecycle(t, name == "daemon_scope_handshake")
		})
	}
}

func testNewWorktreeAgentLifecycle(t *testing.T, handshake bool) {
	t.Helper()
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	f := newRealCheckoutMutationFixture(t)
	// Add AFTER registration/startup, not as another entry in the initial Git
	// topology. The first agent request must discover this automatic checkout.
	root := filepath.Join(filepath.Dir(f.primary), "newly-added")
	checkoutMutationGit(t, f.primary, "worktree", "add", "-b", "newly-added", root)
	require.NoError(t, os.WriteFile(filepath.Join(root, "added.go"), []byte("package repo\n\nfunc NewlyDiscovered() {}\n"), 0o644))
	started := time.Now()
	deadline := started.Add(2 * time.Second)
	if handshake {
		// The daemon checks this before dispatching tools/call with the CWD.
		ctx := WithSessionCWD(WithSessionID(context.Background(), "real-checkout-lifecycle"), root)
		awaitCheckoutAdmission(t, f.srv, ctx, root, deadline)
	}
	var first *mcplib.CallToolResult
	for {
		callStarted := time.Now()
		first = f.facade(t, root, "search", map[string]any{
			"operation": "symbols", "query": "Old", "options": map[string]any{"limit": 10},
		})
		require.Less(t, time.Since(callStarted), 2*time.Second, "each cold search must remain responsive")
		if !first.IsError {
			break
		}
		assertToolError(t, first, graphview.CodeViewBuilding)
		require.True(t, time.Now().Before(deadline), "cold discovery never completed: %+v", first.Content)
		time.Sleep(10 * time.Millisecond)
	}
	require.False(t, first.IsError, "%+v", first.Content)
	require.Less(t, time.Since(started), 2*time.Second, "cold search must not wait for indexing")
	freshness := resultFreshness(t, first)
	require.Contains(t, freshness, "exact", "a cold fallback must identify whether it served the checkout: %+v", first.Content)
	require.NotEmpty(t, lifecycleResultPayload(t, first)["results"], "the unchanged Old symbol must be available from the checkout or labeled base fallback")

	var last *mcplib.CallToolResult
	require.Eventually(t, func() bool {
		last = f.facade(t, root, "search", map[string]any{
			"operation": "symbols", "query": "NewlyDiscovered", "require_exact": true,
			"options": map[string]any{"limit": 10},
		})
		if last.IsError {
			return false
		}
		for _, content := range last.Content {
			if text, ok := content.(mcplib.TextContent); ok && strings.Contains(text.Text, "NewlyDiscovered") {
				return true
			}
		}
		return false
	}, 20*time.Second, 20*time.Millisecond, "new worktree never became exactly searchable")
	require.Equal(t, true, resultFreshness(t, last)["exact"])
	written := f.facade(t, root, "edit", map[string]any{
		"operation": "file", "target": map[string]any{"file": "repo/added.go"},
		"match": "func NewlyDiscovered() {}", "replacement": "func NewlyEdited() {}",
	})
	f.awaitMutationInRoot(t, root, root, written)
	read := f.facade(t, root, "read", map[string]any{
		"operation": "source", "target": map[string]any{"symbol": "repo/added.go::NewlyEdited"},
		"require_exact": true,
	})
	require.False(t, read.IsError, "%+v", read.Content)
	require.Equal(t, true, resultFreshness(t, read)["exact"])
	_, err := os.Stat(filepath.Join(f.primary, "added.go"))
	require.True(t, os.IsNotExist(err), "new checkout source must not be copied into the primary")
}

func TestLinkedPostAckSymbolSourceWhileRouteWithdrawn(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_PROJECTION", "1")
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
	selectedProjectionRegistry(t)
	f, blocker := newBlockedLifecycleFixture(t)
	const (
		path      = "repo/edit.go"
		id        = path + "::LifecycleBlocked"
		newSource = "func LifecycleBlocked() {}"
		oldSource = "func New() {}"
	)
	catalog := f.store.Catalog()
	ready, found, err := catalog.GetCheckoutRoute(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found && graphview.RouteReady(ready))
	checkout, found, err := catalog.GetCheckout(t.Context(), f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.NotEmpty(t, checkout.Incarnation)

	primaryPath := filepath.Join(f.primary, "edit.go")
	primaryBefore, err := os.ReadFile(primaryPath)
	require.NoError(t, err)
	ctx := WithSessionCWD(guardE2ESession(t, f.srv, "linked-post-ack-source"), f.worktree)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// The ordinary routed edit (without byte-only guards) withdraws the
	// positive dirty slot in CheckoutMutation.Prepare before changing disk.
	written := guardE2ECall(t, f.srv, ctx, 2, "edit_file", map[string]any{
		"path": path, "old_string": oldSource, "new_string": newSource, "format": "json",
	})
	ack := lifecycleResultPayload(t, written)
	require.Equal(t, "applied", ack["status"])
	require.Equal(t, "committed", ack["disk_status"])
	require.Equal(t, "pending", ack["graph_status"])
	require.Equal(t, true, ack["reindex_pending"])
	receipt, ok := ack["mutation_receipt"].(string)
	require.True(t, ok)
	require.NotEmpty(t, receipt)
	fileView, ok := ack["file_view"].(map[string]any)
	require.True(t, ok, "the ACK must carry the actual one-file projection")
	require.Equal(t, "projected", fileView["state"])
	require.Equal(t, true, ack["readback_exact"])

	select {
	case <-blocker.entered:
	case <-ctx.Done():
		t.Fatal("the linked refresh did not enter the real post-disk parser")
	}
	pending, found, err := catalog.GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.RoutePending, pending.State)
	require.Equal(t, ready.GraphID, pending.GraphID)
	require.Equal(t, ready.CommitGenerationID, pending.CommitGenerationID)
	require.Zero(t, pending.DirtyGenerationID)
	require.Equal(t, ready.RouteEpoch+1, pending.RouteEpoch)

	owner := liveEntry(pendingFileProjections, filepath.Join(f.worktree, "edit.go"))
	require.NotNil(t, owner)
	require.NotNil(t, owner.layer.NodeByID(id), "the linked edit owns the new symbol at the first look")
	record, found := f.srv.mutationCommits.byReceipt(receipt)
	require.True(t, found)
	commit := record.snapshot()
	require.Equal(t, f.checkoutID, commit.CheckoutID)
	require.Equal(t, checkout.Incarnation, commit.CheckoutIncarnation)
	require.True(t, f.srv.mutationCommits.publishedProjection(owner))
	require.Positive(t, owner.commitSeq)
	require.Equal(t, commit.CommitSeq, owner.commitSeq)
	require.Equal(t, float64(owner.commitSeq), ack["commit_seq"])
	require.NotEmpty(t, owner.contentSHA256)
	require.Equal(t, owner.contentSHA256, ack["content_sha256"])

	sourceArgs := map[string]any{"id": id, "context_lines": 0, "format": "json"}
	first := guardE2ECall(t, f.srv, ctx, 3, "get_symbol_source", sourceArgs)
	if first.IsError {
		rider := metaFreshness(t, first)
		require.Contains(t, viewResultText(t, first), "symbol not found: "+id)
		require.Equal(t, "worktree:"+f.checkoutID, rider["requested_view"])
		require.Equal(t, string(graphview.SelectorBase), rider["actual_view"])
		require.Equal(t, false, rider["exact"])
		require.Equal(t, graphview.CodeViewBuilding, rider["fallback_reason"])
		t.Errorf("the first symbol read fell back to base despite the live committed projection for %s", id)
	} else {
		body := extractTextResult(t, first)
		require.Equal(t, id, body["id"])
		source, ok := body["source"].(string)
		require.True(t, ok)
		require.Equal(t, newSource, strings.TrimSpace(source))
		rider := resultFreshness(t, first)
		if rider == nil {
			rider = metaFreshness(t, first)
		}
		require.Equal(t, f.checkoutID, rider["checkout_id"])
		require.Equal(t, "file", rider["freshness_scope"])
		require.Equal(t, "pending", rider["graph_freshness"])
	}
	stillPending, found, err := catalog.GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, pending, stillPending, "the route must stay withdrawn across the first lookup")
	disk := guardE2ECall(t, f.srv, ctx, 4, "read_file", map[string]any{"path": path, "format": "json"})
	require.False(t, disk.IsError, viewResultText(t, disk))
	require.Contains(t, viewResultText(t, disk), newSource)
	primaryAfter, err := os.ReadFile(primaryPath)
	require.NoError(t, err)
	require.Equal(t, primaryBefore, primaryAfter)

	blocker.unblock()
	f.awaitMutation(t, f.worktree, written)
	published := guardE2ECall(t, f.srv, ctx, 5, "get_symbol_source", sourceArgs)
	body := extractTextResult(t, published)
	require.Equal(t, id, body["id"])
	source, ok := body["source"].(string)
	require.True(t, ok)
	require.Equal(t, newSource, strings.TrimSpace(source))
	rider := resultFreshness(t, published)
	require.Equal(t, true, rider["exact"])
	require.Equal(t, "worktree:"+f.checkoutID, rider["actual_view"])
}

func TestLinkedPendingSymbolSourceRequiresCommittedOwner(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_PROJECTION", "1")
	t.Setenv("GORTEX_QUERY_LOG_DISABLE", "1")
	selectedProjectionRegistry(t)
	f, blocker := newBlockedLifecycleFixture(t)
	const path = "repo/edit.go"
	const id = path + "::LifecycleBlocked"
	ctx := WithSessionCWD(guardE2ESession(t, f.srv, "linked-owner"), f.worktree)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	written := guardE2ECall(t, f.srv, ctx, 2, "edit_file", map[string]any{
		"path": path, "old_string": "func New() {}", "new_string": "func LifecycleBlocked() {}", "format": "json",
	})
	ack := lifecycleResultPayload(t, written)
	require.Equal(t, "committed", ack["disk_status"])
	require.Equal(t, true, ack["readback_exact"])
	select {
	case <-blocker.entered:
	case <-ctx.Done():
		t.Fatal("the linked refresh did not enter the real post-disk parser")
	}
	catalog := f.store.Catalog()
	pending, found, err := catalog.GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, store_sqlite.RoutePending, pending.State)
	require.Zero(t, pending.DirtyGenerationID)
	owner := liveEntry(pendingFileProjections, filepath.Join(f.worktree, "edit.go"))
	require.NotNil(t, owner)
	require.NotNil(t, owner.layer.NodeByID(id))

	args := map[string]any{"id": id, "context_lines": 0, "format": "json"}
	assertFallback := func(res *mcplib.CallToolResult) {
		t.Helper()
		require.True(t, res.IsError, "%+v", res.Content)
		require.Contains(t, viewResultText(t, res), "symbol not found: "+id)
		rider := metaFreshness(t, res)
		require.Equal(t, "worktree:"+f.checkoutID, rider["requested_view"])
		require.Equal(t, string(graphview.SelectorBase), rider["actual_view"])
		require.Equal(t, false, rider["exact"])
		require.Equal(t, graphview.CodeViewBuilding, rider["fallback_reason"])
	}
	// A graph read is admitted to the withdrawn working tree for any session
	// in the checkout while a committed edit's projection is live there, so
	// the other reader's summary is exact; its symbol source keeps the fast
	// path's owner rule and the labelled fallback.
	summaryArgs := map[string]any{"path": path, "format": "json"}
	assertSummaryFallback := func(res *mcplib.CallToolResult) {
		t.Helper()
		rider := linkedPendingRider(t, res)
		require.Equal(t, "worktree:"+f.checkoutID, rider["requested_view"])
		require.Equal(t, string(graphview.SelectorBase), rider["actual_view"])
		require.Equal(t, false, rider["exact"])
		require.Equal(t, graphview.CodeViewBuilding, rider["fallback_reason"])
		require.NotContains(t, viewResultText(t, res), "LifecycleBlocked")
	}
	other := WithSessionCWD(guardE2ESession(t, f.srv, "linked-other-reader"), f.worktree)
	other, cancelOther := context.WithTimeout(other, 30*time.Second)
	defer cancelOther()
	assertFallback(guardE2ECall(t, f.srv, other, 3, "get_symbol_source", args))
	admitted := guardE2ECall(t, f.srv, other, 5, "get_file_summary", summaryArgs)
	requireWithdrawnTreeAnswer(t, f, "get_file_summary", admitted)
	require.Contains(t, viewResultText(t, admitted), "LifecycleBlocked")

	// With no committed edit's projection live in the checkout, every
	// session, the editor included, keeps the labelled fallback.
	edited := filepath.Join(f.worktree, "edit.go")
	for entry := liveEntry(pendingFileProjections, edited); entry != nil; entry = liveEntry(pendingFileProjections, edited) {
		pendingFileProjections.drop(entry)
	}
	assertFallback(guardE2ECall(t, f.srv, ctx, 4, "get_symbol_source", args))
	assertSummaryFallback(guardE2ECall(t, f.srv, ctx, 6, "get_file_summary", summaryArgs))
	assertSummaryFallback(guardE2ECall(t, f.srv, other, 7, "get_file_summary", summaryArgs))
	stillPending, found, err := catalog.GetCheckoutRoute(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, pending, stillPending)

	blocker.unblock()
	f.awaitMutation(t, f.worktree, written)
}

func TestWorktreeAgentLifecycleSlowRefreshRemainsRecoverable(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "facade-v1")
	f, blocker := newBlockedLifecycleFixture(t)
	primaryBefore, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
	require.NoError(t, err)
	view := map[string]any{"kind": "worktree", "path": f.worktree}
	started := time.Now()
	written := f.facade(t, f.primary, "edit", map[string]any{
		"operation": "file", "target": map[string]any{"file": "repo/edit.go"},
		"match": "func New() {}", "replacement": "func LifecycleBlocked() {}", "view": view,
	})
	require.Less(t, time.Since(started), time.Second, "disk commit must not wait for the blocked indexer")
	payload := lifecycleResultPayload(t, written)
	require.Equal(t, false, payload["reindexed"])
	require.Equal(t, "pending", payload["graph_status"])
	receipt, ok := payload["mutation_receipt"].(string)
	require.True(t, ok)
	select {
	case <-blocker.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("real coordinator never reached the post-edit parser")
	}
	// Exceed the old synchronous wait budget while the actual build is held.
	time.Sleep(2 * f.srv.mutationReindexWait)
	statusResult := f.facade(t, f.primary, "change", map[string]any{
		"operation": "receipt", "options": map[string]any{"receipt": receipt}, "view": view,
	})
	status := lifecycleResultPayload(t, statusResult)
	require.Equal(t, "committed", status["disk_status"])
	require.Equal(t, "pending", status["graph_status"])
	require.NotEqual(t, true, status["graph_status_terminal"])

	started = time.Now()
	recovery := f.facade(t, f.primary, "workspace_admin", map[string]any{
		"operation": "reindex", "arguments": map[string]any{"path": f.worktree, "paths": []string{"edit.go"}}, "view": view,
	})
	require.False(t, recovery.IsError, "%+v", recovery.Content)
	require.Less(t, time.Since(started), time.Second, "scoped recovery must queue, not wait on the build lock")

	detected := f.facade(t, f.primary, "change", map[string]any{
		"operation": "detect", "target": map[string]any{"repo": "repo"}, "view": view,
	})
	diff := lifecycleResultPayload(t, detected)
	require.Equal(t, filepath.ToSlash(f.worktree), diff["repo_root"])
	require.Equal(t, false, diff["complete"])
	require.Equal(t, "UNKNOWN", diff["risk"])
	files, err := json.Marshal(diff["changed_files"])
	require.NoError(t, err)
	require.Contains(t, string(files), "edit.go")

	// A graph-dependent edit waits only within its caller's short budget and
	// refuses without writing through the primary or blocking on the build lock.
	started = time.Now()
	refused := f.facade(t, f.primary, "edit", map[string]any{
		"operation": "file", "target": map[string]any{"file": "repo/edit.go"},
		"match": "LifecycleBlocked", "replacement": "MustNotLand", "view": view, "require_exact": true,
		"wait_deadline": time.Now().Add(100 * time.Millisecond).Format(time.RFC3339Nano),
	})
	require.True(t, refused.IsError)
	require.Less(t, time.Since(started), time.Second)
	current, err := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
	require.NoError(t, err)
	require.Contains(t, string(current), "LifecycleBlocked")

	blocker.unblock()
	f.awaitMutation(t, f.primary, written)
	exact := f.facade(t, f.primary, "read", map[string]any{
		"operation": "source", "target": map[string]any{"symbol": "repo/edit.go::LifecycleBlocked"},
		"view": view, "require_exact": true,
	})
	require.False(t, exact.IsError, "%+v", exact.Content)
	require.Equal(t, true, resultFreshness(t, exact)["exact"])

	// Continue normally, without tracking, reapplying the first edit, or
	// restarting anything, and certify the second publication independently.
	second := f.facade(t, f.primary, "edit", map[string]any{
		"operation": "file", "target": map[string]any{"file": "repo/edit.go"},
		"match": "LifecycleBlocked", "replacement": "LifecycleContinued", "view": view,
	})
	f.awaitMutation(t, f.primary, second)
	primaryAfter, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
	require.NoError(t, err)
	require.Equal(t, primaryBefore, primaryAfter)
}

func BenchmarkWorktreeMutationEnqueueWithBlockedIndexer(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		f, blocker := newBlockedLifecycleFixture(b)
		b.StartTimer()
		written := f.edit(b, f.worktree, map[string]any{
			"path": "repo/edit.go", "old_string": "func New() {}", "new_string": "func LifecycleBlocked() {}",
		})
		b.StopTimer()
		payload := lifecycleResultPayload(b, written)
		require.Equal(b, "pending", payload["graph_status"])
		blocker.unblock()
		f.awaitMutation(b, f.worktree, written)
	}
}
