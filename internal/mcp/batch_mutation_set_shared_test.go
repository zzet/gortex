package mcp

import (
	"context"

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
