package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

type reconciliationMetadataSpy struct {
	graph.Store
	projectionStore
	reads atomic.Int32
}

func (s *reconciliationMetadataSpy) FileMetasByPaths(prefix string, paths []string) (map[string]graph.FileMetaRow, error) {
	s.reads.Add(1)
	return s.projectionStore.FileMetasByPaths(prefix, paths)
}

func (s *reconciliationMetadataSpy) GetFileNodes(path string) []*graph.Node {
	return s.projectionStore.GetFileNodes(path)
}

func seedCommittedPendingRecord(t *testing.T, s *Server, tool, mutationID, relPath, absPath string, content []byte, receiptID string) *mutationCommitRecord {
	t.Helper()
	pendingFreshnessReceipt(s, receiptID, "", absPath, 1)
	record := s.beginMutationCommit(context.Background(), tool, mutationID, "", relPath, absPath)
	record.markCommittedContent(gitBlobSHA(content), len(content), sha256Hex(content))
	record.recordGraph(mutationReindexOutcome{
		Pending: true,
		Receipt: receiptID,
	})
	snap := record.snapshot()
	require.Equal(t, mutationGraphPending, snap.GraphStatus)
	require.False(t, graphStatusTerminal(snap.GraphStatus, snap.GraphRecorded))
	require.Empty(t, snap.Reason)
	return record
}

func queryMutationStatusJSON(t *testing.T, s *Server, receiptID string) map[string]any {
	t.Helper()
	res, err := s.handleMutationStatus(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "mutation_status",
			Arguments: map[string]any{"receipt": receiptID, "format": "json"},
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, resultText(res))
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(resultText(res)), &payload))
	return payload
}

func TestMutationCommitLostReceiptHotPaths(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason string
		mismatch, expire     bool
	}{
		{name: "status match", status: mutationGraphFresh, reason: "reconciled_from_graph"},
		{name: "status mismatch", status: mutationGraphFailed, reason: "receipt_lost", mismatch: true},
		{name: "expiry match", status: mutationGraphFresh, reason: "reconciled_from_graph", expire: true},
		{name: "expiry mismatch", status: mutationGraphFailed, reason: "receipt_lost", mismatch: true, expire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, root := setupTestServer(t)
			relPath := "lost.go"
			absPath := filepath.Join(root, relPath)
			indexed := []byte("package p\nfunc Lost() int { return 1 }\n")
			committed := indexed
			if tc.mismatch {
				committed = []byte("package p\nfunc Lost() int { return 2 }\n")
			}
			require.NoError(t, os.WriteFile(absPath, indexed, 0o644))
			_, err := s.indexer.Index(root)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(absPath, committed, 0o644))
			spy := &reconciliationMetadataSpy{Store: s.graph, projectionStore: s.graph.(projectionStore)}
			s.graph = spy
			record := s.beginMutationCommit(context.Background(), "edit_file", "hot-path", "", relPath, absPath)
			record.markCommittedContent(gitBlobSHA(committed), len(committed), sha256Hex(committed))
			receipt := pendingFreshnessReceipt(s, "lost-receipt", "", absPath, 1)
			s.mutationReceipts.Delete(receipt.id)
			record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: receipt.id})
			require.Equal(t, mutationGraphPending, record.snapshot().GraphStatus)
			require.Equal(t, []string{absPath}, s.pendingSourcePaths("", ""))
			require.Equal(t, mutationGraphPending, record.snapshot().GraphStatus)
			require.Empty(t, record.snapshot().Reason)
			require.Zero(t, spy.reads.Load())
			if tc.expire {
				s.mutationReceipts.Store(receipt.id, receipt)
				s.expireMutationReceipt(receipt)
			} else {
				queryMutationStatusJSON(t, s, record.id)
			}
			snap := record.snapshot()
			require.Equal(t, tc.status, snap.GraphStatus)
			require.Equal(t, tc.reason, snap.Reason)
			require.Positive(t, spy.reads.Load())
			require.Empty(t, s.pendingSourcePaths("", ""))
		})
	}
}

func TestMutationCommitLostCheckoutReceiptSkipsDisk(t *testing.T) {
	s := &Server{graph: graph.New()}
	path := filepath.Join(t.TempDir(), "missing.go")
	record := checkoutSourceVersion(s, "checkout", "incarnation", path)
	record.markCommitted("committed", 1)
	receipt := pendingFreshnessReceipt(s, "lost-checkout", "", path, 1)
	record.recordGraph(checkoutOutcome(record, mutationReindexOutcome{Pending: true, Receipt: receipt.id}))
	s.mutationReceipts.Delete(receipt.id)
	s.reconcileLostReceiptRecord(record, record.snapshot())
	snap := record.snapshot()
	require.Equal(t, mutationGraphFailed, snap.GraphStatus)
	require.Equal(t, "receipt_lost", snap.Reason)
	require.Contains(t, snap.Error, "checkout graph publication could not be verified")
	require.NotContains(t, snap.Error, "on-disk file unreadable")

	hot := checkoutSourceVersion(s, "checkout", "incarnation", path)
	hot.markCommitted("committed", 1)
	hot.recordGraph(checkoutOutcome(hot, mutationReindexOutcome{Pending: true, Receipt: "missing-checkout"}))
	snap = hot.snapshot()
	require.Equal(t, mutationGraphFailed, snap.GraphStatus)
	require.Equal(t, "receipt_lost", snap.Reason)
	require.NotContains(t, snap.Error, "on-disk file unreadable")
	require.Equal(t, []string{path}, s.pendingSourcePaths("checkout", "incarnation"))
}

