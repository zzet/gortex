//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

// TestReadBuiltProjectionClearsAfterPublication covers a file read that
// cannot serve the registered projection as it is: the file's bytes are ahead
// of the graph, or an edit's projection was marked suspect by the edit's own
// native event. The read serves a checked projection of the current bytes,
// registers it and admits a catch-up publication for them. Once the watcher
// has published every generation admitted for the file, the graph holds those
// bytes, and every read of the file must answer from it:
//
//   - with the new rows (a reply with the old rows and no pending label would
//     be silent stale),
//   - without a refusal, including reads that run at the same time, and
//   - without a relation state, unless a new generation was admitted for the
//     file during that read: its own catch-up, or a native event the watcher
//     delivered late (scored on sequential reads).
//
// A projection nobody retires keeps every later read of the file labelled
// pending until the file changes again.
func TestReadBuiltProjectionClearsAfterPublication(t *testing.T) {
	cases := []struct {
		name string
		// write changes the file while its publication or retirement is held.
		write func(t *testing.T, f *readBuiltRetirementFixture)
		// behind: the graph does not hold the new bytes while the held read
		// runs, so that read must disclose pending relations.
		behind bool
	}{
		{
			// An out-of-band write: no edit receipt exists for the
			// projection the read builds.
			name:   "out_of_band_write",
			behind: true,
			write: func(t *testing.T, f *readBuiltRetirementFixture) {
				f.store.holdEviction.Store(true)
				require.NoError(t, os.WriteFile(f.path, []byte(readBuiltHead+readBuiltNew+"\n"), 0o600))
				f.awaitPause(t)
			},
		},
		{
			// A local-ACK edit whose receipt retirement already selected the
			// edit's projection when a read replaces it with a checked copy.
			name: "edit_retirement_race",
			write: func(t *testing.T, f *readBuiltRetirementFixture) {
				f.store.holdRetirement.Store(true)
				result, err := externalVersionRegisteredCall(f.s, f.ctx, 3, "edit_file", map[string]any{
					"path": "main.go", "old_string": readBuiltOld, "new_string": readBuiltNew,
					"expected_occurrences": 1, "format": "json",
				})
				require.NoError(t, err)
				require.False(t, result.IsError, resultText(result))
				f.awaitPause(t)
				edited := pendingFileProjections.snap.Load().entries[f.key]
				require.NotNil(t, edited, "the edit published its projection")
				// A native event for the path marks the projection suspect, so
				// the next read re-checks its bytes before serving it. The edit's
				// own event can arrive before the projection is published, so
				// deliver one through the watcher's source-event callback.
				pendingFileProjections.markSuspect(f.path)
				require.True(t, edited.suspect.Load())
			},
		},
	}
	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			f := newReadBuiltRetirementFixture(t, readBuiltHead+readBuiltOld+"\n", nil)
			before := f.read(t, 2, "get_file_summary")
			require.Empty(t, before.refusal)
			require.Equal(t, "old", before.layout)
			require.Empty(t, before.state)

			row.write(t, f)
			published := pendingFileProjections.published.Load()
			for attempt := 0; pendingFileProjections.published.Load() == published; attempt++ {
				require.Less(t, attempt, 100, "the read did not publish a projection of the current bytes")
				held := f.read(t, 4, "get_file_summary")
				if held.refusal == "" {
					if !held.storeBusy() {
						require.Contains(t, []string{"old", "new"}, held.layout, "a held reply invented a file layout: %s", held.body)
					}
					if row.behind || held.layout != "new" {
						require.Equal(t, "pending", held.state, "a read ahead of the graph must disclose pending relations")
					}
				}
				time.Sleep(10 * time.Millisecond)
			}
			f.store.releaseOnceFunc()
			f.awaitNoGeneration(t)

			// Reads at the same time, right after publication, through file
			// and relation tools: a relation read binds every registered
			// projection, and two concurrent reads can race on the same
			// retirement and still label a reply pending, so only refusals
			// and rows are scored here; the sequential reads below score the
			// label.
			tools := []string{"get_file_summary", "get_callers", "get_call_chain", "get_file_summary", "get_callers", "get_call_chain"}
			replies := make([]readBuiltReply, len(tools))
			var wg sync.WaitGroup
			for i, tool := range tools {
				wg.Go(func() { replies[i] = f.readReply(10+i, tool) })
			}
			wg.Wait()
			for _, reply := range replies {
				require.NoError(t, reply.err, reply.tool)
				require.Empty(t, reply.refusal, "%s: a read after publication was refused", reply.tool)
				require.Contains(t, []string{"", "pending"}, reply.state, reply.tool)
				if !reply.storeBusy() {
					require.Equal(t, "new", reply.layout, "%s: a reply after publication returned stale rows: %s", reply.tool, reply.body)
				}
			}

			f.recovered(t)
			require.Nil(t, pendingFileProjections.snap.Load().entries[f.key], "the published file kept its read-built projection")
		})
	}
}

