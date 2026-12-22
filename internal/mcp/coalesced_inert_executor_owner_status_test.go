//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

func TestRegisteredCoalescedReceiptDoesNotAssignInertExecutorPublicationOwner(t *testing.T) {
	selectedProjectionRegistry(t)
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	const (
		repo   = "coalesced-inert"
		before = "package fixture\n\nfunc Original() {}\nfunc Caller() { Original() }\n"
		edited = before + "\nfunc ParkedEdit() {}\n"
	)
	server, roots := newAnalyzeServer(t, false, analyzeRepoSpec{name: repo, workspace: "fixture", body: before})
	multi := server.multiIndexer
	t.Cleanup(func() {
		server.DrainBackground()
		server.queryLog.Close()
		require.NoError(t, multi.Close(context.Background()))
	})
	root := roots[repo]
	path := filepath.Join(root, "main.go")
	prefix := multi.RepoForFile(path)
	require.NotEmpty(t, prefix)
	idx := multi.GetIndexer(prefix)
	require.NotNil(t, idx)
	// Establish the content receipt at a fixed mtime before the two edits.
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, stamp, stamp))
	require.NoError(t, idx.IndexFile(path))
	revision, known := multi.GraphMutationRevision()
	require.True(t, known)
	require.NotNil(t, server.graph.GetNode(prefix+"/main.go::Original"))
	graphPath := prefix + "/main.go"
	metaReader, ok := server.graph.(graph.FileMetaPathReader)
	require.True(t, ok)
	initialMeta, err := metaReader.FileMetasByPaths(prefix, []string{graphPath})
	require.NoError(t, err)
	require.NotEmpty(t, initialMeta[graphPath].ContentHash)

	server.editAckMode = config.EditAckLocal
	watcher, err := indexer.NewWatcher(idx, config.WatchConfig{Enabled: true, DebounceMs: 5}, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, watcher.Start([]string{t.TempDir()}))
	stop := sync.OnceFunc(func() { require.NoError(t, watcher.Stop()) })
	t.Cleanup(stop)
	server.SetWatcher(watcher)

	const session = "coalesced-inert-status"
	require.NoError(t, server.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { server.DisconnectSession(session) })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	ctx = server.WithClientSession(WithSessionCWD(WithSessionID(ctx, session), root), session)
	server.NoteSessionToolPolicy(session, "all", "defer")
	require.NotNil(t, server.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"coalesced-inert-status","version":"1"}}}`)))

	releaseLane, ok := multi.TryRepositoryMutationLanesFor(indexer.OutputEntryContractRepair, []string{prefix})
	require.True(t, ok)
	release := sync.OnceFunc(releaseLane)
	t.Cleanup(release)

	recorder := indexer.NewPublicationPhaseRecorder(4, 1)
	priorRecord := recorder.Begin("", "preexisting-refresh", indexer.PublicationSourceFreshRequest, time.Now())
	prior, err := watcher.EnqueueToolMutation(indexer.WithPublicationRecord(ctx, priorRecord), path)
	require.NoError(t, err)
	require.NotNil(t, prior)
	require.Eventually(t, func() bool {
		status, found := multi.RepositoryLane(prefix)
		return found && status.LaneWaiting == 1
	}, 3*time.Second, time.Millisecond, "preexisting refresh must occupy the actual lane wait")

	commit := func(content string) (*mutationCommitRecord, *mutationReceipt) {
		editCtx, _ := withMutationCommitNote(withToolReceivedAt(ctx, time.Now()))
		record := commitTimingFixture(t, server, editCtx, path, content)
		admission := server.admitSourceMutations(editCtx, path)
		require.NotNil(t, admission.receipt)
		require.NotNil(t, admission.receipt.ticket.PublicationRecord)
		outcome := server.awaitSourceMutations(editCtx, admission)
		require.NoError(t, outcome.Err)
		require.True(t, outcome.Pending)
		record.recordGraph(outcome)
		return record, admission.receipt
	}
	older, olderReceipt := commit(edited)
	_, laterReceipt := commit(before)
	require.Greater(t, olderReceipt.generation, prior.Generation)
	require.Greater(t, laterReceipt.generation, olderReceipt.generation)
	require.NotSame(t, olderReceipt.ticket.PublicationRecord, laterReceipt.ticket.PublicationRecord)
	// Identical source under a different mtime must reach the parsed inert arm,
	// rather than passing the watcher's equal-mtime shortcut.
	changedStamp := stamp.Add(time.Minute)
	require.NoError(t, os.Chtimes(path, changedStamp, changedStamp))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, changedStamp.UnixNano(), info.ModTime().UnixNano())
	historyBefore := len(watcher.History())
	release()

	select {
	case result, ok := <-prior.Done:
		require.True(t, ok)
		require.NoError(t, result.Err)
		require.True(t, result.Reindexed)
		require.Equal(t, laterReceipt.generation, result.AppliedGeneration)
	case <-ctx.Done():
		t.Fatal("prior refresh not joined:", ctx.Err())
	}
	for _, receipt := range []*mutationReceipt{olderReceipt, laterReceipt} {
		select {
		case <-receipt.done:
		case <-ctx.Done():
			t.Fatalf("receipt %d not joined: %v", receipt.generation, ctx.Err())
		}
		outcome := receipt.outcome(false)
		require.NoError(t, outcome.Err)
		require.True(t, outcome.Reindexed)
		require.Equal(t, laterReceipt.generation, outcome.AppliedGeneration)
	}
	stop()
	// Match the selected observed attempt and require the actual executor's inert event.
	accounting := laterReceipt.ticket.PublicationRecord.Snapshot().EditTimings().Window.PatchAccounting
	require.NotNil(t, accounting)
	require.Equal(t, laterReceipt.generation, accounting.AttemptTicket)
	require.NotEqual(t, "native_mtime_duplicate", accounting.ExecutionDisposition)
	history := watcher.History()
	require.Len(t, history, historyBefore+1)
	event := history[historyBefore]
	require.Equal(t, path, event.FilePath)
	require.Equal(t, prefix, event.RepoPrefix)
	require.Equal(t, "inert", event.Classification)
	require.Zero(t, event.NodesAdded+event.NodesRemoved+event.EdgesAdded+event.EdgesRemoved)
	after, known := multi.GraphMutationRevision()
	require.True(t, known)
	require.Equal(t, revision, after, "identical bytes must leave the node and edge mutation revision unchanged")
	require.Nil(t, server.graph.GetNode(prefix+"/main.go::ParkedEdit"))
	currentMeta, err := metaReader.FileMetasByPaths(prefix, []string{graphPath})
	require.NoError(t, err)
	require.Equal(t, initialMeta[graphPath], currentMeta[graphPath])
	bytes, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, string(bytes))

	receipt := older.snapshot().Receipt
	payload, err := sharedReceiptJSON(server, ctx, 2, "mutation_status", map[string]any{
		"receipt": receipt, "format": "json", "max_bytes": 0,
	})
	require.NoError(t, err)
	require.JSONEq(t, `"committed"`, string(payload["disk_status"]))
	require.JSONEq(t, `"fresh"`, string(payload["graph_status"]))
	require.JSONEq(t, `true`, string(payload["graph_status_terminal"]))
	require.JSONEq(t, fmt.Sprint(olderReceipt.generation), string(payload["reindex_generation"]))
	require.JSONEq(t, fmt.Sprint(laterReceipt.generation), string(payload["applied_generation"]))
	require.NotContains(t, payload, "coalesced_publication", "no independent winner was observed")
	require.NotContains(t, payload, "coalesced_publication_unavailable", "an inert executor pass cannot establish publication ownership")
}
