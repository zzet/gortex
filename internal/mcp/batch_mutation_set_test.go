package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/indexer"
)

type batchSetSchedulerSpy struct {
	watcherHistory
	sets         [][]string
	points       []string
	unsupported  bool
	admissionErr error
}

func (w *batchSetSchedulerSpy) EnqueueToolMutation(_ context.Context, path string) (*indexer.MutationTicket, error) {
	w.points = append(w.points, path)
	return completedBatchSetTicket(path, uint64(len(w.points))), nil
}
func completedBatchSetTicket(path string, generation uint64) *indexer.MutationTicket {
	done := make(chan indexer.MutationResult, 1)
	done <- indexer.MutationResult{RequestedGeneration: generation, AppliedGeneration: generation, Reindexed: true}
	close(done)
	return &indexer.MutationTicket{Path: path, Generation: generation, Done: done}
}
func (w *batchSetSchedulerSpy) EnqueueFileMutations(_ context.Context, paths []string) (map[string]*indexer.MutationTicket, error) {
	w.sets = append(w.sets, append([]string(nil), paths...))
	if w.admissionErr != nil {
		return nil, w.admissionErr
	}
	if w.unsupported {
		return nil, nil
	}
	out := make(map[string]*indexer.MutationTicket, len(paths))
	for i, path := range paths {
		out[path] = completedBatchSetTicket(path, uint64(i+1))
	}
	return out, nil
}
func batchSetState(paths ...string) *batchTransactionState {
	state := &batchTransactionState{done: make(chan struct{})}
	receipt := batchTransactionReceipt{Status: "committed", DiskStatus: "committed", GraphStatus: "pending"}
	for _, path := range paths {
		receipt.Files = append(receipt.Files, batchTransactionFile{Path: path})
	}
	state.publish(receipt, false)
	return state
}
func TestBatchMutationSetCompleteFrontierReadmission(t *testing.T) {
	w := &batchSetSchedulerSpy{}
	s := newAtomicBatchTestServer(t, w)
	root := t.TempDir()
	a, b := filepath.Join(root, "caller.go"), filepath.Join(root, "target.go")
	state := batchSetState(a, b)
	// Simulate restart with durable IDs that have no daemon-local state.
	receipt := state.snapshot()
	receipt.Files[0].ReindexReceipt = "expired"
	state.publish(receipt, false)
	s.refreshBatchGraph(context.Background(), state)
	require.Equal(t, [][]string{{a, b}}, w.sets)
	require.Empty(t, w.points)
	got := state.snapshot()
	require.Equal(t, "fresh", got.GraphStatus)
	for _, file := range got.Files {
		require.NotEmpty(t, file.ReindexReceipt)
		require.NotEqual(t, "expired", file.ReindexReceipt)
	}
	s.refreshBatchGraph(context.Background(), state)
	require.Len(t, w.sets, 1, "live fresh status must not reschedule")
}
func TestAtomicBatchReplayRecoversUntrackedPublication(t *testing.T) {
	for _, scenario := range []string{"restart-before-admission", "restart-after-admission", "live-partial-ticket-loss"} {
		t.Run(scenario, func(t *testing.T) {
			watcher := &batchSetSchedulerSpy{}
			s := newAtomicBatchTestServer(t, watcher)
			root := t.TempDir()
			paths := []string{
				writeAtomicBatchFixture(t, root, "a.txt", "old\n"),
				writeAtomicBatchFixture(t, root, "b.txt", "old\n"),
				writeAtomicBatchFixture(t, root, "c.txt", "old\n"),
			}
			edits := make([]batchEditItem, len(paths))
			r := prepareAtomicRecoveryFixture(t, s, scenario, paths, []string{"old\n", "old\n", "old\n"}, []string{"new\n", "new\n", "new\n"})
			for i, path := range paths {
				require.NoError(t, durableAtomicWriteFile(path, []byte("new\n"), 0o644))
				edits[i] = atomicFileEdit(path, "old\n", "new\n")
				r.Results[i].Status = "applied"
			}
			r.Status, r.DiskStatus, r.GraphStatus = "committed", "committed", "pending"
			r.Summary = batchSummary(r.Results)
			if scenario != "restart-before-admission" {
				stamp := time.Now().UTC()
				r.CompletedAt = &stamp
				for i := range r.Files {
					r.Files[i].ReindexReceipt = "lost-" + r.Files[i].RelativePath
				}
			}
			var retained string
			var wantAdmissions = paths
			if scenario == "live-partial-ticket-loss" {
				ticket := s.trackMutationTicket(completedBatchSetTicket(paths[0], 11))
				<-ticket.done
				retained = ticket.id
				r.Files[0].ReindexReceipt, r.Files[0].ReindexGeneration = retained, 11
				state := &batchTransactionState{fingerprint: r.Fingerprint, done: make(chan struct{})}
				state.publish(r, true)
				s.batchTransactions.Store(scenario, state)
				wantAdmissions = paths[1:]
			}
			require.NoError(t, s.persistBatchManifest(r))
			manifest, err := os.ReadFile(batchManifestPath(scenario))
			require.NoError(t, err)
			var writes atomic.Int64
			s.batchWriteOverride = func(string, []byte, os.FileMode) error {
				writes.Add(1)
				return errors.New("replay must not write source")
			}
			req := mcpgo.CallToolRequest{}
			req.Params.Arguments = map[string]any{"transaction_id": scenario}
			result, err := s.handleMutationStatus(t.Context(), req)
			require.NoError(t, err)
			require.False(t, result.IsError)
			status := unmarshalResult(t, result)
			require.Equal(t, "committed", status["disk_status"])
			require.Equal(t, "untracked", status["graph_status"])
			require.Contains(t, status["recovery_hint"], "Replay identical changes")
			afterStatus, err := os.ReadFile(batchManifestPath(scenario))
			require.NoError(t, err)
			require.Equal(t, manifest, afterStatus, "status cannot change the manifest")
			require.Empty(t, watcher.sets)
			require.Empty(t, watcher.points)

			var callers sync.WaitGroup
			start := make(chan struct{})
			for range 8 {
				callers.Go(func() {
					<-start
					replayed, err := s.runBatchTransaction(t.Context(), edits, scenario)
					if err != nil || replayed.DiskStatus != "committed" {
						t.Errorf("replay = %+v, %v", replayed, err)
					}
				})
			}
			close(start)
			callers.Wait()
			final, err := s.batchTransactionStatus(t.Context(), scenario)
			require.NoError(t, err)
			require.Equal(t, "fresh", final.GraphStatus)
			require.Equal(t, [][]string{wantAdmissions}, watcher.sets, "replay must admit only the missing members, once")
			require.Empty(t, watcher.points)
			require.Zero(t, writes.Load())
			if retained != "" {
				require.Equal(t, retained, final.Files[0].ReindexReceipt)
			}
			for _, path := range paths {
				require.Equal(t, "new\n", readAtomicBatchFixture(t, path))
			}
		})
	}
}