func TestMutationCommitReconcilesLostReceiptInProcess(t *testing.T) {
	t.Run("matching disk bytes and store hash resolve fresh after receipt disappears", func(t *testing.T) {
		s, root := setupTestServer(t)
		relPath := "reconcile_match.go"
		absPath := filepath.Join(root, relPath)
		content := []byte("package p\n\nfunc ReconcileMatch() int { return 42 }\n")
		require.NoError(t, os.WriteFile(absPath, content, 0o644))
		_, err := s.indexer.Index(root)
		require.NoError(t, err)

		record := seedCommittedPendingRecord(t, s, "edit_file", "mut-match-1", relPath, absPath, content, "mutation-gone-1")
		// Simulate coordinator/watcher restart in the same process dropping the
		// retained receipt ticket without updating the commit record.
		s.mutationReceipts.Delete("mutation-gone-1")

		payload := queryMutationStatusJSON(t, s, record.id)
		require.Equal(t, mutationDiskCommitted, payload["disk_status"])
		require.Equal(t, mutationGraphFresh, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "reconciled_from_graph", payload["reason"])
		require.Contains(t, payload["graph_note"], "on-disk bytes and indexed graph content hash match")
		require.Empty(t, payload["error"])
		require.Empty(t, s.pendingSourcePaths("", ""))
	})

	t.Run("prefixed repo matching disk bytes and store hash resolve fresh", func(t *testing.T) {
		repoRoot := t.TempDir()
		relPath := "pkg/prefixed.go"
		absPath := filepath.Join(repoRoot, relPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(absPath), 0o755))
		content := []byte("package pkg\n\nfunc Prefixed() int { return 7 }\n")
		require.NoError(t, os.WriteFile(absPath, content, 0o644))

		g := graph.New()

		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("repoA")
		t.Cleanup(idx.Close)
		_, err := idx.Index(repoRoot)
		require.NoError(t, err)

		s := NewServer(nil, g, idx, nil, nil, nil)
		record := seedCommittedPendingRecord(t, s, "edit_file", "mut-prefix-1", relPath, absPath, content, "mutation-prefix-gone")
		s.mutationReceipts.Delete("mutation-prefix-gone")

		payload := queryMutationStatusJSON(t, s, record.id)
		require.Equal(t, mutationDiskCommitted, payload["disk_status"])
		require.Equal(t, mutationGraphFresh, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "reconciled_from_graph", payload["reason"])
	})

	t.Run("stale graph content hash resolves failed with receipt_lost", func(t *testing.T) {
		s, root := setupTestServer(t)
		relPath := "reconcile_stale_graph.go"
		absPath := filepath.Join(root, relPath)
		oldContent := []byte("package p\n\nfunc Stale() int { return 1 }\n")
		newContent := []byte("package p\n\nfunc Stale() int { return 2 }\n")
		require.NoError(t, os.WriteFile(absPath, oldContent, 0o644))
		_, err := s.indexer.Index(root)
		require.NoError(t, err)
		// Write new bytes to disk without reindexing the graph.
		require.NoError(t, os.WriteFile(absPath, newContent, 0o644))

		record := seedCommittedPendingRecord(t, s, "edit_file", "mut-stale-1", relPath, absPath, newContent, "mutation-gone-2")
		s.mutationReceipts.Delete("mutation-gone-2")

		payload := queryMutationStatusJSON(t, s, record.id)
		require.Equal(t, mutationDiskCommitted, payload["disk_status"])
		require.Equal(t, mutationGraphFailed, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "receipt_lost", payload["reason"])
		require.Contains(t, payload["error"], "graph indexed content hash differs")
		require.Empty(t, s.pendingSourcePaths("", ""))
	})

	t.Run("disk bytes modified after commit resolves failed with receipt_lost", func(t *testing.T) {
		s, root := setupTestServer(t)
		relPath := "reconcile_disk_drift.go"
		absPath := filepath.Join(root, relPath)
		committed := []byte("package p\n\nfunc Drift() int { return 1 }\n")
		later := []byte("package p\n\nfunc Drift() int { return 99 }\n")
		require.NoError(t, os.WriteFile(absPath, later, 0o644))
		_, err := s.indexer.Index(root)
		require.NoError(t, err)

		record := seedCommittedPendingRecord(t, s, "write_file", "mut-drift-1", relPath, absPath, committed, "mutation-gone-3")
		s.mutationReceipts.Delete("mutation-gone-3")

		payload := queryMutationStatusJSON(t, s, record.id)
		require.Equal(t, mutationDiskCommitted, payload["disk_status"])
		require.Equal(t, mutationGraphFailed, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "receipt_lost", payload["reason"])
		require.Contains(t, payload["error"], "on-disk SHA differs")
	})

	t.Run("missing file or missing graph metadata resolves failed with receipt_lost", func(t *testing.T) {
		s, root := setupTestServer(t)
		relPath := "reconcile_deleted.go"
		absPath := filepath.Join(root, relPath)
		content := []byte("package p\n\nfunc Gone() {}\n")

		record := seedCommittedPendingRecord(t, s, "edit_file", "mut-deleted-1", relPath, absPath, content, "mutation-gone-4")
		s.mutationReceipts.Delete("mutation-gone-4")

		payload := queryMutationStatusJSON(t, s, record.id)
		require.Equal(t, mutationGraphFailed, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "receipt_lost", payload["reason"])
		require.Contains(t, payload["error"], "on-disk file unreadable")

		// Present on disk but absent from graph store metadata.
		unindexedRel := "reconcile_unindexed.go"
		unindexedAbs := filepath.Join(root, unindexedRel)
		require.NoError(t, os.WriteFile(unindexedAbs, content, 0o644))
		unindexedRec := seedCommittedPendingRecord(t, s, "write_file", "mut-unindexed-1", unindexedRel, unindexedAbs, content, "mutation-gone-5")
		s.mutationReceipts.Delete("mutation-gone-5")

		unindexedPayload := queryMutationStatusJSON(t, s, unindexedRec.id)
		require.Equal(t, mutationGraphFailed, unindexedPayload["graph_status"])
		require.Equal(t, true, unindexedPayload["graph_status_terminal"])
		require.Equal(t, "receipt_lost", unindexedPayload["reason"])
		require.Contains(t, unindexedPayload["error"], "graph does not contain indexed metadata")
	})

	t.Run("nil graph store cannot certify freshness and resolves receipt_lost", func(t *testing.T) {
		dir := t.TempDir()
		relPath := "nilstore.go"
		absPath := filepath.Join(dir, relPath)
		content := []byte("package p\n\nfunc NilStore() {}\n")
		require.NoError(t, os.WriteFile(absPath, content, 0o644))

		s := &Server{}
		record := seedCommittedPendingRecord(t, s, "edit_file", "mut-nil-1", relPath, absPath, content, "mutation-gone-6")
		s.mutationReceipts.Delete("mutation-gone-6")

		payload := queryMutationStatusJSON(t, s, record.id)
		require.Equal(t, mutationGraphFailed, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "receipt_lost", payload["reason"])
		require.Contains(t, payload["error"], "graph store unavailable")
	})

	t.Run("watcher restart with matching and non-matching records resolves both terminally", func(t *testing.T) {
		s, root := setupTestServer(t)
		matchRel := "restart_match.go"
		matchAbs := filepath.Join(root, matchRel)
		matchBytes := []byte("package p\n\nfunc RestartMatch() int { return 10 }\n")
		require.NoError(t, os.WriteFile(matchAbs, matchBytes, 0o644))

		mismatchRel := "restart_mismatch.go"
		mismatchAbs := filepath.Join(root, mismatchRel)
		indexedBytes := []byte("package p\n\nfunc RestartMismatch() int { return 1 }\n")
		committedBytes := []byte("package p\n\nfunc RestartMismatch() int { return 2 }\n")
		require.NoError(t, os.WriteFile(mismatchAbs, indexedBytes, 0o644))
		_, err := s.indexer.Index(root)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(mismatchAbs, committedBytes, 0o644))

		matchSum := blake3.Sum256(matchBytes)
		store := s.graph.(projectionStore)
		rows, err := store.FileMetasByPaths("", []string{matchRel})
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(matchSum[:]), rows[matchRel].ContentHash)

		matchRec := seedCommittedPendingRecord(t, s, "edit_file", "mut-restart-1", matchRel, matchAbs, matchBytes, "mutation-restart-1")
		mismatchRec := seedCommittedPendingRecord(t, s, "edit_file", "mut-restart-2", mismatchRel, mismatchAbs, committedBytes, "mutation-restart-2")

		// Drop both in-process receipts as happens across a watcher/coordinator
		// restart or receipt retention eviction, then query via unfiltered listing.
		s.mutationReceipts.Delete("mutation-restart-1")
		s.mutationReceipts.Delete("mutation-restart-2")

		listRes, err := s.handleMutationStatus(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name:      "mutation_status",
				Arguments: map[string]any{"format": "json"},
			},
		})
		require.NoError(t, err)
		require.False(t, listRes.IsError, resultText(listRes))

		matchSnap := matchRec.snapshot()
		require.Equal(t, mutationGraphFresh, matchSnap.GraphStatus)
		require.True(t, matchSnap.GraphRecorded)
		require.Equal(t, "reconciled_from_graph", matchSnap.Reason)

		mismatchSnap := mismatchRec.snapshot()
		require.Equal(t, mutationGraphFailed, mismatchSnap.GraphStatus)
		require.True(t, mismatchSnap.GraphRecorded)
		require.Equal(t, "receipt_lost", mismatchSnap.Reason)
		require.Empty(t, s.pendingSourcePaths("", ""))
	})
}
