//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graphview"
)

func batchControlFixture(t *testing.T, shape, route string) *realCheckoutMutationFixture {
	t.Helper()
	f := newWorktreeBatchFixture(t)
	if shape == "batch_edit" {
		t.Setenv("GORTEX_TOOLS", "full")
		f = restartPhysicalBatch(t, f)
	}
	t.Cleanup(freezePhysicalBatchRoute(t, f, route))
	return f
}

func batchControlArgs(shape string, changes any) map[string]any {
	if shape == "edit" {
		return map[string]any{"operation": "batch", "changes": changes}
	}
	return map[string]any{"edits": changes}
}

func TestPhysicalBatchRequestControls(t *testing.T) {
	for _, shape := range []string{"edit", "batch_edit"} {
		for _, route := range []string{"cold", "active"} {
			t.Run(shape+"/"+route, func(t *testing.T) {
				f := batchControlFixture(t, shape, route)
				var attempts atomic.Int32
				f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
					if step == "before_admission" {
						attempts.Add(1)
					}
				}}
				call := func(args map[string]any) *mcplib.CallToolResult {
					t.Helper()
					return f.facade(t, f.worktree, shape, args)
				}
				invalid := func(args map[string]any, want string) {
					t.Helper()
					result := call(args)
					require.True(t, result.IsError, "%s accepted: %+v", want, result.Content)
					text := viewResultText(t, result)
					require.Contains(t, text, "invalid_argument")
					require.Contains(t, text, want)
				}
				for _, tc := range []struct {
					field string
					value any
				}{
					{"dry_run", "true"}, {"status_only", "true"}, {"transaction_id", 42},
					{"dry_run", nil}, {"status_only", nil}, {"transaction_id", nil},
					{"transaction_id", "bad\x00id"}, {"transaction_id", strings.Repeat("a", 201)},
					{"commit_evidence", "v3"},
				} {
					args := batchControlArgs(shape, worktreeBatchChanges("New"))
					args[tc.field] = tc.value
					invalid(args, tc.field)
				}
				for _, tc := range []struct {
					container string
					field     string
					value     any
				}{
					{"options", "required_capabilities", []any{"graph.syntax"}},
					{"arguments", "optional_capabilities", []any{"graph.syntax"}},
					{"guard", "require_complete", true},
					{"context", "required_capabilities", []any{"graph.syntax"}},
					{"output", "optional_capabilities", []any{"graph.syntax"}},
					{"source", "require_complete", true},
				} {
					args := batchControlArgs(shape, worktreeBatchChanges("New"))
					args[tc.container] = map[string]any{tc.field: tc.value}
					if tc.field == "require_complete" {
						args[tc.field] = false
					} else {
						args[tc.field] = []any{string(graphview.CapSourceSnapshot)}
					}
					result := call(args)
					require.True(t, result.IsError)
					text := viewResultText(t, result)
					require.Contains(t, text, "invalid_argument")
					require.Contains(t, text, tc.container+"."+tc.field)
					require.Contains(t, text, tc.field+" at the top level")
				}
				for _, field := range []string{"dry_run", "status_only", "transaction_id"} {
					args := batchControlArgs(shape, worktreeBatchChanges("New"))
					var top, nested any = false, true
					if field == "transaction_id" {
						top, nested = "one", "two"
					}
					args[field] = top
					args["options"] = map[string]any{field: nested}
					invalid(args, "options."+field)
				}
				missing := batchControlArgs(shape, worktreeBatchChanges("New"))
				missing["status_only"], missing["dry_run"] = true, true
				invalid(missing, "transaction_id")
				for _, tc := range []struct {
					key   string
					value any
				}{
					{"op", "unknown"}, {"op", nil}, {"path", ""}, {"path", nil},
					{"old_string", nil}, {"new_string", nil}, {"new_string", 1},
					{"replace_all", nil}, {"replace_all", "true"}, {"id", "repo/a.go::B"},
					{"expected_sha256", ""},
				} {
					changes := worktreeBatchChanges("New")
					changes[1].(map[string]any)[tc.key] = tc.value
					invalid(batchControlArgs(shape, changes), "edits[1]")
				}
				for _, raw := range []any{[]any{}, "[broken", nil} {
					result := call(batchControlArgs(shape, raw))
					require.True(t, result.IsError)
					require.Contains(t, viewResultText(t, result), "edits")
				}
				require.Zero(t, attempts.Load())
				f.srv.batchTransactions.Range(func(id, _ any) bool {
					t.Fatalf("invalid request registered %v", id)
					return false
				})
				require.NoDirExists(t, batchTransactionRoot())
				requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
				requireWorktreeBatchFile(t, f.worktree, "caller.go", "package repo\n\nfunc CallerNew() { New() }\n", 0o640)

				changes := worktreeBatchChanges("New")
				delete(changes[1].(map[string]any), "op")
				encoded, err := json.Marshal(changes)
				require.NoError(t, err)
				execute := batchControlArgs(shape, string(encoded))
				delete(execute, "operation") // exercise inference on the facade
				execute["dry_run"], execute["status_only"], execute["require_exact"] = false, false, true
				execute["required_capabilities"] = []any{string(graphview.CapSourceSnapshot)}
				committed := lifecycleResultPayload(t, call(execute))
				require.Equal(t, "committed", committed["disk_status"])
				id, _ := committed["transaction_id"].(string)
				require.NotEmpty(t, id)
				status := map[string]any{"transaction_id": id}
				if shape == "edit" {
					status["operation"] = "batch"
				}
				require.Equal(t, committed["fingerprint"], lifecycleResultPayload(t, call(status))["fingerprint"])
				status["dry_run"] = true
				require.Equal(t, "committed", lifecycleResultPayload(t, call(status))["disk_status"])
				observe := batchControlArgs(shape, worktreeBatchChanges("Different"))
				observe["transaction_id"], observe["status_only"], observe["dry_run"] = id, true, true
				require.Equal(t, "committed", lifecycleResultPayload(t, call(observe))["disk_status"])
				preview := batchControlArgs(shape, worktreeBatchChanges("Different"))
				preview["transaction_id"], preview["dry_run"] = id, true
				plan := lifecycleResultPayload(t, call(preview))
				require.Equal(t, true, plan["dry_run"])
				require.EqualValues(t, 0, plan["conflicts"])
				require.EqualValues(t, 1, attempts.Load())
				requireWorktreeBatchFile(t, f.worktree, "edit.go", "package repo\n\nfunc BatchChanged() {}\n", 0o600)
			})
		}
	}
}

