//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestRegisteredEditSymbolWhileSameFilePublicationIsPending(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	require.NoError(t, os.Mkdir(root, 0700))
	path := filepath.Join(root, "main.go")
	const (
		graphPath       = "repo/main.go"
		originalInit    = "func init() { _ = Change() }"
		replacementInit = "func init() { _ = Change() + 1 }"
		firstChange     = "func Change() int { return 1 }"
		nextChange      = "func Change() int { return 2 }\n\nfunc init() { _ = 10 }"
		before          = "package p\n\n" + originalInit + "\n\n" + firstChange + "\n"
		firstBytes      = "package p\n\n" + originalInit + "\n\n" + nextChange + "\n"
		secondBytes     = "package p\n\n" + replacementInit + "\n\n" + nextChange + "\n"
	)
	require.NoError(t, os.WriteFile(path, []byte(before), 0600))
	checkoutMutationGit(t, root, "init", "-q")
	checkoutMutationGit(t, root, "add", "main.go")
	checkoutMutationGit(t, root, "commit", "-q", "-m", "symbol edit publication baseline")
	store, err := store_sqlite.Open(filepath.Join(base, "edit.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	s, _ := freshnessLifecycleTrackedServer(t, store, root, 5)
	s.editAckMode = config.EditAckLocal
	ctx, cancel := context.WithTimeout(freshnessLifecycleSession(t, s), 12*time.Second)
	defer cancel()

	require.NotNil(t, store.GetNode(graphPath+"::init"))
	require.Len(t, declarationsSharing(store.GetFileNodes(graphPath), "init"), 1)
	release, err := store.HoldWriteGate(ctx)
	require.NoError(t, err)
	defer release()

	first := freshnessLifecycleCall(t, s, ctx, 10, "edit_symbol", map[string]any{
		"id": graphPath + "::Change", "old_source": firstChange, "new_source": nextChange, "format": "json",
	})
	require.Equal(t, "committed", first["disk_status"])
	require.Equal(t, "pending", first["graph_status"])
	receipt, ok := first["reindex_receipt"].(string)
	require.True(t, ok)
	require.NotEmpty(t, receipt)
	retained, ok := s.mutationReceipts.Load(receipt)
	require.True(t, ok)
	owner := retained.(*mutationReceipt)
	require.Equal(t, pathkey.MutationKey(path), pathkey.MutationKey(owner.path))
	require.Positive(t, owner.generation)
	entry := liveEntry(pendingFileProjections, path)
	require.NotNil(t, entry, "the first committed edit must expose its exact local file projection")
	require.Len(t, declarationsSharing(entry.layer.FileNodes(graphPath), "init"), 2)
	require.Len(t, declarationsSharing(store.GetFileNodes(graphPath), "init"), 1, "the queued edit has not published its second init")
	disk, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, firstBytes, string(disk), "the original target remains on disk while its sibling edit publishes")

	missing, err := externalVersionRegisteredCall(s, ctx, 11, "edit_symbol", map[string]any{
		"id": graphPath + "::NeverDeclared", "old_source": originalInit, "new_source": replacementInit, "format": "json",
	})
	require.NoError(t, err)
	require.True(t, missing.IsError)
	require.Contains(t, resultText(missing), "symbol not found")
	var absent StructuredError
	if json.Unmarshal([]byte(resultText(missing)), &absent) == nil {
		require.False(t, absent.Retriable, "a pending file edit does not make an actually missing declaration retryable")
	}

	pending, found := s.mutationReceiptState(receipt)
	require.True(t, found)
	require.True(t, pending.Pending, "the first exact receipt must still be pending before the second edit")
	second, err := externalVersionRegisteredCall(s, ctx, 12, "edit_symbol", map[string]any{
		"id": graphPath + "::init", "old_source": originalInit, "new_source": replacementInit, "format": "json",
	})
	require.NoError(t, err)
	if second.IsError {
		pending, found := s.mutationReceiptState(receipt)
		require.True(t, found)
		require.True(t, pending.Pending, "the refusal must occur before the prior publication completes")
		disk, err = os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, firstBytes, string(disk), "a retryable refusal must not apply the second edit")
		var refusal StructuredError
		require.NoError(t, json.Unmarshal([]byte(resultText(second)), &refusal), "pending symbol resolution returned an untyped refusal: %s", resultText(second))
		require.NotEmpty(t, refusal.ErrorCode)
		require.True(t, refusal.Retriable)
		require.Equal(t, receipt, refusal.Data["reindex_receipt"])
		return
	}

	require.Equal(t, "applied", resultJSON(t, second)["status"])
	disk, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, secondBytes, string(disk), "a successful edit changes only the original declaration")
}
