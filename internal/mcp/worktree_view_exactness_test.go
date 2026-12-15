package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
)

func holdWorktreePublication(t *testing.T, gate *indexer.ViewBuildGate) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	release, err := gate.Acquire(ctx, indexer.ViewBuildInteractive)
	require.NoError(t, err)
	release = sync.OnceFunc(release)
	t.Cleanup(release)
	return release
}

type worktreeSymbolAnswer struct {
	old, current bool
	rider        map[string]any
}

// Probe the graph reader selected by the normal graph request middleware.
// Neither source projection nor lexical name matching can supply these nodes.
func probeWorktreeSymbols(t *testing.T, f *realCheckoutMutationFixture, root string, view map[string]any, old, current string) worktreeSymbolAnswer {
	t.Helper()
	var answer worktreeSymbolAnswer
	req := mcplib.CallToolRequest{}
	req.Params.Name = "search_symbols"
	if view != nil {
		req.Params.Arguments = map[string]any{"view": view}
	}
	ctx := WithSessionCWD(WithSessionID(t.Context(), "worktree-exactness-reader"), root)
	res, err := f.srv.wrapToolHandler(func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		reader := f.srv.readerFor(ctx)
		answer.old = hasNode(reader, old)
		answer.current = hasNode(reader, current)
		return mcplib.NewToolResultText(`{"ok":true}`), nil
	})(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, viewResultText(t, res))
	answer.rider = linkedPendingRider(t, res)
	return answer
}

func TestReusedWorktreeReportsPendingAfterCommitSwitch(t *testing.T) {
	linkedPendingEnv(t)
	gate := indexer.NewViewBuildGate()
	gate.Open()
	var oldCommit, targetCommit string
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(lifecycle *indexer.CheckoutLifecycle, root string) {
		lifecycle.SetBuildGate(gate)
		checkoutMutationGit(t, root, "add", "edit.go")
		checkoutMutationGit(t, root, "commit", "-m", "original checkout")
		oldCommit = checkoutMutationGit(t, root, "rev-parse", "HEAD")
		require.NoError(t, os.WriteFile(filepath.Join(root, "edit.go"), []byte("package repo\nfunc SwitchedOnly() {}\n"), 0o644))
		for i := 0; i < 20; i++ {
			name := fmt.Sprintf("switch%d.go", i)
			src := fmt.Sprintf("package repo\nfunc Switch%d() {}\n", i)
			require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(src), 0o644))
		}
		checkoutMutationGit(t, root, "add", "-A")
		checkoutMutationGit(t, root, "commit", "-m", "different checkout")
		targetCommit = checkoutMutationGit(t, root, "rev-parse", "HEAD")
		checkoutMutationGit(t, root, "reset", "--hard", oldCommit)
	})
	const oldSymbol = "repo/edit.go::New"
	const currentSymbol = "repo/edit.go::SwitchedOnly"
	ctx := t.Context()
	before, err := f.srv.lifecycle.ExplainView(ctx, f.worktree)
	require.NoError(t, err)
	require.NotNil(t, before.Route)
	require.True(t, before.Route.Ready)
	initial := probeWorktreeSymbols(t, f, f.worktree, nil, oldSymbol, currentSymbol)
	require.True(t, initial.old)
	require.False(t, initial.current)
	require.Equal(t, true, initial.rider["exact"])

	// Warm the explicit commit before holding the build lane. Its prior symbols
	// are still the right answer when the working tree has moved.
	ref := &refStack{lifecycle: f.srv.lifecycle, graphID: before.GraphID}
	ref.awaitRefViewReady(t, graphview.SelectorCommit, oldCommit)
	commitView := refSelector("commit", oldCommit)
	commitView["graph_id"] = before.GraphID

	release := holdWorktreePublication(t, gate)
	checkoutMutationGit(t, f.worktree, "checkout", "-f", "--detach", targetCommit)
	checkoutMutationGit(t, f.worktree, "clean", "-fd")

	during, err := f.srv.lifecycle.ExplainView(ctx, f.worktree)
	require.NoError(t, err)
	require.NotNil(t, during.Route)
	assert.False(t, during.Route.Ready, "explain-view advertised the old checkout as ready")
	assert.Equal(t, "pending", during.Route.State)
	answer := probeWorktreeSymbols(t, f, f.worktree, nil, oldSymbol, currentSymbol)
	assert.Equal(t, false, answer.rider["exact"], "old symbol present: %t", answer.old)
	assert.NotEmpty(t, answer.rider["degraded_capabilities"])
	assert.Equal(t, "pending", answer.rider["graph_freshness"])
	assert.Equal(t, "declarations", answer.rider["freshness_scope"])

	pinned := probeWorktreeSymbols(t, f, f.worktree, commitView, oldSymbol, currentSymbol)
	assert.True(t, pinned.old)
	assert.False(t, pinned.current)
	assert.Equal(t, true, pinned.rider["exact"])
	assert.Equal(t, oldCommit, pinned.rider["resolved_commit"])

	ticket, err := f.srv.lifecycle.RequestCheckoutRefresh(ctx, f.checkoutID, f.worktree)
	require.NoError(t, err)
	release()
	select {
	case result := <-ticket.Ticket.Done:
		require.NoError(t, result.Err)
	case <-time.After(30 * time.Second):
		t.Fatal("the switched checkout did not publish")
	}
	caughtUp := probeWorktreeSymbols(t, f, f.worktree, nil, oldSymbol, currentSymbol)
	assert.False(t, caughtUp.old)
	assert.True(t, caughtUp.current)
	assert.Equal(t, true, caughtUp.rider["exact"])
}

