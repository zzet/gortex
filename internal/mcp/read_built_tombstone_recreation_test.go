//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

func TestReadBuiltTombstoneLetsRecreatedSourceThrough(t *testing.T) {
	const id = "main.go::Changed"
	catchUp := make(chan indexer.MutationResult)
	defer close(catchUp)
	f := newReadBuiltRetirementFixture(t, readBuiltHead+readBuiltOld+"\n", catchUp)
	args := map[string]any{"id": id, "format": "text", "context_lines": 0}
	require.NoError(t, os.Remove(f.path))

	missing, err := externalVersionRegisteredCall(f.s, f.ctx, 2, "get_symbol_source", args)
	require.NoError(t, err)
	require.True(t, missing.IsError, resultText(missing))
	require.Equal(t, "projected", metaFreshness(t, missing)["file_view"])
	original := pendingFileProjections.snap.Load().entries[f.key]
	require.NotNil(t, original)
	require.True(t, original.tombstone)
	select {
	case catchUp <- indexer.MutationResult{RequestedGeneration: 1, Err: context.Canceled}:
	case <-f.ctx.Done():
		t.Fatal("the read did not consume a catch-up ticket result")
	}

	ticket, err := f.watcher.Watcher.EnqueueToolMutation(f.ctx, f.path)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	select {
	case result, open := <-ticket.Done:
		require.True(t, open)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
	case <-f.ctx.Done():
		t.Fatal("the real delete publication did not complete")
	}
	f.awaitNoGeneration(t)
	require.False(t, f.s.indexer.IsTracked("main.go"))
	require.Nil(t, f.store.GetNode(id))

	const recreated = "func Changed() int { return 73 }"
	require.NoError(t, os.WriteFile(f.path, []byte(readBuiltHead+recreated+"\n"), 0o600))
	args["format"] = "json"
	result, err := externalVersionRegisteredCall(f.s, f.ctx, 3, "get_symbol_source", args)
	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	require.Equal(t, recreated, extractTextResult(t, result)["source"])
	replacement := pendingFileProjections.snap.Load().entries[f.key]
	require.NotNil(t, replacement)
	require.NotSame(t, original, replacement)
	require.False(t, replacement.tombstone)
}
