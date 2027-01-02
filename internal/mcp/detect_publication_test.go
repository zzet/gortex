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
			require.Equal(t, "committed", payload["disk_status"])
			if kind == "transaction" {
				require.Equal(t, options["after_transaction"], payload["after_transaction"])
			} else {
				require.Equal(t, options["after_receipt"], payload["after_receipt"])
			}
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
	require.NotContains(t, partial, "disk_status", "a graph ticket is not a disk receipt")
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

	strict := call(map[string]any{"after_receipt": ticket.id, "wait_deadline": deadline(), "require_fresh": true})
	require.True(t, strict.IsError)
	fields := strict.Meta.AdditionalFields["freshness"].(map[string]any)
	require.Equal(t, "fresh", fields["publication_status"])
	require.Equal(t, ticket.id, fields["after_receipt"])
	require.NotContains(t, fields, "disk_status")
	require.NotContains(t, fields, "workspace_relations_pending")
	require.Equal(t, []string{"caller.go"}, fields["pending_files"])
	require.NotContains(t, resultText(strict), "disk_status")

	failed := pendingFreshnessReceipt(s, "mutation-14", "", path, 14)
	completeFreshnessReceipt(failed, indexer.MutationResult{RequestedGeneration: 14, Err: errors.New("failed")})
	compact := freshnessToolResultText(call(map[string]any{"after_receipt": failed.id, "compact": true}))
	require.Contains(t, compact, "publication\t\"failed\"\t")
	require.Contains(t, compact, "complete\tfalse")
	require.NotContains(t, compact, "changed_symbol\t")
	require.NotContains(t, compact, "impact_seed_id\t")
}

func TestDetectAfterTransactionKeepsDiskEvidenceWhileWaiting(t *testing.T) {
	s, root := newRelationFixture(t)
	t.Cleanup(s.indexer.Close)
	r := detectTransactionFixture(root)
	r.Files[0].Path = writeUnindexed(t, root, "target.go", "package p\n\nfunc Target() { println(1) }\n")
	r.Files[1].Path = filepath.Join(root, "caller.go")
	state := &batchTransactionState{done: make(chan struct{})}
	state.publicationOwners.Add(1)
	state.publish(r, true)
	s.batchTransactions.Store(r.TransactionID, state)
	call := func(compact bool) *mcp.CallToolResult {
		t.Helper()
		return callChangeTool(t, s.handleDetectChanges, "detect_changes", map[string]any{
			"after_transaction": r.TransactionID, "require_fresh": true, "format": "json", "compact": compact,
			"wait_deadline": time.Now().Add(100 * time.Millisecond).Format(time.RFC3339Nano),
		})
	}
	// The disk ACK is available before ticket admission.
	pending := lifecycleResultPayload(t, call(false))
	require.Equal(t, "committed", pending["disk_status"])
	require.Equal(t, "pending", pending["publication_status"])
	require.Empty(t, pending["impact_seed_ids"])
	require.Contains(t, resultText(call(true)), "disk_status\t\"committed\"")

	// After the batch publishes, a subsequent file failure still refuses
	// analysis. It cannot retroactively fail the batch or its publication.
	r.GraphStatus = "fresh"
	state.publish(r, true)
	failed := pendingFreshnessReceipt(s, "mutation-66", "", r.Files[0].Path, 66)
	completeFreshnessReceipt(failed, indexer.MutationResult{RequestedGeneration: 66, Err: errors.New("failed")})
	res := call(false)
	require.True(t, res.IsError, resultText(res))
	fields := res.Meta.AdditionalFields["freshness"].(map[string]any)
	require.Equal(t, r.TransactionID, fields["after_transaction"])
	require.Equal(t, "committed", fields["disk_status"])
	require.Equal(t, "fresh", fields["publication_status"])
	require.Equal(t, "failed", fields["graph_freshness"])
	require.NotEmpty(t, fields["recovery_hint"])
	require.NotContains(t, fields, "suggestion")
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
