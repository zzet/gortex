//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"

	"github.com/zzet/gortex/internal/indexer"
)

func TestCommittedSourceReconcileReceiptKeepsItsOwnerAndVerdict(t *testing.T) {
	srv, roots := newAnalyzeServer(t, false,
		analyzeRepoSpec{name: "first", workspace: "ws", body: structuralBody("first")},
		analyzeRepoSpec{name: "second", workspace: "ws", body: structuralBody("second")})
	path := filepath.Join(roots["first"], "main.go")
	owner, prefix := srv.multiIndexer.IndexerForFile(path)
	other, _ := srv.multiIndexer.IndexerForFile(filepath.Join(roots["second"], "main.go"))
	require.NotNil(t, owner)
	require.NotNil(t, other)
	require.NotSame(t, owner, other)
	for _, tc := range []struct {
		name   string
		owner  *indexer.Indexer
		result indexer.CommittedFileReconcileResult
		reason string
	}{
		{"wrong_repository", other, indexer.CommittedFileReconcileResult{Reindexed: true}, committedReconcileOwnerChanged},
		{"superseded", owner, indexer.CommittedFileReconcileResult{Superseded: true}, committedReconcileSuperseded},
		{"unproved", owner, indexer.CommittedFileReconcileResult{}, committedReconcileUnproved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte("package fixture\nfunc Value() {}\n")
			commit := srv.beginMutationCommit(t.Context(), "edit_file", "", "", "main.go", path)
			commit.markCommitted(gitBlobSHA(body), len(body))
			original := commit.snapshot()
			receipt := &mutationReceipt{
				id: fmt.Sprintf("mutation-%d", mutationReceiptSequence.Add(1)), repo: prefix, path: path,
				done: make(chan struct{}), reconcileCommitSeq: original.CommitSeq, reconcileBlob: original.NewSHA,
			}
			srv.mutationReceipts.Store(receipt.id, receipt)
			commit.recordGraph(receipt.outcome(true))
			srv.completeCommittedSourceReconcile(tc.owner, commit, receipt, tc.result)
			payload := srv.mutationStatusPayload(commit)
			require.Equal(t, original.Receipt, payload["receipt"])
			require.Equal(t, original.NewSHA, payload["new_sha"])
			require.Equal(t, mutationDiskCommitted, payload["disk_status"])
			require.Equal(t, mutationGraphStale, payload["graph_status"])
			require.Equal(t, true, payload["graph_status_terminal"])
			require.Equal(t, tc.reason, payload["reason"])

			// A later watcher generation and an ordinary reparse must not
			// rewrite this exact terminal receipt into their own success.
			srv.resolveSupersededFailedReceipts(&mutationReceipt{path: path, generation: 1}, indexer.MutationResult{Reindexed: true, AppliedGeneration: 1})
			srv.resolveReindexedPathReceipts(path, map[string]struct{}{receipt.id: {}})
			require.False(t, receipt.outcome(true).Reindexed)
			require.Equal(t, tc.reason, srv.mutationStatusPayload(commit)["reason"])
			require.Empty(t, srv.pendingSourcePaths("", ""), "terminal stale history must not keep an exact source version pending")
		})
	}
}

