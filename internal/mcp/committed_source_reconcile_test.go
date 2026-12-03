package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
			srv.resolveSupersededFailedReceipts(path, 1, indexer.MutationResult{Reindexed: true, AppliedGeneration: 1})
			srv.resolveReindexedPathReceipts(path, map[string]struct{}{receipt.id: {}})
			require.False(t, receipt.outcome(true).Reindexed)
			require.Equal(t, tc.reason, srv.mutationStatusPayload(commit)["reason"])
		})
	}
}

func TestCommittedSourceReconcileAdmitsAfterPhysicalCommitCancellation(t *testing.T) {
	srv, roots := newAnalyzeServer(t, false,
		analyzeRepoSpec{name: "first", workspace: "ws", body: structuralBody("first")})
	root := roots["first"]
	path := filepath.Join(root, "main.go")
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

	body := []byte("package main\nfunc AfterCommitCancellation() {}\n")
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
}