func TestPhysicalBatchUnreadableJournalNeverExecutes(t *testing.T) {
	f := batchControlFixture(t, "edit", "cold")
	dir := batchTransactionDir(physicalTestID)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	manifest := writeAtomicBatchFixture(t, dir, "manifest.json", "corrupt journal")
	var attempts atomic.Int32
	f.srv.batchDurabilityOverride = &batchDurabilityOps{physicalStep: func(step, _ string) {
		if step == "before_admission" {
			attempts.Add(1)
		}
	}}
	args := worktreeBatchArgs(worktreeBatchChanges("New"), physicalTestID)
	result := f.facade(t, f.worktree, "edit", args)
	require.True(t, result.IsError)
	require.Contains(t, viewResultText(t, result), "decode transaction manifest")
	require.Zero(t, attempts.Load())
	require.Equal(t, "corrupt journal", readAtomicBatchFixture(t, manifest))
	requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
	args["dry_run"] = true
	require.Equal(t, true, lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", args))["dry_run"])
	require.Equal(t, "corrupt journal", readAtomicBatchFixture(t, manifest))
}

func TestDirectBatchRejectsMalformedPreview(t *testing.T) {
	s := newAtomicBatchTestServer(t, nil)
	path := writeAtomicBatchFixture(t, t.TempDir(), "edit.txt", "before")
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"edits":   []batchEditItem{atomicFileEdit(path, "before", "after")},
		"dry_run": "true",
	}
	result, err := s.handleBatchEdit(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, viewResultText(t, result), "dry_run must be a boolean")
	require.Equal(t, "before", readAtomicBatchFixture(t, path))
	require.NoDirExists(t, batchTransactionRoot())
}

func TestPhysicalBatchExplicitGraphRequirements(t *testing.T) {
	for _, shape := range []string{"edit", "batch_edit"} {
		t.Run(shape, func(t *testing.T) {
			f := batchControlFixture(t, shape, "cold")
			tool := f.srv.mcpServer.GetTool(shape)
			require.NotNil(t, tool)
			deadline := time.Now().Add(time.Minute).Format(time.RFC3339Nano)
			for _, tc := range []struct {
				field string
				value any
			}{
				{"require_complete", true},
				{"required_capabilities", []any{"graph.syntax"}},
				{"optional_capabilities", []any{"graph.syntax"}},
				{"require_fresh", true},
				{"wait_deadline", deadline},
				{"options", map[string]any{"require_fresh": true}},
				{"arguments", map[string]any{"wait_deadline": deadline}},
			} {
				args := batchControlArgs(shape, worktreeBatchChanges("New"))
				args[tc.field] = tc.value
				args["view"] = map[string]any{"kind": "worktree", "checkout_id": f.checkoutID}
				req := mcplib.CallToolRequest{}
				req.Params.Name, req.Params.Arguments = shape, args
				ctx, cancel := context.WithTimeout(WithSessionCWD(t.Context(), f.worktree), mutationRouteWaitMargin)
				result, err := tool.Handler(ctx, req)
				cancel()
				require.NoError(t, err)
				require.True(t, result.IsError, "%s: %+v", tc.field, result.Content)
				require.Contains(t, viewResultText(t, result), "view_building", tc.field)
			}
			require.NoDirExists(t, batchTransactionRoot())
			requireWorktreeBatchFile(t, f.worktree, "edit.go", primitiveWorktreeSource, 0o600)
		})
	}
}