func TestCommittedSourceReconcileAdmitsAfterPhysicalCommitCancellation(t *testing.T) {
	srv, roots := newAnalyzeServer(t, false,
		analyzeRepoSpec{name: "first", workspace: "ws", body: structuralBody("first")})
	root := roots["first"]
	path := filepath.Join(root, "main.go")
	first := srv.multiIndexer.RepoForFile(path)
	independent := filepath.Join(root, "independent.go")
	require.NoError(t, os.WriteFile(independent, []byte(structuralBody("independent")), 0o644))
	_, err := srv.multiIndexer.IncrementalReindexRepo(first, []string{independent})
	require.NoError(t, err)
	// The fixture registers its repos through a parallel batch, which leaves
	// startup relations pending. Complete them, as the daemon does after its
	// startup resolve, so the unrelated read below tests this receipt and not
	// the global startup refusal.
	srv.multiIndexer.CompleteStartupRelations()
	watcher, err := indexer.NewMultiWatcher(srv.multiIndexer,
		map[string]config.WatchConfig{first: {Enabled: true}}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	srv.SetWatcher(watcher)
	live, configured := watcher.WatchedRepos()
	require.Zero(t, live)
	require.Equal(t, 1, configured)
	srv.PublishReadiness("ready", true, nil)
	const session = "committed-reconcile-read"
	require.NoError(t, srv.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { srv.DisconnectSession(session) })
	readCtx := srv.WithClientSession(WithClientConnection(WithSessionCWD(WithSessionID(t.Context(), session), root)), session)
	srv.NoteSessionToolPolicy(session, "all", "defer")
	initializeOn(t, srv, readCtx, session)
	srv.MCPServer().HandleMessage(readCtx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	ctx, cancel := context.WithCancel(WithSessionCWD(t.Context(), root))
	defer cancel()
	ctx, unlock, err := acquireMutationPath(ctx, path)
	require.NoError(t, err)
	defer unlock()
	fallback := srv.captureCommittedSourceReconcile(ctx, path)
	require.NotNil(t, fallback.owner)
	release, ok := srv.multiIndexer.TryRepositoryMutationLanesFor(indexer.OutputEntryContractRepair, []string{fallback.repo})
	require.True(t, ok)
	held := true
	defer func() {
		if held {
			release()
		}
	}()

	prior, err := os.ReadFile(path)
	require.NoError(t, err)
	body := append(prior, []byte("\nfunc AfterCommitCancellation() {}\n")...)
	commit, err := srv.commitFileMutation(ctx, "edit_file", "", "", "main.go", path, body, 0o644)
	require.NoError(t, err)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, body, raw)
	cancel()
	fallback.commit = commit
	admission := srv.admitSourceMutationsWithReconcile(ctx, path, fallback)
	require.NotNil(t, admission.receipt)
	unlock()
	outcome := srv.awaitSourceMutations(ctx, admission)
	require.True(t, outcome.Pending)
	require.Equal(t, admission.receipt.id, outcome.Receipt)
	require.Equal(t, mutationGraphPending, srv.mutationStatusPayload(commit)["graph_status"])
	require.Empty(t, watcher.TierPaths(), "the watcher supplies no pending state for this receipt")
	heldTarget := first + "/main.go::firstHub"
	require.NotNil(t, srv.graph.GetNode(heldTarget), "the pending call targets an existing symbol")
	pending, err := externalVersionRegisteredCall(srv, readCtx, 2, "get_callers", map[string]any{
		"id": heldTarget, "require_fresh": true, "freshness_scope": "relations",
		"wait_deadline": time.Now().Add(150 * time.Millisecond).Format(time.RFC3339Nano), "format": "json", "max_bytes": 0,
	})
	require.NoError(t, err)
	require.True(t, pending.IsError, "a scoped strict read cannot treat a queued canonical reconcile as fresh")
	require.Contains(t, resultText(pending), "require_fresh: relations: pending (1 files)")
	require.Contains(t, resultText(pending), first+"/main.go")
	unrelatedTarget := first + "/independent.go::independentHub"
	unrelated, err := sharedReceiptJSON(srv, readCtx, 3, "get_callers", map[string]any{
		"id": unrelatedTarget, "require_fresh": true, "freshness_scope": "relations", "format": "json", "max_bytes": 0,
	})
	require.NoError(t, err, "an unrelated file must not inherit the waiting reconcile")
	var callers []graph.Edge
	require.NoError(t, json.Unmarshal(unrelated["edges"], &callers))
	require.Condition(t, func() bool {
		for _, edge := range callers {
			if edge.To == unrelatedTarget && edge.From == first+"/independent.go::independentOne" && edge.Kind == graph.EdgeCalls {
				return true
			}
		}
		return false
	}, "the unrelated reply must resolve a known caller of its exact target")
	release()
	held = false
	wait, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelWait()
	select {
	case <-admission.receipt.done:
	case <-wait.Done():
		t.Fatal("the admitted canceled edit did not settle")
	}
	payload := srv.mutationStatusPayload(commit)
	require.Equal(t, mutationDiskCommitted, payload["disk_status"])
	require.Equal(t, mutationGraphFresh, payload["graph_status"])
	require.Equal(t, true, payload["graph_status_terminal"])
	require.Equal(t, gitBlobSHA(body), payload["new_sha"])
	publishedTarget := first + "/main.go::AfterCommitCancellation"
	require.NotNil(t, srv.graph.GetNode(publishedTarget), "the actual graph must have published the new symbol")
	published, err := sharedReceiptJSON(srv, readCtx, 4, "get_callers", map[string]any{
		"id": publishedTarget, "require_fresh": true, "freshness_scope": "relations", "format": "json", "max_bytes": 0,
	})
	require.NoError(t, err, "the former pending receipt must not gate a new read")
	var nodes []graph.Node
	require.NoError(t, json.Unmarshal(published["nodes"], &nodes))
	require.Len(t, nodes, 1, "an empty caller result must still contain the resolved target")
	require.Equal(t, publishedTarget, nodes[0].ID)
	require.JSONEq(t, `0`, string(published["total_edges"]))
}
