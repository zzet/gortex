//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/agents"
)

func TestPhysicalBatchReplayOwnershipAndConcurrency(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	defer freezePhysicalBatchRoute(t, f, "cold")()
	changes := worktreeBatchChanges("New")
	interruptPhysicalBatch(t, f, changes, "replaced", 1)
	fresh := restartPhysicalBatch(t, f)
	foreign := fresh.facade(t, f.primary, "edit", worktreeBatchArgs(changes, physicalTestID))
	require.True(t, foreign.IsError)
	different := fresh.facade(t, f.worktree, "edit", worktreeBatchArgs(worktreeBatchChanges("Different"), physicalTestID))
	require.True(t, different.IsError)
	fresh.srv.lifecycle = nil
	retry := replayPhysicalChanges(t, fresh, changes, "v1")
	require.Equal(t, "prepared", retry["status"])
	require.Equal(t, "unknown", retry["disk_status"])
	requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc BatchCaller() { BatchChanged() }\n", 0o640)
	fresh.srv.lifecycle = f.srv.lifecycle
	entered, proceed := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(proceed) })
	defer resume()
	var restores atomic.Int32
	waitForPeer := sync.OnceFunc(func() {
		close(entered)
		<-proceed
	})
	fresh.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
		switch step {
		case "before_restore":
			waitForPeer()
		case "restored":
			restores.Add(1)
		}
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctx = WithSessionCWD(WithSessionID(ctx, "concurrent-replay"), f.worktree)
	tool := fresh.srv.mcpServer.GetTool("edit")
	require.NotNil(t, tool)
	type reply struct {
		result *mcplib.CallToolResult
		err    error
	}
	responses := make(chan reply, 2)
	replay := func() {
		req := mcplib.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = "edit", worktreeBatchArgs(worktreeBatchChanges("New"), physicalTestID)
		res, err := tool.Handler(ctx, req)
		responses <- reply{res, err}
	}
	go replay()
	select {
	case <-entered:
	case got := <-responses:
		t.Fatalf("no retry after unavailable coordinator: %+v %v", got.result, got.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go replay()
	resume()
	for range 2 {
		select {
		case got := <-responses:
			require.NoError(t, got.err)
			require.Equal(t, "rolled_back", lifecycleResultPayload(t, got.result)["disk_status"])
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.EqualValues(t, 1, restores.Load())
	requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
}

func TestPhysicalBatchSameFileProgressUsesIdentity(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	open := freezePhysicalBatchRoute(t, f, "cold")
	defer open()
	changes := []any{
		map[string]any{"op": "edit_file", "path": "repo/edit.go", "old_string": "New()", "new_string": "Intermediate()"},
		map[string]any{"op": "edit_file", "path": "repo/edit.go", "old_string": "Intermediate()", "new_string": "New()"},
	}
	journal := interruptPhysicalBatch(t, f, changes, "replaced", 1)
	require.Len(t, journal.Files, 1)
	require.Equal(t, journal.Files[0].BeforeSHA256, journal.Files[0].AfterSHA256)
	fresh := restartPhysicalBatch(t, f)
	payload := replayPhysicalChanges(t, fresh, changes, "v2")
	require.Equal(t, "committed", payload["disk_status"], "an installed stage is not a pre-write abort: %+v", payload)
	requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
}

func TestPhysicalBatchRefusesUnrepresentableTargets(t *testing.T) {
	for _, kind := range []string{"symlink", "hard_link", "case_alias", "sibling", "metadata"} {
		t.Run(kind, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			first := filepath.Join(f.worktree, "edit.go")
			other := filepath.Join(f.worktree, "alias.go")
			changes := []any{map[string]any{"op": "edit_file", "path": first, "old_string": "New()", "new_string": "Changed()"}}
			switch kind {
			case "symlink":
				if err := os.Symlink(first, other); err != nil {
					t.Skipf("symlink creation unavailable: %v", err)
				}
				changes = nil // no paired alias to trigger ordinary duplicate-file detection
			case "hard_link":
				require.NoError(t, os.Link(first, other))
			case "case_alias":
				other = filepath.Join(f.worktree, "EDIT.GO")
				if _, err := os.Stat(other); os.IsNotExist(err) {
					t.Skip("case-sensitive volume")
				}
			case "sibling":
				other = filepath.Join(f.primary, "edit.go")
			case "metadata":
				other = filepath.Join(f.worktree, ".git")
			}
			before, err := os.ReadFile(other)
			require.NoError(t, err)
			changes = append(changes, map[string]any{"op": "edit_file", "path": other, "old_string": string(before), "new_string": "another entry"})
			f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
				if step == "after_prepare" || step == "replaced" {
					t.Errorf("unsafe target reached %s", step)
				}
			}}
			ctx, _ := physicalBatchSelection(t, f)
			result := runPhysicalChanges(t, f, ctx, changes)
			require.Equal(t, "aborted", result.Status, "%+v", result)
			require.Equal(t, "unchanged", result.DiskStatus)
			after, err := os.ReadFile(other)
			require.NoError(t, err)
			require.Equal(t, before, after)
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
			if kind == "symlink" {
				dest, err := os.Readlink(other)
				require.NoError(t, err)
				require.Equal(t, first, dest)
			}
		})
	}
}