func TestBatchMutationSetUnsupportedAndSingleKeepPointAdmission(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(string(rune('0'+count)), func(t *testing.T) {
			w := &batchSetSchedulerSpy{unsupported: true}
			s := newAtomicBatchTestServer(t, w)
			paths := []string{filepath.Join(t.TempDir(), "a.go")}
			if count == 2 {
				paths = append(paths, filepath.Join(t.TempDir(), "b.go"))
			}
			state := batchSetState(paths...)
			s.refreshBatchGraph(context.Background(), state)
			require.Equal(t, paths, w.points)
			require.Equal(t, "fresh", state.snapshot().GraphStatus)
			if count == 1 {
				require.Empty(t, w.sets)
			}
		})
	}
}
func TestBatchMutationSetAdmissionErrorDoesNotSplitCommittedFrontier(t *testing.T) {
	w := &batchSetSchedulerSpy{admissionErr: errors.New("watcher stopped")}
	s := newAtomicBatchTestServer(t, w)
	state := batchSetState(filepath.Join(t.TempDir(), "a.go"), filepath.Join(t.TempDir(), "b.go"))
	s.refreshBatchGraph(context.Background(), state)
	require.Empty(t, w.points)
	require.Equal(t, "committed", state.snapshot().DiskStatus)
	require.Equal(t, "failed", state.snapshot().GraphStatus)
}
