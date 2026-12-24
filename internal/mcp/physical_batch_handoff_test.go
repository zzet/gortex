//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// Stop the loser after the catalog miss, not after it has seen a transaction.
// A second server models loss of the owner after durable commit but before
// ticket admission: the loser must drop its forward lease to recover the ticket.
func TestPhysicalBatchConcurrentIDHandoff(t *testing.T) {
	for _, outcome := range []string{"live", "untracked"} {
		t.Run(outcome, func(t *testing.T) {
			loser := newWorktreeBatchFixture(t)
			open := freezePhysicalBatchRoute(t, loser, "cold")
			defer open()
			winner := loser
			if outcome == "untracked" {
				winner = restartPhysicalBatch(t, loser)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			waiting, committed := make(chan struct{}), make(chan struct{})
			admit, publish := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(admit) })
			finish := sync.OnceFunc(func() { close(publish) })
			var attempts, installs atomic.Int32
			ops := &batchDurabilityOps{physicalStep: func(step, _ string) {
				switch step {
				case "before_admission":
					if attempts.Add(1) == 1 {
						close(waiting)
						<-admit
					}
				case "replaced":
					installs.Add(1)
				case "committed":
					close(committed)
					<-publish
					if outcome == "untracked" {
						panic("interrupt before batch publication")
					}
				}
			}}
			loser.srv.batchDurabilityOverride = ops
			winner.srv.batchDurabilityOverride = ops
			type reply struct {
				result *mcplib.CallToolResult
				err    error
			}
			var calls sync.WaitGroup
			defer func() {
				finish()
				resume()
				cancel()
				calls.Wait()
			}()
			start := func(f *realCheckoutMutationFixture, session string) <-chan reply {
				t.Helper()
				tool := f.srv.mcpServer.GetTool("edit")
				require.NotNil(t, tool)
				ch := make(chan reply, 1)
				calls.Go(func() {
					args := worktreeBatchArgs(worktreeBatchChanges("New"), physicalTestID)
					args["commit_evidence"] = "v2"
					req := mcplib.CallToolRequest{}
					req.Params.Name, req.Params.Arguments = "edit", args
					result, err := tool.Handler(WithSessionCWD(WithSessionID(ctx, session), f.worktree), req)
					ch <- reply{result, err}
				})
				return ch
			}
			barrier := func(at <-chan struct{}, ch <-chan reply) {
				t.Helper()
				select {
				case <-at:
				case early := <-ch:
					t.Fatalf("reply before barrier: %+v %v", early.result, early.err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			await := func(ch <-chan reply) *mcplib.CallToolResult {
				t.Helper()
				select {
				case got := <-ch:
					require.NoError(t, got.err)
					require.NotNil(t, got.result)
					return got.result
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nil
				}
			}
			second := start(loser, "loser")
			barrier(waiting, second)
			first := start(winner, "winner")
			barrier(committed, first)
			observed := worktreeBatchStatus(t, winner, winner.worktree, winner.worktree, physicalTestID)
			require.Equal(t, "prepared", observed["status"])
			conflict := winner.facade(t, winner.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("Wrong"), physicalTestID))
			require.True(t, conflict.IsError)
			require.Contains(t, viewResultText(t, conflict), "different edit payload")
			finish()
			original := await(first)
			if outcome == "untracked" {
				require.True(t, original.IsError)
				require.Contains(t, viewResultText(t, original), "interrupt before batch publication")
				status := worktreeBatchStatus(t, loser, loser.worktree, loser.worktree, physicalTestID)
				require.Equal(t, "committed", status["disk_status"])
				require.Equal(t, "untracked", status["graph_status"])
			} else {
				require.False(t, original.IsError, "%+v", original.Content)
				require.NotNil(t, original.Meta)
				require.Contains(t, original.Meta.AdditionalFields, batchHandoffMeta)
			}
			resume()
			joined := await(second)
			payload := lifecycleResultPayload(t, joined)
			require.Equal(t, "committed", payload["disk_status"])
			require.Equal(t, "pending", payload["graph_status"])
			require.Empty(t, payload["error"])
			if joined.Meta != nil {
				require.NotContains(t, joined.Meta.AdditionalFields, batchHandoffMeta)
			}
			if outcome == "live" {
				require.Equal(t, lifecycleResultPayload(t, original)["files"], payload["files"])
			}
			r, physical, found, err := readBatchJournal(physicalTestID)
			require.NoError(t, err)
			require.True(t, found)
			require.NotNil(t, physical)
			require.Len(t, r.Files, 2)
			require.NotEmpty(t, r.Files[0].ReindexReceipt)
			require.Equal(t, r.Files[0].ReindexReceipt, r.Files[1].ReindexReceipt)
			require.EqualValues(t, 2, attempts.Load())
			require.EqualValues(t, 2, installs.Load())
			requireWorktreeBatchFile(t, loser.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			requireWorktreeBatchFile(t, loser.worktree, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
			open()
			awaitWorktreeBatch(t, loser, loser.worktree, loser.worktree, joined)
		})
	}
}
