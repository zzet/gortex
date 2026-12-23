//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
)

func TestWorktreeAdmissionRouteRebuildAcceptance(t *testing.T) {
	if os.Getenv("GORTEX_ADMISSION_ACCEPTANCE") != "1" {
		t.Skip("opt-in 20 route rebuild cases")
	}
	gate := indexer.NewViewBuildGate()
	gate.Open()
	f := newRealCheckoutMutationFixtureWithSetup(t, nil, func(l *indexer.CheckoutLifecycle, _ string) { l.SetBuildGate(gate) })
	f.srv.mutationReindexWait = 20 * time.Millisecond
	primary, err := os.ReadFile(filepath.Join(f.primary, "edit.go"))
	require.NoError(t, err)
	old := "New"
	for n := 0; n < 20; n++ {
		release, err := gate.Acquire(t.Context(), indexer.ViewBuildInteractive)
		require.NoError(t, err)
		release = sync.OnceFunc(release)
		t.Cleanup(release)
		withdraw := gate.NoteHolder(indexer.ViewBuildLaneHolder{Kind: "test_route_barrier", Root: f.worktree, Reason: fmt.Sprintf("case_%d", n)})
		first, second := fmt.Sprintf("BeforeRoute%d", n), fmt.Sprintf("AfterRoute%d", n)
		result := f.edit(t, f.worktree, map[string]any{"path": "repo/edit.go", "old_string": "func " + old + "() {}", "new_string": "func " + first + "() {}"})
		require.False(t, result.IsError, resultText(result))
		entered, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(resume) })
		f.srv.mutationRouteWaitEntered = func(ctx context.Context) {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
		ctx, cancel := context.WithTimeout(WithSessionCWD(WithSessionID(t.Context(), fmt.Sprintf("route-%d", n)), f.worktree), 10*time.Second)
		answers := make(chan *mcplib.CallToolResult, 1)
		go func() {
			defer close(finished)
			req := mcplib.CallToolRequest{}
			req.Params.Name = "edit_symbol"
			req.Params.Arguments = map[string]any{"id": "repo/edit.go::" + first, "old_source": "func " + first + "() {}", "new_source": "func " + second + "() {}", "require_complete": true}
			r, e := f.srv.wrapToolHandler(f.srv.handleEditSymbol)(ctx, req)
			if e != nil {
				r = mcplib.NewToolResultError(e.Error())
			}
			answers <- r
		}()
		// Always join the actual handler before touching its hook or closing stores.
		cleanup := func() { cancel(); unblock(); withdraw(); release(); <-finished }
		select {
		case <-entered:
		case <-ctx.Done():
			cleanup()
			t.Fatal("second edit did not enter route wait")
		}
		withdraw()
		release()
		deadline := time.Now().Add(5 * time.Second)
		for {
			route, found, e := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
			if e != nil {
				cleanup()
				t.Fatal(e)
			}
			if found && route.State == store_sqlite.RouteActive {
				break
			}
			if time.Now().After(deadline) {
				cleanup()
				t.Fatal("first edit did not rebuild exact route")
			}
			runtime.Gosched()
		}
		published := time.Now()
		unblock()
		var answer *mcplib.CallToolResult
		select {
		case answer = <-answers:
		case <-ctx.Done():
			cleanup()
			t.Fatal("waiting edit did not finish")
		}
		elapsed := time.Since(published)
		cleanup()
		f.srv.mutationRouteWaitEntered = nil
		require.NotNil(t, answer)
		require.False(t, answer.IsError, resultText(answer))
		require.LessOrEqual(t, elapsed, 5*time.Second)
		actual, e := os.ReadFile(filepath.Join(f.worktree, "edit.go"))
		require.NoError(t, e)
		require.Contains(t, string(actual), "func "+second+"() {}")
		actual, e = os.ReadFile(filepath.Join(f.primary, "edit.go"))
		require.NoError(t, e)
		require.Equal(t, string(primary), string(actual), "fallback primary must never be written")
		t.Logf("route_case=%d post_publication_ns=%d fallback_writes=0", n, elapsed.Nanoseconds())
		old = second
		// The next case starts only after this edit's asynchronous publication.
		deadline = time.Now().Add(5 * time.Second)
		for {
			row, found, e := f.store.Catalog().GetCheckoutRoute(t.Context(), f.checkoutID)
			require.NoError(t, e)
			if found && row.State == store_sqlite.RouteActive {
				break
			}
			require.True(t, time.Now().Before(deadline), "second route stayed pending")
			runtime.Gosched()
		}
	}
	t.Log("route_rebuild_cases=20 completed=20 fallback_writes=0")
}
