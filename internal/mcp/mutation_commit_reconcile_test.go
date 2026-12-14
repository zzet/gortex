package mcp

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"go.uber.org/zap"
)

func blake3Hex(data []byte) string {
	sum := blake3.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestCommitRecordReconcilesFromGraphAfterRestart(t *testing.T) {
	t.Run("persisted commit reconciles fresh when disk and graph hash match", func(t *testing.T) {
		for _, initialState := range []string{"pending", "seed", "no_receipt"} {
			t.Run(initialState, func(t *testing.T) {
				ledgerPath := filepath.Join(t.TempDir(), "mutation-commits.json")
				t.Setenv(mutationCommitLedgerPathEnv, ledgerPath)

				dir := t.TempDir()
				target := filepath.Join(dir, "file.go")
				content := []byte("package p\nfunc After() {}\n")
				require.NoError(t, os.WriteFile(target, content, 0o644))

				g := graph.New()
				require.NoError(t, g.SetFileMetas("", []graph.FileMetaRow{{
					FilePath:    "file.go",
					ContentHash: blake3Hex(content),
				}}))

				oldServer := NewServer(nil, g, nil, nil, nil, nil)
				record := oldServer.beginMutationCommit(context.Background(), "edit_file", "", "", "file.go", target)
				record.markCommittedContent(gitBlobSHA(content), len(content), sha256Hex(content))
				switch initialState {
				case "pending":
					receipt := pendingFreshnessReceipt(oldServer, "mutation-restart-fresh", "fixture", target, 1)
					record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: receipt.id, Generation: 1})
				case "seed":
					receipt := pendingFreshnessReceipt(oldServer, "mutation-restart-seed", "fixture", target, 1)
					record.mu.Lock()
					record.reindexReceipt = receipt.id
					record.mu.Unlock()
					oldServer.mutationCommits.persist()
				}

				restarted := NewServer(nil, g, nil, nil, nil, nil)
				req := mcp.CallToolRequest{}
				req.Params.Arguments = map[string]any{"receipt": record.id}
				res, err := restarted.handleMutationStatus(context.Background(), req)
				require.NoError(t, err)
				payload := resultJSON(t, res)
				require.Equal(t, mutationDiskCommitted, payload["disk_status"])
				require.Equal(t, mutationGraphFresh, payload["graph_status"])
				require.Equal(t, true, payload["graph_status_terminal"])
				require.Equal(t, "reconciled_from_graph", payload["reason"])
				require.Zero(t, pendingSourceVersionCount(restarted, ""))
			})
		}
	})

	t.Run("disk match with stale graph hash does not report fresh", func(t *testing.T) {
		ledgerPath := filepath.Join(t.TempDir(), "mutation-commits.json")
		t.Setenv(mutationCommitLedgerPathEnv, ledgerPath)

		dir := t.TempDir()
		target := filepath.Join(dir, "stale_graph.go")
		oldContent := []byte("package p\nfunc V1() {}\n")
		newContent := []byte("package p\nfunc V2() {}\n")
		require.NoError(t, os.WriteFile(target, newContent, 0o644))

		g := graph.New()
		require.NoError(t, g.SetFileMetas("", []graph.FileMetaRow{{
			FilePath:    "stale_graph.go",
			ContentHash: blake3Hex(oldContent),
		}}))

		oldServer := NewServer(nil, g, nil, nil, nil, nil)
		record := oldServer.beginMutationCommit(context.Background(), "edit_file", "", "", "stale_graph.go", target)
		record.markCommittedContent(gitBlobSHA(newContent), len(newContent), sha256Hex(newContent))
		receipt := pendingFreshnessReceipt(oldServer, "mutation-stale-graph", "fixture", target, 1)
		record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: receipt.id, Generation: 1})

		restarted := NewServer(nil, g, nil, nil, nil, nil)
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"receipt": record.id}
		res, err := restarted.handleMutationStatus(context.Background(), req)
		require.NoError(t, err)
		payload := resultJSON(t, res)
		require.Equal(t, mutationDiskCommitted, payload["disk_status"])
		require.Equal(t, mutationGraphFailed, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "receipt_lost", payload["reason"])
		require.Contains(t, payload["error"], "graph indexed content hash differs")
	})

	t.Run("disk match without graph metadata or store does not report fresh", func(t *testing.T) {
		for _, withStore := range []bool{false, true} {
			name := "nil_store"
			if withStore {
				name = "missing_meta"
			}
			t.Run(name, func(t *testing.T) {
				ledgerPath := filepath.Join(t.TempDir(), "mutation-commits.json")
				t.Setenv(mutationCommitLedgerPathEnv, ledgerPath)

				dir := t.TempDir()
				target := filepath.Join(dir, "unindexed.go")
				content := []byte("package p\nfunc Unindexed() {}\n")
				require.NoError(t, os.WriteFile(target, content, 0o644))

				var g graph.Store
				if withStore {
					g = graph.New()
				}
				oldServer := NewServer(nil, g, nil, nil, nil, nil)
				record := oldServer.beginMutationCommit(context.Background(), "edit_file", "", "", "unindexed.go", target)
				record.markCommittedContent(gitBlobSHA(content), len(content), sha256Hex(content))

				restarted := NewServer(nil, g, nil, nil, nil, nil)
				req := mcp.CallToolRequest{}
				req.Params.Arguments = map[string]any{"receipt": record.id}
				res, err := restarted.handleMutationStatus(context.Background(), req)
				require.NoError(t, err)
				payload := resultJSON(t, res)
				require.Equal(t, mutationDiskCommitted, payload["disk_status"])
				require.Equal(t, mutationGraphFailed, payload["graph_status"])
				require.Equal(t, true, payload["graph_status_terminal"])
				require.Equal(t, "receipt_lost", payload["reason"])
			})
		}
	})

	t.Run("missing receipt resolves failed when on-disk SHA mismatches", func(t *testing.T) {
		ledgerPath := filepath.Join(t.TempDir(), "mutation-commits.json")
		t.Setenv(mutationCommitLedgerPathEnv, ledgerPath)

		dir := t.TempDir()
		target := filepath.Join(dir, "changed.go")
		committed := []byte("package p\nfunc V1() {}\n")
		require.NoError(t, os.WriteFile(target, []byte("package p\nfunc V2() {}\n"), 0o644))

		g := graph.New()
		oldServer := NewServer(nil, g, nil, nil, nil, nil)
		record := oldServer.beginMutationCommit(context.Background(), "edit_file", "", "", "changed.go", target)
		record.markCommittedContent(gitBlobSHA(committed), len(committed), sha256Hex(committed))
		receipt := pendingFreshnessReceipt(oldServer, "mutation-restart-mismatch", "fixture", target, 1)
		record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: receipt.id, Generation: 1})

		restarted := NewServer(nil, g, nil, nil, nil, nil)
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"receipt": record.id}
		res, err := restarted.handleMutationStatus(context.Background(), req)
		require.NoError(t, err)
		payload := resultJSON(t, res)
		require.Equal(t, mutationDiskCommitted, payload["disk_status"])
		require.Equal(t, mutationGraphFailed, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "receipt_lost", payload["reason"])
		require.Contains(t, payload["error"], "differs")
	})

	t.Run("missing receipt resolves failed when file is gone", func(t *testing.T) {
		ledgerPath := filepath.Join(t.TempDir(), "mutation-commits.json")
		t.Setenv(mutationCommitLedgerPathEnv, ledgerPath)

		dir := t.TempDir()
		target := filepath.Join(dir, "deleted.go")
		committed := []byte("package p\nfunc Gone() {}\n")

		g := graph.New()
		oldServer := NewServer(nil, g, nil, nil, nil, nil)
		record := oldServer.beginMutationCommit(context.Background(), "edit_file", "", "", "deleted.go", target)
		record.markCommittedContent(gitBlobSHA(committed), len(committed), sha256Hex(committed))
		receipt := pendingFreshnessReceipt(oldServer, "mutation-restart-gone", "fixture", target, 1)
		record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: receipt.id, Generation: 1})

		restarted := NewServer(nil, g, nil, nil, nil, nil)
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"receipt": record.id}
		res, err := restarted.handleMutationStatus(context.Background(), req)
		require.NoError(t, err)
		payload := resultJSON(t, res)
		require.Equal(t, mutationGraphFailed, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "receipt_lost", payload["reason"])
	})

	t.Run("prefixed repo commit reconciles before restarted indexer warms up", func(t *testing.T) {
		ledgerPath := filepath.Join(t.TempDir(), "mutation-commits.json")
		t.Setenv(mutationCommitLedgerPathEnv, ledgerPath)

		repoRoot := t.TempDir()
		target := filepath.Join(repoRoot, "pkg", "file.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		content := []byte("package pkg\nfunc Prefixed() {}\n")
		require.NoError(t, os.WriteFile(target, content, 0o644))

		g := graph.New()
		idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("repoA")
		_, err := idx.Index(repoRoot)
		require.NoError(t, err)

		oldServer := NewServer(nil, g, idx, nil, nil, nil)
		record := oldServer.beginMutationCommit(context.Background(), "edit_file", "", "", "pkg/file.go", target)
		record.markCommittedContent(gitBlobSHA(content), len(content), sha256Hex(content))
		receipt := pendingFreshnessReceipt(oldServer, "mutation-restart-prefixed", "repoA", target, 1)
		record.recordGraph(mutationReindexOutcome{Pending: true, Receipt: receipt.id, Generation: 1})

		// Restarted server runs loadAndReconcileMutationCommits before indexers register.
		restarted := NewServer(nil, g, nil, nil, nil, nil)
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"receipt": record.id}
		res, err := restarted.handleMutationStatus(context.Background(), req)
		require.NoError(t, err)
		payload := resultJSON(t, res)
		require.Equal(t, mutationDiskCommitted, payload["disk_status"])
		require.Equal(t, mutationGraphFresh, payload["graph_status"])
		require.Equal(t, true, payload["graph_status_terminal"])
		require.Equal(t, "reconciled_from_graph", payload["reason"])
	})

	t.Run("custom config manager isolates ledger beside config path", func(t *testing.T) {
		t.Setenv(mutationCommitLedgerPathEnv, "")
		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "config.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("repos: []\n"), 0o644))
		cm, err := config.NewConfigManager(cfgPath)
		require.NoError(t, err)

		g := graph.New()
		srv := NewServer(nil, g, nil, nil, nil, nil, MultiRepoOptions{ConfigManager: cm})
		expectedLedger := filepath.Join(cfgDir, "mutation-commits.json")
		require.Equal(t, expectedLedger, srv.mutationCommits.persistPath)

		target := filepath.Join(t.TempDir(), "isolated.go")
		content := []byte("package p\nfunc Isolated() {}\n")
		require.NoError(t, os.WriteFile(target, content, 0o644))
		record := srv.beginMutationCommit(context.Background(), "edit_file", "", "", "isolated.go", target)
		record.markCommittedContent(gitBlobSHA(content), len(content), sha256Hex(content))

		_, statErr := os.Stat(expectedLedger)
		require.NoError(t, statErr, "persisted ledger must be written beside the custom config path")
	})
}