func TestFourWorktreesNeverServeAnAcknowledgedEditBurstAsOldExact(t *testing.T) {
	linkedPendingEnv(t)
	gate := indexer.NewViewBuildGate()
	gate.Open()
	var roots [4]string
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(lifecycle *indexer.CheckoutLifecycle, root string) {
		lifecycle.SetBuildGate(gate)
		roots[0] = root
		primary := filepath.Join(filepath.Dir(root), "repo")
		for i := 1; i < len(roots); i++ {
			roots[i] = filepath.Join(filepath.Dir(root), fmt.Sprintf("burst%d", i))
			checkoutMutationGit(t, primary, "worktree", "add", "--detach", roots[i])
			require.NoError(t, os.WriteFile(filepath.Join(roots[i], "edit.go"), []byte(primitiveWorktreeSource), 0o644))
		}
	})
	const oldSymbol = "repo/edit.go::New"
	ctx := t.Context()
	var epochs [len(roots)]int64
	for i, root := range roots {
		binding, err := f.srv.lifecycle.ExplainView(ctx, root)
		require.NoError(t, err)
		require.NotEmpty(t, binding.CheckoutID)
		f.srv.lifecycle.ActivateCheckout(binding.CheckoutID, "edit burst fixture")
		require.Eventually(t, func() bool {
			binding, err = f.srv.lifecycle.ExplainView(ctx, root)
			return err == nil && binding.Route != nil && binding.Route.Ready
		}, 30*time.Second, 20*time.Millisecond)
		epochs[i] = binding.Route.RouteEpoch
		initial := probeWorktreeSymbols(t, f, root, nil, oldSymbol, "repo/edit.go::Unwritten")
		require.True(t, initial.old)
		require.Equal(t, true, initial.rider["exact"])
	}

	release := holdWorktreePublication(t, gate)
	var finalSymbols [len(roots)]string
	for edit := 0; edit < 15; edit++ {
		for i, root := range roots {
			name := fmt.Sprintf("Burst%dEdit%d", i, edit)
			src := fmt.Sprintf("package repo\nfunc %s() {}\n", name)
			require.NoError(t, os.WriteFile(filepath.Join(root, "edit.go"), []byte(src), 0o644))
			finalSymbols[i] = "repo/edit.go::" + name
		}
	}

	// External editors do not withdraw a route before writing. Acknowledge
	// their saved bytes using the registered checkout refresh operation.
	for i, root := range roots {
		session := guardE2ESession(t, f.srv, fmt.Sprintf("burst-%d", i))
		ack := lifecycleResultPayload(t, guardE2ECall(t, f.srv, WithSessionCWD(session, root), 2,
			"reindex_repository", map[string]any{"path": root, "format": "json"}))
		require.Equal(t, "checkout", ack["scope"])
		require.Equal(t, "queued", ack["status"])
		require.Equal(t, "pending", ack["graph_status"])
		require.NotEmpty(t, ack["reindex_receipt"])
	}
	for i, root := range roots {
		answer := probeWorktreeSymbols(t, f, root, nil, oldSymbol, finalSymbols[i])
		if answer.rider["exact"] == true {
			assert.False(t, answer.old, "checkout %d answered with the pre-burst symbol", i)
			assert.True(t, answer.current, "checkout %d missed the final acknowledged edit", i)
		} else {
			assert.NotEmpty(t, answer.rider["degraded_capabilities"], "checkout %d", i)
		}
	}

	release()
	for i, root := range roots {
		require.Eventually(t, func() bool {
			binding, err := f.srv.lifecycle.ExplainView(ctx, root)
			return err == nil && binding.Route != nil && binding.Route.Ready && binding.Route.RouteEpoch > epochs[i]
		}, 30*time.Second, 20*time.Millisecond)
		caughtUp := probeWorktreeSymbols(t, f, root, nil, oldSymbol, finalSymbols[i])
		assert.False(t, caughtUp.old, "checkout %d", i)
		assert.True(t, caughtUp.current, "checkout %d", i)
		assert.Equal(t, true, caughtUp.rider["exact"], "checkout %d", i)
	}
}

func TestWorktreeWithNewCommitAndSameTreeKeepsExactRouteAfterObservation(t *testing.T) {
	linkedPendingEnv(t)
	f := newRealCheckoutMutationFixture(t)
	ctx := t.Context()
	before, err := f.srv.lifecycle.ExplainView(ctx, f.worktree)
	require.NoError(t, err)
	require.NotNil(t, before.Route)
	require.True(t, before.Route.Ready)

	oldHead := checkoutMutationGit(t, f.worktree, "rev-parse", "HEAD")
	oldTree := checkoutMutationGit(t, f.worktree, "rev-parse", "HEAD^{tree}")
	checkoutMutationGit(t, f.worktree, "commit", "--allow-empty", "-m", "same tree")
	require.NotEqual(t, oldHead, checkoutMutationGit(t, f.worktree, "rev-parse", "HEAD"))
	require.Equal(t, oldTree, checkoutMutationGit(t, f.worktree, "rev-parse", "HEAD^{tree}"))

	// Synchronous capture at admission installs the latest evidence. The
	// same tree and uncommitted bytes still match the old generation.
	_, err = f.srv.lifecycle.RequestCheckoutRefresh(ctx, f.checkoutID, f.worktree)
	require.NoError(t, err)
	after, err := f.srv.lifecycle.ExplainView(ctx, f.worktree)
	require.NoError(t, err)
	require.Equal(t, before.Route, after.Route)
	answer := probeWorktreeSymbols(t, f, f.worktree, nil, "repo/edit.go::New", "repo/edit.go::Unwritten")
	require.True(t, answer.old)
	require.Equal(t, true, answer.rider["exact"])
	require.NotEqual(t, "pending", answer.rider["graph_freshness"])
}