// Run cancellation hooks synchronously: the transport normally returns on
// cancellation while its handler continues the non-cancellable commit.
func callCancellableBatch(t *testing.T, f *realCheckoutMutationFixture, ctx context.Context, changes []any) map[string]any {
	t.Helper()
	f.srv.ToolCallTimeout = -1
	req := mcplib.CallToolRequest{}
	req.Params.Name, req.Params.Arguments = "edit", worktreeBatchArgs(changes, physicalTestID)
	tool := f.srv.mcpServer.GetTool("edit")
	require.NotNil(t, tool)
	ctx = WithSessionCWD(WithSessionID(ctx, "physical-cancel"), f.worktree)
	result, err := tool.Handler(ctx, req)
	require.NoError(t, err)
	return lifecycleResultPayload(t, result)
}

func TestPhysicalBatchPostCommitCancellationAndRollback(t *testing.T) {
	for _, failure := range []bool{false, true} {
		label := "cancel"
		if failure {
			label = "cancel_and_sync_failure"
		}
		t.Run(label, func(t *testing.T) {
			f := newWorktreeBatchFixture(t)
			defer freezePhysicalBatchRoute(t, f, "active")()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var written, restored int
			failed := false
			f.srv.batchDurabilityOverride = &batchDurabilityOps{
				physicalStep: func(step, _ string) {
					if step == "replaced" {
						written++
						cancel()
					}
					if step == "restored" {
						restored++
					}
				},
				syncDirectory: func(dir string) error {
					if failure && !failed && written == 2 && dir == f.worktree {
						failed = true
						return errors.New("commit directory sync failed")
					}
					return syncBatchDirectory(dir)
				},
			}
			result := callCancellableBatch(t, f, ctx, worktreeBatchChanges("New"))
			require.Equal(t, 2, written)
			requireNoPhysicalStages(t, f.worktree)
			if failure {
				require.True(t, failed)
				require.Equal(t, "rolled_back", result["disk_status"], "%+v", result)
				require.Equal(t, 2, restored)
				requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
				requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)
			} else {
				require.Equal(t, "committed", result["disk_status"], "%+v", result)
				require.Zero(t, restored)
				requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			}
		})
	}
}

func TestPhysicalBatchFinalGuardDoesNotReplaceNewEntry(t *testing.T) {
	f := newWorktreeBatchFixture(t)
	defer freezePhysicalBatchRoute(t, f, "cold")()
	ctx, _ := physicalBatchSelection(t, f)
	var swapped bool
	f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, path string) {
		if step == "before_replace" && !swapped {
			swapped = true
			require.NoError(t, agents.AtomicWriteFile(path, []byte("editor save"), 0o640))
		}
	}}
	result := runPhysicalChanges(t, f, ctx, worktreeBatchChanges("New"))
	require.True(t, swapped)
	requireNoPhysicalStages(t, f.worktree)
	require.NotEqual(t, "committed", result.DiskStatus)
	requireWorktreeBatchFile(t, f.worktree, "caller.go", "editor save", 0o640)
	requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
}
