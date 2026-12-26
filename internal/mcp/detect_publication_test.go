//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// The edit withdraws the route. A wait inside the already-bound graph handler
// would still return a file-only answer after the coordinator publishes.
func TestDetectPublicationSelectsThePublishedWorktree(t *testing.T) {
	for _, kind := range []string{"commit", "transaction"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("GORTEX_TOOLS", "facade-v1")
			t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
			f, parser := newBlockedLifecycleFixture(t)
			const before, after = "func New() {}", "func LifecycleBlocked() {}"
			options := map[string]any{}
			if kind == "transaction" {
				ack := lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", worktreeBatchArgs([]any{
					map[string]any{"op": "edit_file", "path": "repo/edit.go", "old_string": before, "new_string": after},
				}, "detect-after-batch")))
				options["after_transaction"] = ack["transaction_id"]
			} else {
				ack := lifecycleResultPayload(t, f.facade(t, f.worktree, "edit", map[string]any{
					"operation": "file", "target": map[string]any{"file": "repo/edit.go"}, "match": before, "replacement": after,
				}))
				options["after_receipt"] = ack["mutation_receipt"]
			}
			select {
			case <-parser.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("publication did not reach the edited file")
			}
			options["wait_deadline"] = time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339Nano)
			release := time.AfterFunc(100*time.Millisecond, parser.unblock)
			defer release.Stop()
			result := f.facade(t, f.primary, "change", map[string]any{
				"operation": "detect", "options": options, "output": map[string]any{"format": "json"},
				"target": map[string]any{"file": "repo/edit.go"},
				"view":   map[string]any{"kind": "worktree", "checkout_id": f.checkoutID},
			})
			payload := lifecycleResultPayload(t, result)
			require.Equal(t, "fresh", payload["publication_status"])
			require.Equal(t, filepath.ToSlash(f.worktree), payload["repo_root"])
			require.Contains(t, payload["changed_files"], "edit.go")
			require.Equal(t, "edit.go", payload["target_file"])
			require.Contains(t, payload["impact_seed_ids"], "repo/edit.go::LifecycleBlocked")
		})
	}
}

func TestDetectPublicationDeadlineAndTerminalResults(t *testing.T) {
	s, root := newRelationFixture(t)
	t.Cleanup(s.indexer.Close)
	path := writeUnindexed(t, root, "target.go", "package p\n\nfunc Target() { println(1) }\n")
	ticket := pendingFreshnessReceipt(s, "mutation-12", "", path, 12)
	call := func(args map[string]any) *mcp.CallToolResult {
		t.Helper()
		args["format"] = "json"
		return callChangeTool(t, s.handleDetectChanges, "detect_changes", args)
	}
	deadline := func() string { return time.Now().Add(100 * time.Millisecond).UTC().Format(time.RFC3339Nano) }
	partial := lifecycleResultPayload(t, call(map[string]any{"after_receipt": ticket.id, "wait_deadline": deadline()}))
	require.Equal(t, "pending", partial["publication_status"])
	require.Less(t, partial["publication_wait_ms"].(float64), float64(2000), "wait_deadline must shorten the default wait")
	require.Equal(t, "pending", partial["graph_status"])
	require.Equal(t, false, partial["complete"])
	require.Equal(t, "UNKNOWN", partial["risk"])
	require.Equal(t, []any{"target.go"}, partial["changed_files"])
	require.Empty(t, partial["changed_symbols"])
	require.Equal(t, []any{}, partial["impact_seed_ids"])
	require.Contains(t, partial["detail"], "same after_receipt")
	require.Contains(t, partial["detail"], "later wait_deadline")
	require.NotContains(t, partial["detail"], "require_fresh")

	early := lifecycleResultPayload(t, call(map[string]any{"after_receipt": ticket.id, "answer_deadline": deadline()}))
	require.Equal(t, true, early["files_pending"])
	require.Equal(t, "pending", early["publication_status"])
	require.Equal(t, []any{}, early["impact_seed_ids"])

	completeFreshnessReceipt(ticket, indexer.MutationResult{RequestedGeneration: 12, AppliedGeneration: 13, Reindexed: true})
	covered := lifecycleResultPayload(t, call(map[string]any{"after_receipt": ticket.id}))
	require.Equal(t, "fresh", covered["publication_status"])
	require.Contains(t, covered["impact_seed_ids"], targetID(t, s))

	ordinary := lifecycleResultPayload(t, call(map[string]any{}))
	require.NotContains(t, ordinary, "publication_status")
	require.NotEmpty(t, ordinary["changed_symbols"])

	// The selected receipt is covered, but another changed file is not.
	other := writeUnindexed(t, root, "caller.go", "package p\n\nfunc Caller() { Target(); Target() }\n")
	pendingFreshnessReceipt(s, "mutation-15", "", other, 15)
	lagging := lifecycleResultPayload(t, call(map[string]any{"after_receipt": ticket.id, "wait_deadline": deadline()}))
	require.Equal(t, "fresh", lagging["publication_status"])
	require.Equal(t, "pending", lagging["graph_freshness"])
	require.Contains(t, lagging["detail"], "require_fresh:true")
	require.NotContains(t, lagging["detail"], "same after_receipt")

	failed := pendingFreshnessReceipt(s, "mutation-14", "", path, 14)
	completeFreshnessReceipt(failed, indexer.MutationResult{RequestedGeneration: 14, Err: errors.New("failed")})
	compact := freshnessToolResultText(call(map[string]any{"after_receipt": failed.id, "compact": true}))
	require.Contains(t, compact, "publication\t\"failed\"\t")
	require.Contains(t, compact, "complete\tfalse")
	require.NotContains(t, compact, "changed_symbol\t")
	require.NotContains(t, compact, "impact_seed_id\t")
}

func TestDetectPublicationRejectsInvalidSelectors(t *testing.T) {
	s, root := newRelationFixture(t)
	t.Cleanup(s.indexer.Close)
	t.Setenv(batchTransactionDirEnv, filepath.Join(t.TempDir(), "transactions"))
	spec, ok := s.facades.operation("change", "detect")
	require.True(t, ok)
	capability := s.facadeCapability(spec, "schema")
	require.Contains(t, capability["summary"], "after_receipt")
	schema := facadeSchemaMapForTest(t, capability["input_schema"])
	for _, key := range []string{"after_receipt", "after_transaction"} {
		require.NoError(t, validateFacadeSchema(schema, map[string]any{
			"operation": "detect", "options": map[string]any{key: "publication-id", "wait_deadline": time.Now().Add(time.Minute).Format(time.RFC3339)},
		}, "$"))
	}
	s.NoteSessionToolPolicy("detect-arguments", FacadeSurfaceVersion, "hide")
	ctx := WithSessionCWD(WithSessionID(context.Background(), "detect-arguments"), root)
	for _, options := range []map[string]any{
		{"after_receipt": " "}, {"after_transaction": 7}, {"after_receipt": "mutation-1", "after_transaction": "batch-id"},
		{"after_receipt": "mutation-1234"}, {"after_transaction": "absent"},
	} {
		result := callEditOperationFrame(t, s, ctx, "change", map[string]any{"operation": "detect", "options": options})
		assertToolError(t, result, "invalid_argument")
		if options["after_receipt"] == "mutation-1234" || options["after_transaction"] == "absent" {
			require.Contains(t, viewResultText(t, result), "after a restart or expiry")
			require.Contains(t, viewResultText(t, result), "without after_receipt or after_transaction")
		}
	}
}