func TestReadBuiltTombstoneClearsAfterFailedCatchUp(t *testing.T) {
	const (
		path = "main.go"
		id   = path + "::Changed"
	)
	catchUp := make(chan indexer.MutationResult)
	defer close(catchUp)
	f := newReadBuiltRetirementFixture(t, readBuiltHead+readBuiltOld+"\n", catchUp)

	read := func(callID int) *mcpgo.CallToolResult {
		t.Helper()
		result, err := externalVersionRegisteredCall(f.s, f.ctx, callID, "get_symbol_source", map[string]any{
			"id": id, "format": "text", "context_lines": 0,
		})
		require.NoError(t, err)
		return result
	}
	requireProjectedMiss := func(result *mcpgo.CallToolResult) {
		t.Helper()
		body := resultText(result)
		require.True(t, result.IsError, body)
		require.Contains(t, body, "symbol not found")
		require.NotContains(t, body, readBuiltOld)
		facts := metaFreshness(t, result)
		require.Equal(t, "projected", facts["file_view"], body)
		require.Equal(t, true, facts["readback_exact"], body)
	}
	fileMeta := func() bool {
		t.Helper()
		rows, err := f.store.FileMetasByPaths(f.s.indexer.RepoPrefix(), []string{path})
		require.NoError(t, err)
		_, present := rows[path]
		return present
	}

	before := read(2)
	require.False(t, before.IsError, resultText(before))
	require.Contains(t, resultText(before), readBuiltOld)
	require.True(t, fileMeta())
	require.NoError(t, os.Remove(f.path))

	requireProjectedMiss(read(3))
	entry := pendingFileProjections.snap.Load().entries[f.key]
	require.NotNil(t, entry)
	require.True(t, entry.tombstone)
	require.Zero(t, entry.commitSeq, "an external delete has no MCP edit receipt")
	select {
	case catchUp <- indexer.MutationResult{RequestedGeneration: 1, Err: context.Canceled}:
	case <-f.ctx.Done():
		t.Fatal("the read did not consume a catch-up ticket result")
	}

	require.Zero(t, f.watcher.TierState(f.path).Generation)
	require.True(t, fileMeta(), "the graph still owns the file before publication")
	requireProjectedMiss(read(4))
	require.Same(t, entry, pendingFileProjections.snap.Load().entries[f.key])

	f.store.holdEviction.Store(true)
	// Deliver an independent notification using the real watcher. It resolves
	// the now-missing path to a deletion and publishes into the same SQLite graph.
	deleteTicket, err := f.watcher.Watcher.EnqueueToolMutation(f.ctx, f.path)
	require.NoError(t, err)
	require.NotNil(t, deleteTicket)
	f.awaitPause(t)
	require.Equal(t, deleteTicket.Generation, f.watcher.TierState(f.path).Generation)
	require.Positive(t, deleteTicket.Generation)
	require.Same(t, entry, pendingFileProjections.snap.Load().entries[f.key])
	f.store.releaseOnceFunc()
	select {
	case result, open := <-deleteTicket.Done:
		require.True(t, open)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
		require.Equal(t, deleteTicket.Generation, result.AppliedGeneration)
	case <-f.ctx.Done():
		t.Fatal("the real delete publication did not complete")
	}
	f.awaitNoGeneration(t)
	require.False(t, fileMeta(), "the delete must remove the durable file row")
	require.Nil(t, f.store.GetNode(id), "the delete must remove the original symbol")

	after := read(5)
	body := resultText(after)
	require.True(t, after.IsError, body)
	require.Contains(t, body, "symbol not found")
	require.NotContains(t, body, readBuiltOld)
	assert.Equal(t, "symbol not found: "+id, body)
	assert.NotContains(t, metaFreshness(t, after), "file_view")
	assert.Nil(t, pendingFileProjections.snap.Load().entries[f.key], "durable deletion must retire the failed read-built tombstone")
}
