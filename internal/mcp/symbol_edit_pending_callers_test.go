//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/pathkey"
)

// disablePendingProjections leaves the pending receipt as the only evidence
// of an earlier edit, as when its file could not be projected.
func disablePendingProjections(t *testing.T) {
	t.Helper()
	previous := pendingFileProjections
	pendingFileProjections = newPendingProjections()
	pendingFileProjections.enabled = false
	t.Cleanup(func() { pendingFileProjections = previous })
}

// renamePendingDeclaration renames the fixture's Original declaration while
// graph publication is held, so only the file on disk declares Renamed. It
// returns the receipt of that edit and the bytes it wrote.
func renamePendingDeclaration(t *testing.T, s *Server, ctx context.Context, lang pendingTargetLanguage) (receipt, disk string) {
	t.Helper()
	first := freshnessLifecycleCall(t, s, ctx, 10, "edit_symbol", map[string]any{
		"id": "repo/" + lang.file + "::Original", "old_source": lang.decl("Original", 1), "new_source": lang.decl("Renamed", 2), "format": "json",
	})
	require.Equal(t, "committed", first["disk_status"])
	require.Equal(t, "pending", first["graph_status"])
	receipt, _ = first["reindex_receipt"].(string)
	require.NotEmpty(t, receipt)
	return receipt, lang.source("Renamed", 2)
}

// requireSymbolEditPending requires the typed, retryable refusal.
func requireSymbolEditPending(t *testing.T, res *mcplib.CallToolResult) StructuredError {
	t.Helper()
	require.True(t, res.IsError, resultText(res))
	var refusal StructuredError
	require.NoError(t, json.Unmarshal([]byte(resultText(res)), &refusal),
		"a symbol that is on disk got an untyped refusal while its file was pending: %s", resultText(res))
	require.Equal(t, ErrCodeSymbolEditPending, refusal.ErrorCode)
	require.True(t, refusal.Retriable)
	return refusal
}

// A batch edit_symbol item that names a declaration only the pending bytes
// hold applies, exactly as a single edit_symbol call does.
func TestRegisteredBatchEditSymbolTargetsDeclarationOnlyPendingBytesHold(t *testing.T) {
	for _, lang := range pendingTargetLanguages {
		t.Run(lang.name, func(t *testing.T) {
			s, store, root, ctx := pendingTargetServer(t, lang, map[string]string{lang.file: lang.source("Original", 1)})
			release, err := store.HoldWriteGate(ctx)
			require.NoError(t, err)
			defer release()
			_, before := renamePendingDeclaration(t, s, ctx, lang)
			id := "repo/" + lang.file + "::Renamed"
			require.Nil(t, store.GetNode(id), "the renamed declaration must not be published yet")
			edits := []map[string]any{{
				"op": "edit_symbol", "id": id, "old_source": lang.decl("Renamed", 2), "new_source": lang.decl("Renamed", 3),
			}}

			preview := freshnessLifecycleCall(t, s, ctx, 11, "batch_edit", map[string]any{"edits": edits, "dry_run": true, "format": "json"})
			require.EqualValues(t, 0, preview["conflicts"], "%v", preview)
			disk, err := os.ReadFile(filepath.Join(root, lang.file))
			require.NoError(t, err)
			require.Equal(t, before, string(disk), "a dry run must not write")

			batch := freshnessLifecycleCall(t, s, ctx, 12, "batch_edit", map[string]any{"edits": edits, "format": "json"})
			require.Equal(t, "committed", batch["status"], "%v", batch)
			disk, err = os.ReadFile(filepath.Join(root, lang.file))
			require.NoError(t, err)
			require.Equal(t, lang.source("Renamed", 3), string(disk))
		})
	}
}

// Without a projection the batch cannot read the declaration. Its failed item
// carries the typed, retryable code and the pending receipt, and no file of
// the batch is written.
func TestRegisteredBatchEditSymbolPendingRefusalIsTyped(t *testing.T) {
	lang := pendingTargetLanguages[0]
	disablePendingProjections(t)
	s, store, root, ctx := pendingTargetServer(t, lang, map[string]string{
		lang.file: lang.source("Original", 1), "notes.txt": "before\n",
	})
	release, err := store.HoldWriteGate(ctx)
	require.NoError(t, err)
	defer release()
	receipt, before := renamePendingDeclaration(t, s, ctx, lang)

	batch := freshnessLifecycleCall(t, s, ctx, 11, "batch_edit", map[string]any{"format": "json", "edits": []map[string]any{
		{"op": "edit_symbol", "id": "repo/main.go::Renamed", "old_source": lang.decl("Renamed", 2), "new_source": lang.decl("Renamed", 3)},
		{"op": "edit_file", "path": "repo/notes.txt", "old_string": "before", "new_string": "after"},
	}})
	require.Equal(t, "aborted", batch["status"], "%v", batch)
	require.Equal(t, "unchanged", batch["disk_status"])
	results, ok := batch["results"].([]any)
	require.True(t, ok, "%v", batch)
	var item map[string]any
	for _, raw := range results {
		if result := raw.(map[string]any); result["op"] == "edit_symbol" {
			item = result
		}
	}
	require.NotNil(t, item, "%v", batch)
	require.Equal(t, "failed", item["status"])
	require.Equal(t, string(ErrCodeSymbolEditPending), item["error_code"], "%v", item)
	require.Equal(t, true, item["retriable"])
	require.Equal(t, receipt, item["reindex_receipt"])
	require.Contains(t, item["error"], "new transaction_id", "the same transaction_id replays this aborted receipt")
	for name, want := range map[string]string{lang.file: before, "notes.txt": "before\n"} {
		disk, err := os.ReadFile(filepath.Join(root, name))
		require.NoError(t, err)
		require.Equal(t, want, string(disk), "a refused batch must not write %s", name)
	}
}

