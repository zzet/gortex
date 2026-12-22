package mcp

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/zzet/gortex/internal/indexer"
)

// Test-only accessor: read version counts under the same lock order as the
// registry rather than exposing mutable maps to concurrent lifecycle tests.
func pendingSourceVersionCount(s *Server, checkoutID string) int {
	p := &s.pendingSourceFiles
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for _, record := range p.versions {
		record.mu.RLock()
		if record.checkoutID == checkoutID {
			count++
		}
		record.mu.RUnlock()
	}
	return count
}

// Leave the commit pending while its ticket has already failed. Recovery must
// consume that ticket's evidence without relying on a later registry sweep.
func unobservedFailedSource(s *Server, checkoutID, incarnation, path string, generation uint64) (*mutationCommitRecord, *mutationReceipt) {
	ctx := context.WithValue(context.Background(), checkoutMutationContextKey{}, &checkoutMutationState{
		checkoutID: checkoutID, incarnation: incarnation,
	})
	record := s.beginMutationCommit(ctx, "edit", "", "", filepath.Base(path), path)
	record.markCommitted("bytes", 5)
	id := fmt.Sprintf("mutation-%d", mutationReceiptSequence.Add(1))
	receipt := pendingFreshnessReceipt(s, id, "fixture", path, generation)
	receipt.checkoutID, receipt.checkoutIncarnation = checkoutID, incarnation
	receipt.checkoutScoped = checkoutID != ""
	record.recordGraph(checkoutOutcome(record, mutationReindexOutcome{Pending: true, Receipt: id}))
	completeFreshnessReceipt(receipt, indexer.MutationResult{RequestedGeneration: generation, Err: context.DeadlineExceeded})
	return record, receipt
}