// rename_symbol, safe_delete_symbol and inline_symbol also need the symbol's
// graph references, which the pending edit has not published. They refuse
// with the typed, retryable error and write nothing.
func TestRegisteredReferenceRefactorsRefuseWhilePublicationIsPending(t *testing.T) {
	lang := pendingTargetLanguages[0]
	const renamed = "repo/main.go::Renamed"
	tools := []struct {
		name string
		args map[string]any
	}{
		{"rename_symbol", map[string]any{"new_name": "Final"}},
		{"safe_delete_symbol", map[string]any{"dry_run": false}},
		{"inline_symbol", map[string]any{}},
	}
	for _, projected := range []bool{true, false} {
		for _, tool := range tools {
			name := tool.name
			if !projected {
				name += "/no projection"
			}
			t.Run(name, func(t *testing.T) {
				if !projected {
					disablePendingProjections(t)
				}
				s, store, root, ctx := pendingTargetServer(t, lang, map[string]string{lang.file: lang.source("Original", 1)})
				release, err := store.HoldWriteGate(ctx)
				require.NoError(t, err)
				defer release()
				receipt, before := renamePendingDeclaration(t, s, ctx, lang)

				call := func(rpc int, id string) *mcplib.CallToolResult {
					args := map[string]any{"id": id, "format": "json"}
					for key, value := range tool.args {
						args[key] = value
					}
					res, err := externalVersionRegisteredCall(s, ctx, rpc, tool.name, args)
					require.NoError(t, err)
					disk, err := os.ReadFile(filepath.Join(root, lang.file))
					require.NoError(t, err)
					require.Equal(t, before, string(disk), "a refusal must not write")
					return res
				}

				refusal := requireSymbolEditPending(t, call(11, renamed))
				require.Equal(t, renamed, refusal.Data["symbol"])
				require.Equal(t, receipt, refusal.Data["reindex_receipt"])
				if projected {
					missing := call(12, "repo/main.go::NeverDeclared")
					require.True(t, missing.IsError)
					require.Contains(t, resultText(missing), "symbol not found", "the pending bytes do not declare it")
				}
			})
		}
	}
}

// The earlier edit may itself be a batch.
func TestRegisteredRenameSymbolAfterPendingBatchIsTyped(t *testing.T) {
	lang := pendingTargetLanguages[0]
	s, store, _, ctx := pendingTargetServer(t, lang, map[string]string{lang.file: lang.source("Original", 1)})
	release, err := store.HoldWriteGate(ctx)
	require.NoError(t, err)
	defer release()
	batch := freshnessLifecycleCall(t, s, ctx, 10, "batch_edit", map[string]any{"format": "json", "edits": []map[string]any{{
		"op": "edit_symbol", "id": "repo/main.go::Original", "old_source": lang.decl("Original", 1), "new_source": lang.decl("Renamed", 2),
	}}})
	require.Equal(t, "committed", batch["status"], "%v", batch)
	require.Nil(t, store.GetNode("repo/main.go::Renamed"))
	res, err := externalVersionRegisteredCall(s, ctx, 11, "rename_symbol", map[string]any{
		"id": "repo/main.go::Renamed", "new_name": "Final", "format": "json",
	})
	require.NoError(t, err)
	requireSymbolEditPending(t, res)
}

// A request that ends while it waits for the file's edit order has not shown
// that the symbol is missing, so it must not say so.
func TestSymbolEditCancelledWhileWaitingForFileIsNotNotFound(t *testing.T) {
	lang := pendingTargetLanguages[0]
	s, _, root, ctx := pendingTargetServer(t, lang, map[string]string{lang.file: lang.source("Original", 1)})
	path := filepath.Join(root, lang.file)
	releasePath, err := acquireMutationPathKey(ctx, pathkey.MutationKey(path))
	require.NoError(t, err)
	defer releasePath()

	const missing = "repo/main.go::NotPublished"
	calls := []struct {
		name    string
		handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)
		args    map[string]any
	}{
		{"edit_symbol", s.handleEditSymbol, map[string]any{"id": missing, "old_source": "a", "new_source": "b"}},
		{"move_symbol", s.handleMoveSymbol, map[string]any{"id": missing, "target_file": "repo/other.go"}},
		{"rename_symbol", s.handleRenameSymbol, map[string]any{"id": missing, "new_name": "Final"}},
		{"safe_delete_symbol", s.handleSafeDeleteSymbol, map[string]any{"id": missing}},
		{"inline_symbol", s.handleInlineSymbol, map[string]any{"id": missing}},
	}
	for _, call := range calls {
		t.Run(call.name, func(t *testing.T) {
			waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			req := mcplib.CallToolRequest{}
			req.Params.Name, req.Params.Arguments = call.name, call.args
			res, err := call.handler(waiting, req)
			require.NoError(t, err)
			require.True(t, res.IsError)
			require.NotContains(t, resultText(res), "symbol not found")
			require.Contains(t, resultText(res), "cancelled while waiting for exclusive file access")
		})
	}
	t.Run("batch_edit", func(t *testing.T) {
		waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		plans := s.planBatchTransaction(waiting, []batchEditItem{{Op: "edit_symbol", SymbolID: missing, OldSource: "a", NewSource: "b"}}, true)
		require.Len(t, plans, 1)
		require.NotContains(t, plans[0].err, "symbol not found")
		require.Contains(t, plans[0].err, "cancelled while waiting for exclusive file access")
	})
}
